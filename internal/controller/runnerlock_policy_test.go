/*
Copyright 2026 Ahmad Masry.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
)

const runnerLockPolicyMessage = "a runner pod may only create its own lock"

var _ = Describe("Admission policy runner-locks", Ordered, func() {
	ctx := context.Background()
	const (
		ns       = "lock-policy"
		runnerSA = "prod-runner"
	)

	var (
		pod       *corev1.Pod
		sa        *corev1.ServiceAccount
		podClient client.Client
	)

	ownerOf := func(name string, uid types.UID) metav1.OwnerReference {
		return metav1.OwnerReference{APIVersion: "v1", Kind: "Pod", Name: name, UID: uid}
	}

	lock := func(name, podName string, owners ...metav1.OwnerReference) *selfhostedv1alpha1.ClaudeRunnerLock {
		return &selfhostedv1alpha1.ClaudeRunnerLock{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, OwnerReferences: owners},
			Spec: selfhostedv1alpha1.ClaudeRunnerLockSpec{
				PodName:   podName,
				AccountID: "user_01EXAMPLE0000000000000001",
				SessionID: "cse_01EXAMPLE0000000000000001",
				CheckedAt: metav1.Now(),
			},
		}
	}

	// clientFor builds a client that authenticates with token only.
	clientFor := func(token string) client.Client {
		c := rest.AnonymousClientConfig(cfg)
		c.BearerToken = token
		cl, err := client.New(c, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		return cl
	}

	// requestToken returns a token for sa, bound to bound when it is set. The
	// token is never part of a failure message.
	requestToken := func(bound *authenticationv1.BoundObjectReference) string {
		req := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{
			ExpirationSeconds: ptr.To[int64](600),
			BoundObjectRef:    bound,
		}}
		Expect(k8sClient.SubResource("token").Create(ctx, sa, req)).To(Succeed())
		Expect(req.Status.Token).NotTo(BeEmpty(), "the TokenRequest returned no token")
		return req.Status.Token
	}

	expectDenied := func(err error) {
		GinkgoHelper()
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "expected Forbidden, got %v", err)
		Expect(err.Error()).To(ContainSubstring(runnerLockPolicyMessage))
	}

	BeforeAll(func() {
		By("installing the policy and its binding")
		f, err := os.Open(filepath.Join("..", "..", "config", "admission", "runner-locks-policy.yaml"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(f.Close)
		dec := utilyaml.NewYAMLOrJSONDecoder(f, 4096)
		policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
		Expect(dec.Decode(policy)).To(Succeed())
		binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
		Expect(dec.Decode(binding)).To(Succeed())
		Expect(policy.Name).To(Equal("runner-locks"))
		Expect(binding.Name).To(Equal("runner-locks"))
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())
		// Other specs create locks too; leave the API server as it was.
		DeferCleanup(func(ctx context.Context) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, binding))).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, policy))).To(Succeed())
		})

		By("creating a runner pod with its own ServiceAccount and rights")
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		sa = &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: runnerSA, Namespace: ns}}
		Expect(k8sClient.Create(ctx, sa)).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: runnerSA, Namespace: ns},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{selfhostedv1alpha1.GroupVersion.Group},
				Resources: []string{"clauderunnerlocks"},
				Verbs:     []string{"create", "get"},
			}},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: runnerSA, Namespace: ns},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: runnerSA},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: sa.Name, Namespace: ns}},
		})).To(Succeed())
		pod = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "prod-runner-abc", Namespace: ns},
			Spec: corev1.PodSpec{
				ServiceAccountName: sa.Name,
				Containers:         []corev1.Container{{Name: builders.RunnerContainerName, Image: runnerImage}},
			},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())

		By("requesting a token bound to the pod")
		podClient = clientFor(requestToken(&authenticationv1.BoundObjectReference{
			Kind: "Pod", APIVersion: "v1", Name: pod.Name, UID: pod.UID,
		}))
	})

	// envtest runs no namespace controller, so the namespaces stay; delete
	// what the specs created in them. Runs before the policy is removed.
	AfterAll(func(ctx context.Context) {
		for _, n := range []string{ns, "lock-policy-other"} {
			Expect(k8sClient.DeleteAllOf(ctx, &selfhostedv1alpha1.ClaudeRunnerLock{}, client.InNamespace(n))).To(Succeed())
			Expect(k8sClient.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(n), client.GracePeriodSeconds(0))).To(Succeed())
			Expect(k8sClient.DeleteAllOf(ctx, &rbacv1.RoleBinding{}, client.InNamespace(n))).To(Succeed())
			Expect(k8sClient.DeleteAllOf(ctx, &rbacv1.Role{}, client.InNamespace(n))).To(Succeed())
			Expect(k8sClient.DeleteAllOf(ctx, &corev1.ServiceAccount{}, client.InNamespace(n))).To(Succeed())
		}
		Eventually(func(g Gomega) {
			for _, n := range []string{ns, "lock-policy-other"} {
				locks := &selfhostedv1alpha1.ClaudeRunnerLockList{}
				g.Expect(k8sClient.List(ctx, locks, client.InNamespace(n))).To(Succeed())
				g.Expect(locks.Items).To(BeEmpty())
				pods := &corev1.PodList{}
				g.Expect(k8sClient.List(ctx, pods, client.InNamespace(n))).To(Succeed())
				g.Expect(pods.Items).To(BeEmpty())
			}
		}, timeout, interval).Should(Succeed())
	})

	It("takes effect", func() {
		// The policy becomes active some seconds after it is created; until
		// then the create succeeds, so each attempt uses a fresh name.
		attempt := 0
		Eventually(func(g Gomega) {
			attempt++
			err := podClient.Create(ctx, lock(fmt.Sprintf("wrong-%d", attempt), pod.Name, ownerOf(pod.Name, pod.UID)))
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring(runnerLockPolicyMessage))
		}, timeout, interval).Should(Succeed())
	})

	It("lets a pod create its own lock", func() {
		Expect(podClient.Create(ctx, lock(string(pod.UID), pod.Name, ownerOf(pod.Name, pod.UID)))).To(Succeed())
	})

	It("lets a pod create its own lock with its runner's start in clock ticks", func() {
		own := lock(string(pod.UID), pod.Name, ownerOf(pod.Name, pod.UID))
		By("removing the lock the spec before created, as the pod has one name for a lock")
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, own))).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(own), &selfhostedv1alpha1.ClaudeRunnerLock{}))
		}, timeout, interval).Should(BeTrue())

		own.Spec.RunnerStartTicks = ptr.To[int64](4242)
		Expect(podClient.Create(ctx, own)).To(Succeed())
		stored := &selfhostedv1alpha1.ClaudeRunnerLock{}
		Expect(podClient.Get(ctx, client.ObjectKeyFromObject(own), stored)).To(Succeed())
		Expect(stored.Spec.RunnerStartTicks).To(HaveValue(Equal(int64(4242))))
	})

	It("rejects another name", func() {
		expectDenied(podClient.Create(ctx, lock("prod-runner-def", pod.Name, ownerOf(pod.Name, pod.UID))))
	})

	It("rejects another pod name in spec", func() {
		expectDenied(podClient.Create(ctx, lock(string(pod.UID), "prod-runner-def", ownerOf(pod.Name, pod.UID))))
	})

	It("rejects a second owner reference", func() {
		expectDenied(podClient.Create(ctx, lock(string(pod.UID), pod.Name,
			ownerOf(pod.Name, pod.UID), ownerOf("prod-runner-def", "00000000-0000-0000-0000-000000000001"))))
	})

	It("rejects an owner reference to another UID", func() {
		expectDenied(podClient.Create(ctx, lock(string(pod.UID), pod.Name,
			ownerOf(pod.Name, "00000000-0000-0000-0000-000000000001"))))
	})

	It("rejects a lock without an owner reference", func() {
		expectDenied(podClient.Create(ctx, lock(string(pod.UID), pod.Name)))
	})

	It("rejects a lock that carries a finalizer", func() {
		kept := lock(string(pod.UID), pod.Name, ownerOf(pod.Name, pod.UID))
		kept.Finalizers = []string{"example.com/keep"}
		err := podClient.Create(ctx, kept)
		if err == nil {
			// Should the policy let it through, remove it, so later specs see the API server as before.
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Patch(ctx, kept, client.RawPatch(types.MergePatchType,
					[]byte(`{"metadata":{"finalizers":null}}`)))).To(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, kept))).To(Succeed())
			})
		}
		expectDenied(err)
	})

	It("rejects a token that is not bound to a pod", func() {
		unbound := clientFor(requestToken(nil))
		expectDenied(unbound.Create(ctx, lock(string(pod.UID), pod.Name, ownerOf(pod.Name, pod.UID))))
	})

	It("rejects an owner reference with the pod's name and UID but another kind or apiVersion", func() {
		secret := ownerOf(pod.Name, pod.UID)
		secret.Kind = "Secret"
		apps := ownerOf(pod.Name, pod.UID)
		apps.APIVersion = "apps/v1"
		for _, owner := range []metav1.OwnerReference{secret, apps} {
			expectDenied(podClient.Create(ctx, lock(string(pod.UID), pod.Name, owner)))
		}
	})

	It("rejects a pod-bound token of a ServiceAccount in another namespace", func() {
		const otherNS = "lock-policy-other"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: otherNS}})).To(Succeed())
		otherSA := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: runnerSA, Namespace: otherNS}}
		Expect(k8sClient.Create(ctx, otherSA)).To(Succeed())
		By("giving it the rights in the lock's namespace, so that only the policy can refuse it")
		Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: runnerSA + "-other", Namespace: ns},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: runnerSA},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: otherSA.Name, Namespace: otherNS}},
		})).To(Succeed())
		otherPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "prod-runner-other", Namespace: otherNS},
			Spec: corev1.PodSpec{
				ServiceAccountName: otherSA.Name,
				Containers:         []corev1.Container{{Name: builders.RunnerContainerName, Image: runnerImage}},
			},
		}
		Expect(k8sClient.Create(ctx, otherPod)).To(Succeed())
		bound := ownerOf(otherPod.Name, otherPod.UID)
		req := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{
			ExpirationSeconds: ptr.To[int64](600),
			BoundObjectRef:    &authenticationv1.BoundObjectReference{Kind: bound.Kind, APIVersion: bound.APIVersion, Name: bound.Name, UID: bound.UID},
		}}
		Expect(k8sClient.SubResource("token").Create(ctx, otherSA, req)).To(Succeed())
		Expect(req.Status.Token).NotTo(BeEmpty(), "the TokenRequest returned no token")

		otherClient := clientFor(req.Status.Token)
		By("waiting until the API server authenticates the token and authorizes it by the new RoleBinding")
		// RBAC is decided from the API server's cache of RoleBindings, which
		// can lag the create; until then a create is refused by RBAC, not by
		// the policy. A get of an absent lock answers NotFound only once the
		// token is accepted and the Role's rights apply.
		Eventually(func(g Gomega) {
			err := otherClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "absent"}, &selfhostedv1alpha1.ClaudeRunnerLock{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected NotFound, got %v", err)
		}, timeout, interval).Should(Succeed())

		expectDenied(otherClient.Create(ctx, lock(string(otherPod.UID), otherPod.Name, ownerOf(otherPod.Name, otherPod.UID))))
	})

	It("does not apply to a user that is not a ServiceAccount", func() {
		Expect(k8sClient.Create(ctx, lock("any-name", "any"))).To(Succeed())
	})
})
