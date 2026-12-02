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
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/util/intstr"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
)

const (
	timeout  = 10 * time.Second
	interval = 200 * time.Millisecond

	envSecretName  = "env-secret"
	runnerName     = "platform-runner"
	hooksName      = "hooks"
	envName        = "platform"
	testEgressCIDR = "10.0.0.0/8"
	runnerImage    = "registry.local/runner:2.1.280"
)

var nsCounter int

func newNamespace(ctx context.Context) string {
	nsCounter++
	name := fmt.Sprintf("fixed-%d-%d", GinkgoParallelProcess(), nsCounter)
	Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
	return name
}

func envSecret(ns, key string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: envSecretName, Namespace: ns},
		Data: map[string][]byte{key: []byte("ccenvkey_test")}}
}

func fixedEnv(ns string) *selfhostedv1alpha1.ClaudeEnvironment {
	return &selfhostedv1alpha1.ClaudeEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: envName, Namespace: ns},
		Spec: selfhostedv1alpha1.ClaudeEnvironmentSpec{
			EnvironmentSecretRef: selfhostedv1alpha1.SecretKeyRef{Name: envSecretName},
			Runner:               selfhostedv1alpha1.RunnerSpec{Image: runnerImage},
			Fixed:                &selfhostedv1alpha1.FixedFleetSpec{Replicas: ptr.To[int32](2)},
		},
	}
}

func condition(ctx context.Context, key types.NamespacedName, t string) func() (*metav1.Condition, error) {
	return func() (*metav1.Condition, error) {
		env := &selfhostedv1alpha1.ClaudeEnvironment{}
		if err := k8sClient.Get(ctx, key, env); err != nil {
			return nil, err
		}
		c := meta.FindStatusCondition(env.Status.Conditions, t)
		if c == nil {
			return nil, fmt.Errorf("condition %s not set yet", t)
		}
		return c, nil
	}
}

func haveReason(status metav1.ConditionStatus, reason string) OmegaMatcher {
	return And(HaveField("Status", status), HaveField("Reason", reason))
}

// eventCount sums the occurrences of events with reason in ns; the recorder
// aggregates repeats of the same event into one object with a count.
func eventCount(ctx context.Context, ns, reason string) func() (int32, error) {
	return func() (int32, error) {
		list := &corev1.EventList{}
		if err := k8sClient.List(ctx, list, client.InNamespace(ns)); err != nil {
			return 0, err
		}
		var n int32
		for _, e := range list.Items {
			if e.Reason == reason {
				n += max(e.Count, 1)
			}
		}
		return n, nil
	}
}

// eventMessages lists the messages of events with reason in ns.
func eventMessages(ctx context.Context, ns, reason string) func() ([]string, error) {
	return func() ([]string, error) {
		list := &corev1.EventList{}
		if err := k8sClient.List(ctx, list, client.InNamespace(ns)); err != nil {
			return nil, err
		}
		var out []string
		for _, e := range list.Items {
			if e.Reason == reason {
				out = append(out, e.Message)
			}
		}
		return out, nil
	}
}

// poke updates an annotation so the environment is reconciled again.
func poke(ctx context.Context, key types.NamespacedName, value string) {
	ExpectWithOffset(1, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		env := &selfhostedv1alpha1.ClaudeEnvironment{}
		if err := k8sClient.Get(ctx, key, env); err != nil {
			return err
		}
		env.Annotations = map[string]string{"test/poke": value}
		return k8sClient.Update(ctx, env)
	})).To(Succeed())
}

var _ = Describe("ClaudeEnvironment fixed mode", func() {
	ctx := context.Background()

	It("creates a hardened Deployment and reports Ready once the Deployment is available", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := fixedEnv(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)

		dep := &appsv1.Deployment{}
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: runnerName, Namespace: ns}, dep)
		}, timeout, interval).Should(Succeed())
		Expect(*dep.Spec.Replicas).To(Equal(int32(2)))
		Expect(*dep.Spec.Template.Spec.TerminationGracePeriodSeconds).To(Equal(int64(80)))
		Expect(dep.Spec.Template.Spec.Containers[0].Args[:3]).To(Equal([]string{"self-hosted-runner", "--environment-secret-file", "/etc/claude/environment-secret"}))
		Expect(dep.OwnerReferences).To(HaveLen(1))
		Expect(dep.OwnerReferences[0].Name).To(Equal(envName))
		Expect(dep.Spec.Template.Annotations).To(HaveKey(selfhostedv1alpha1.AnnotationConfigHash))

		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionSecretFound), timeout, interval).Should(haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonSecretFound))
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionFleetAvailable), timeout, interval).Should(HaveField("Status", metav1.ConditionFalse))
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionSecretOnRunners), timeout, interval).Should(haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonFixedModeSecretOnPods))

		// Simulate the deployment controller.
		dep.Status.Replicas, dep.Status.ReadyReplicas, dep.Status.AvailableReplicas, dep.Status.UpdatedReplicas = 2, 2, 2, 2
		dep.Status.ObservedGeneration = dep.Generation
		dep.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "MinimumReplicasAvailable"}}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())

		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionReady), timeout, interval).Should(HaveField("Status", metav1.ConditionTrue))
		got := &selfhostedv1alpha1.ClaudeEnvironment{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Mode).To(Equal("fixed"))
		Expect(got.Status.ComputedDrainBudgetSeconds).To(Equal(int64(80)))
		Expect(got.Status.Fixed.ReadyReplicas).To(Equal(int32(2)))
		Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))
		Eventually(eventMessages(ctx, ns, selfhostedv1alpha1.ReasonCreated), timeout, interval).Should(
			ContainElement(ContainSubstring("Deployment platform-runner")))
	})

	It("reports SecretMissing and creates no Deployment when the Secret is absent", func() {
		ns := newNamespace(ctx)
		env := fixedEnv(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionSecretFound), timeout, interval).Should(haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonSecretMissing))
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionReady), timeout, interval).Should(haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonSecretMissing))
		Consistently(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: runnerName, Namespace: ns}, &appsv1.Deployment{})
		}, 2*time.Second, interval).ShouldNot(Succeed())

		// Creating the Secret later recovers without any change to the environment.
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionSecretFound), timeout, interval).Should(HaveField("Status", metav1.ConditionTrue))
	})

	It("reports SecretKeyMissing when the Secret lacks the configured key", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "wrong-key"))).To(Succeed())
		env := fixedEnv(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionSecretFound), timeout, interval).Should(haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonSecretKeyMissing))
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionReady), timeout, interval).Should(haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonSecretKeyMissing))
		Consistently(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: runnerName, Namespace: ns}, &appsv1.Deployment{})
		}, 2*time.Second, interval).ShouldNot(Succeed())
	})

	It("reports ConfigMapMissing and creates no Deployment when a referenced ConfigMap is absent", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := fixedEnv(ns)
		env.Spec.Runner.LifecycleHooks = &selfhostedv1alpha1.ConfigMapRef{Name: hooksName}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonConfigMapMissing))
		Consistently(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: runnerName, Namespace: ns}, &appsv1.Deployment{})
		}, 2*time.Second, interval).ShouldNot(Succeed())
	})

	It("rolls the pod template when a referenced ConfigMap or the Secret changes", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: hooksName, Namespace: ns}, Data: map[string]string{"checkout": "v1"}}
		Expect(k8sClient.Create(ctx, cm)).To(Succeed())
		env := fixedEnv(ns)
		env.Spec.Runner.LifecycleHooks = &selfhostedv1alpha1.ConfigMapRef{Name: hooksName}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())

		hash := func() (string, error) {
			dep := &appsv1.Deployment{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: runnerName, Namespace: ns}, dep); err != nil {
				return "", err
			}
			return dep.Spec.Template.Annotations[selfhostedv1alpha1.AnnotationConfigHash], nil
		}
		var h1 string
		Eventually(func() error { var err error; h1, err = hash(); return err }, timeout, interval).Should(Succeed())

		cm.Data["checkout"] = "v2"
		Expect(k8sClient.Update(ctx, cm)).To(Succeed())
		Eventually(hash, timeout, interval).ShouldNot(Equal(h1))

		var h2 string
		Eventually(func() error { var err error; h2, err = hash(); return err }, timeout, interval).Should(Succeed())
		sec := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: envSecretName, Namespace: ns}, sec)).To(Succeed())
		sec.Data["environment-secret"] = []byte("ccenvkey_rotated")
		Expect(k8sClient.Update(ctx, sec)).To(Succeed())
		Eventually(hash, timeout, interval).ShouldNot(Equal(h2))
	})

	It("mounts each host-config key as a plain file in the fixed fleet template", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: hostConfigName, Namespace: ns},
			Data: map[string]string{settingsKey: "{}", "CLAUDE.md": ""}})).To(Succeed())
		env := fixedEnv(ns)
		env.Spec.Runner.HostConfig = &selfhostedv1alpha1.ConfigMapRef{Name: hostConfigName}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())

		dep := &appsv1.Deployment{}
		Eventually(func() error { return k8sClient.Get(ctx, types.NamespacedName{Name: runnerName, Namespace: ns}, dep) }, timeout, interval).Should(Succeed())
		Expect(dep.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElements(
			corev1.VolumeMount{Name: hostConfigVolume, MountPath: builders.HostConfigMountPath + "/CLAUDE.md", SubPath: "CLAUDE.md", ReadOnly: true},
			corev1.VolumeMount{Name: hostConfigVolume, MountPath: builders.HostConfigMountPath + "/" + settingsKey, SubPath: settingsKey, ReadOnly: true},
		))
		Expect(dep.Spec.Template.Spec.Containers[0].VolumeMounts).NotTo(ContainElement(HaveField("MountPath", builders.HostConfigMountPath)))
	})

	namesNoServiceAccount := And(HaveField("Spec.ServiceAccountName", BeEmpty()), HaveField("Spec.DeprecatedServiceAccount", BeEmpty()))

	It("removes the pod template's ServiceAccount from the fleet when the environment no longer names it", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := fixedEnv(ns)
		sa := "fleet-sa"
		env.Spec.Runner.PodTemplate.ServiceAccountName = sa
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		Eventually(fleetTemplate(ctx, ns), timeout, interval).Should(HaveField("Spec.ServiceAccountName", sa))

		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.Runner.PodTemplate.ServiceAccountName = "" })
		Eventually(fleetTemplate(ctx, ns), timeout, interval).Should(namesNoServiceAccount)
	})

	It("clears the ServiceAccount an earlier version left in the fleet's pod template", func() {
		ns := newNamespace(ctx)
		env := fixedEnv(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		By("holding the operator back from the workload until the leftover is in place")
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionSecretFound), timeout, interval).Should(
			haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonSecretMissing))

		By("applying the fleet as earlier versions did: the name with a ServiceAccount, then without, never the alias")
		oldApply := func(sa string) *appsv1.Deployment {
			old := env.DeepCopy()
			old.Spec.Runner.PodTemplate.ServiceAccountName = sa
			dep := builders.FixedDeployment(old, "old", nil)
			dep.Spec.Template.Spec.DeprecatedServiceAccount = "" //nolint:staticcheck // the earlier versions left it unset
			ExpectWithOffset(1, controllerutil.SetControllerReference(env, dep, k8sClient.Scheme())).To(Succeed())
			//nolint:staticcheck // typed-object server-side apply, as the operator does
			ExpectWithOffset(1, k8sClient.Patch(ctx, dep, client.Apply, client.ForceOwnership,
				client.FieldOwner(selfhostedv1alpha1.FieldOwner))).To(Succeed())
			return dep
		}
		sa := "fleet-sa"
		oldApply(sa)
		left := oldApply("")
		Expect(left.Spec.Template.Spec).To(And(HaveField("ServiceAccountName", sa), HaveField("DeprecatedServiceAccount", sa)),
			"the alias the API server filled in survives the apply and is read back as the name")

		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		Eventually(fleetTemplate(ctx, ns), timeout, interval).Should(And(namesNoServiceAccount,
			HaveField("Annotations", HaveKeyWithValue(selfhostedv1alpha1.AnnotationConfigHash, Not(Equal("old"))))))
		Consistently(fleetTemplate(ctx, ns), "2s", interval).Should(namesNoServiceAccount)
	})

	It("keeps a ServiceAccount another field manager set on a fleet whose environment names none", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := fixedEnv(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		Eventually(fleetTemplate(ctx, ns), timeout, interval).Should(namesNoServiceAccount)

		By("setting the name as kubectl set serviceaccount would")
		dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: runnerName, Namespace: ns}}
		Expect(k8sClient.Patch(ctx, dep, client.RawPatch(types.StrategicMergePatchType,
			[]byte(`{"spec":{"template":{"spec":{"serviceAccountName":"team-sa"}}}}`)), client.FieldOwner("kubectl-set"))).To(Succeed())
		generation := dep.Generation

		for _, pass := range []string{"1", "2"} {
			poke(ctx, key, pass)
			Consistently(fleetTemplate(ctx, ns), "2s", interval).Should(HaveField("Spec.ServiceAccountName", "team-sa"))
		}
		Expect(fleetGeneration(ctx, ns)()).To(Equal(generation))
	})

	It("removes a ServiceAccount the operator's own field manager set by an update on a fleet whose environment names none", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := fixedEnv(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		Eventually(fleetTemplate(ctx, ns), timeout, interval).Should(namesNoServiceAccount)

		By("setting the name by an update under the operator's own manager name")
		dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: runnerName, Namespace: ns}}
		Expect(k8sClient.Patch(ctx, dep, client.RawPatch(types.StrategicMergePatchType,
			[]byte(`{"spec":{"template":{"spec":{"serviceAccountName":"team-sa"}}}}`)),
			client.FieldOwner(selfhostedv1alpha1.FieldOwner))).To(Succeed())
		Expect(dep.Spec.Template.Spec.ServiceAccountName).To(Equal("team-sa"))

		poke(ctx, key, "1")
		Eventually(fleetTemplate(ctx, ns), timeout, interval).Should(namesNoServiceAccount)
	})

	It("keeps a user grace period that is too short and flags it as Degraded", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := fixedEnv(ns)
		env.Spec.Runner.TerminationGracePeriodSeconds = ptr.To[int64](30)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonGracePeriodTooShort))
		dep := &appsv1.Deployment{}
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: runnerName, Namespace: ns}, dep)
		}, timeout, interval).Should(Succeed())
		Expect(*dep.Spec.Template.Spec.TerminationGracePeriodSeconds).To(Equal(int64(30)))

		// A Warning is emitted on the transition to Degraded only, not on every pass.
		Eventually(eventCount(ctx, ns, selfhostedv1alpha1.ReasonGracePeriodTooShort), timeout, interval).Should(Equal(int32(1)))
		poke(ctx, key, "1")
		poke(ctx, key, "2")
		Consistently(eventCount(ctx, ns, selfhostedv1alpha1.ReasonGracePeriodTooShort), 3*time.Second, interval).Should(Equal(int32(1)))
	})

	It("creates a StatefulSet for a persistent workspace and removes a stale Deployment", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := fixedEnv(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: runnerName, Namespace: ns}, &appsv1.Deployment{})
		}, timeout, interval).Should(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), env)).To(Succeed())
		env.Spec.Runner.Settings.LockToAccount = "user_123"
		env.Spec.Fixed.PersistentWorkspace = &selfhostedv1alpha1.PersistentWorkspaceSpec{
			VolumeClaimTemplate: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceStorage: mustQuantity("10Gi")}}}}
		Expect(k8sClient.Update(ctx, env)).To(Succeed())

		sts := &appsv1.StatefulSet{}
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: runnerName, Namespace: ns}, sts)
		}, timeout, interval).Should(Succeed())
		Expect(sts.Spec.VolumeClaimTemplates[0].Name).To(Equal(builders.WorkspaceVolume))
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: runnerName, Namespace: ns}, &appsv1.Deployment{})
		}, timeout, interval).ShouldNot(Succeed())
	})

	It("reports WorkloadApplyFailed and not Ready when the StatefulSet cannot be applied", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := fixedEnv(ns)
		env.Spec.Runner.Settings.LockToAccount = "user_123"
		env.Spec.Fixed.PersistentWorkspace = &selfhostedv1alpha1.PersistentWorkspaceSpec{
			VolumeClaimTemplate: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceStorage: mustQuantity("10Gi")}}}}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)

		sts := &appsv1.StatefulSet{}
		stsKey := types.NamespacedName{Name: runnerName, Namespace: ns}
		Eventually(func() error { return k8sClient.Get(ctx, stsKey, sts) }, timeout, interval).Should(Succeed())
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionFleetAvailable), timeout, interval).ShouldNot(BeNil())

		// Simulate the StatefulSet controller so the fleet is Ready before the change.
		sts.Status.Replicas, sts.Status.ReadyReplicas, sts.Status.UpdatedReplicas = 2, 2, 2
		sts.Status.ObservedGeneration = sts.Generation
		Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionReady), timeout, interval).Should(HaveField("Status", metav1.ConditionTrue))
		Expect(k8sClient.Get(ctx, stsKey, sts)).To(Succeed())
		generation := sts.Generation

		// volumeClaimTemplates accessModes are immutable (KEP-4650 relaxes only
		// the storage request), so this apply is rejected.
		Expect(k8sClient.Get(ctx, key, env)).To(Succeed())
		env.Spec.Fixed.PersistentWorkspace.VolumeClaimTemplate.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}
		Expect(k8sClient.Update(ctx, env)).To(Succeed())

		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionFleetAvailable), timeout, interval).Should(
			And(haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonWorkloadApplyFailed),
				HaveField("Message", ContainSubstring("StatefulSet"))))
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionReady), timeout, interval).Should(
			haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonWorkloadApplyFailed))
		got := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, stsKey, got)).To(Succeed())
		Expect(got.Generation).To(Equal(generation))
		Expect(got.Spec.VolumeClaimTemplates[0].Spec.AccessModes).To(Equal([]corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}))
		Eventually(func() (*selfhostedv1alpha1.FixedFleetStatus, error) {
			e := &selfhostedv1alpha1.ClaudeEnvironment{}
			err := k8sClient.Get(ctx, key, e)
			return e.Status.Fixed, err
		}, timeout, interval).Should(BeNil())
	})

	It("keeps a stable Degraded message and ResourceVersion with several missing ConfigMaps", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := fixedEnv(ns)
		env.Spec.Runner.LifecycleHooks = &selfhostedv1alpha1.ConfigMapRef{Name: hooksName}
		env.Spec.Runner.HostConfig = &selfhostedv1alpha1.ConfigMapRef{Name: "cfg"}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonConfigMapMissing))

		snapshot := func() (string, error) {
			got := &selfhostedv1alpha1.ClaudeEnvironment{}
			if err := k8sClient.Get(ctx, key, got); err != nil {
				return "", err
			}
			c := meta.FindStatusCondition(got.Status.Conditions, selfhostedv1alpha1.ConditionDegraded)
			if c == nil {
				return "", fmt.Errorf("Degraded not set")
			}
			return c.Message + "|" + got.ResourceVersion, nil
		}
		var first string
		Eventually(func() error { var err error; first, err = snapshot(); return err }, timeout, interval).Should(Succeed())
		Consistently(snapshot, 3*time.Second, interval).Should(Equal(first))
	})

	It("creates a default-deny egress NetworkPolicy when enabled and deletes it when disabled", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := fixedEnv(ns)
		tcp := corev1.ProtocolTCP
		sink := networkingv1.NetworkPolicyEgressRule{
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: new(intstr.FromInt32(8080))}},
			To:    []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "sink"}}}},
		}
		env.Spec.Runner.NetworkPolicy = &selfhostedv1alpha1.NetworkPolicySpec{Enabled: true, EgressCIDRs: []string{testEgressCIDR}, AdditionalEgress: []networkingv1.NetworkPolicyEgressRule{sink}}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		npKey := types.NamespacedName{Name: builders.NetworkPolicyName(env), Namespace: ns}

		np := &networkingv1.NetworkPolicy{}
		Eventually(func() error { return k8sClient.Get(ctx, npKey, np) }, timeout, interval).Should(Succeed())
		Expect(np.Name).To(Equal(envName + "-egress"))
		Expect(np.Spec.PodSelector.MatchLabels).To(Equal(map[string]string{selfhostedv1alpha1.LabelEnvironment: envName}))
		Expect(np.Spec.PolicyTypes).To(Equal([]networkingv1.PolicyType{networkingv1.PolicyTypeEgress}))
		Expect(np.Spec.Egress).To(HaveLen(3))
		Expect(np.Spec.Egress[0].To[0].PodSelector.MatchLabels).To(HaveKeyWithValue("k8s-app", "kube-dns"))
		Expect(np.Spec.Egress[2]).To(Equal(sink))
		Expect(np.OwnerReferences).To(HaveLen(1))
		Expect(np.OwnerReferences[0].Name).To(Equal(envName))
		By("creating no API server policy in fixed mode, which has no orchestrator")
		Consistently(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: builders.APIServerNetworkPolicyName(env), Namespace: ns}, &networkingv1.NetworkPolicy{}))
		}, time.Second, interval).Should(BeTrue())

		Expect(k8sClient.Get(ctx, key, env)).To(Succeed())
		env.Spec.Runner.NetworkPolicy.Enabled = false
		Expect(k8sClient.Update(ctx, env)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, npKey, &networkingv1.NetworkPolicy{}))
		}, timeout, interval).Should(BeTrue())
	})

	It("lets the on-demand orchestrator reach the API server and removes both policies when disabled", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := onDemandEnvObj(ns)
		env.Spec.Runner.NetworkPolicy = &selfhostedv1alpha1.NetworkPolicySpec{Enabled: true, EgressCIDRs: []string{testEgressCIDR}}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		egressKey := types.NamespacedName{Name: builders.NetworkPolicyName(env), Namespace: ns}
		apiKey := types.NamespacedName{Name: builders.APIServerNetworkPolicyName(env), Namespace: ns}

		Eventually(func() error { return k8sClient.Get(ctx, egressKey, &networkingv1.NetworkPolicy{}) }, timeout, interval).Should(Succeed())
		np := &networkingv1.NetworkPolicy{}
		Eventually(func() error { return k8sClient.Get(ctx, apiKey, np) }, timeout, interval).Should(Succeed())
		Expect(np.Name).To(Equal(env.Name + "-egress-apiserver"))
		Expect(np.Spec.PodSelector.MatchLabels).To(Equal(builders.OrchestratorSelectorLabels(env)))
		Expect(np.Labels).To(And(HaveKeyWithValue(selfhostedv1alpha1.LabelEnvironment, env.Name), HaveKeyWithValue(selfhostedv1alpha1.LabelPartOf, selfhostedv1alpha1.PartOfValue)))

		eps := &corev1.Endpoints{} //nolint:staticcheck // mirrors the controller read
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: "kubernetes"}, eps)).To(Succeed())
		var cidrs []string
		for _, sub := range eps.Subsets {
			for _, a := range sub.Addresses {
				cidrs = append(cidrs, a.IP+"/32")
			}
		}
		Expect(cidrs).NotTo(BeEmpty())
		Expect(np.Spec.Egress).To(HaveLen(1))
		for _, peer := range np.Spec.Egress[0].To {
			Expect(peer.IPBlock.CIDR).To(HaveSuffix("/32"))
			Expect(cidrs).To(ContainElement(peer.IPBlock.CIDR))
		}
		Expect(np.Spec.Egress[0].To).To(HaveLen(len(cidrs)))

		Expect(k8sClient.Get(ctx, key, env)).To(Succeed())
		env.Spec.Runner.NetworkPolicy.Enabled = false
		Expect(k8sClient.Update(ctx, env)).To(Succeed())
		for _, k := range []types.NamespacedName{egressKey, apiKey} {
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, k, &networkingv1.NetworkPolicy{}))
			}, timeout, interval).Should(BeTrue(), k.Name)
		}
	})

	It("reports an API server endpoints failure as WorkloadApplyFailed and never applies the default-deny policy", func() {
		envReader.fail.Store(true)
		DeferCleanup(func() { envReader.fail.Store(false) })
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := onDemandEnvObj(ns)
		env.Spec.Runner.NetworkPolicy = &selfhostedv1alpha1.NetworkPolicySpec{Enabled: true, EgressCIDRs: []string{testEgressCIDR}}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)

		Eventually(func(g Gomega) {
			c, err := condition(ctx, key, selfhostedv1alpha1.ConditionFleetAvailable)()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(c.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(c.Reason).To(Equal(selfhostedv1alpha1.ReasonWorkloadApplyFailed))
			g.Expect(c.Message).To(ContainSubstring("injected endpoints failure"))
		}, timeout, interval).Should(Succeed())
		Consistently(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: builders.NetworkPolicyName(env), Namespace: ns}, &networkingv1.NetworkPolicy{}))
		}, 2*time.Second, interval).Should(BeTrue())
	})

	It("builds the API server policy from configured endpoints without reading default/kubernetes", func() {
		// A failing Endpoints read proves the configured list is the only source:
		// with the read attempted, neither policy would ever be applied.
		envReader.fail.Store(true)
		DeferCleanup(func() { envReader.fail.Store(false) })
		envReconciler.SetAPIServerEndpoints([]netip.AddrPort{
			netip.MustParseAddrPort("192.0.2.10:6443"), netip.MustParseAddrPort("192.0.2.11:443"),
		})
		DeferCleanup(func() { envReconciler.SetAPIServerEndpoints(nil) })
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := onDemandEnvObj(ns)
		env.Spec.Runner.NetworkPolicy = &selfhostedv1alpha1.NetworkPolicySpec{Enabled: true, EgressCIDRs: []string{testEgressCIDR}}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())

		np := &networkingv1.NetworkPolicy{}
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: builders.APIServerNetworkPolicyName(env), Namespace: ns}, np)
		}, timeout, interval).Should(Succeed())
		Expect(np.Spec.Egress).To(HaveLen(1))
		cidrs := make([]string, 0, len(np.Spec.Egress[0].To))
		for _, peer := range np.Spec.Egress[0].To {
			cidrs = append(cidrs, peer.IPBlock.CIDR)
		}
		Expect(cidrs).To(Equal([]string{"192.0.2.10/32", "192.0.2.11/32"}))
		ports := make([]int32, 0, len(np.Spec.Egress[0].Ports))
		for _, p := range np.Spec.Egress[0].Ports {
			ports = append(ports, p.Port.IntVal)
		}
		Expect(ports).To(Equal([]int32{6443, 443}))
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: builders.NetworkPolicyName(env), Namespace: ns}, &networkingv1.NetworkPolicy{})
		}, timeout, interval).Should(Succeed())
	})

	It("reports a NetworkPolicy delete failure as WorkloadDeleteFailed", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := fixedEnv(ns)
		env.Spec.Runner.NetworkPolicy = &selfhostedv1alpha1.NetworkPolicySpec{Enabled: true, EgressCIDRs: []string{testEgressCIDR}}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		npKey := types.NamespacedName{Name: builders.NetworkPolicyName(env), Namespace: ns}
		Eventually(func() error { return k8sClient.Get(ctx, npKey, &networkingv1.NetworkPolicy{}) }, timeout, interval).Should(Succeed())

		envClient.failNetworkPolicyDelete.Store(true)
		DeferCleanup(func() { envClient.failNetworkPolicyDelete.Store(false) })
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, key, env); err != nil {
				return err
			}
			env.Spec.Runner.NetworkPolicy.Enabled = false
			return k8sClient.Update(ctx, env)
		})).To(Succeed())
		Eventually(func(g Gomega) {
			c, err := condition(ctx, key, selfhostedv1alpha1.ConditionFleetAvailable)()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(c.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(c.Reason).To(Equal(selfhostedv1alpha1.ReasonWorkloadDeleteFailed))
			g.Expect(c.Message).To(HavePrefix("could not delete NetworkPolicy"))
			g.Expect(c.Message).To(ContainSubstring("injected NetworkPolicy delete failure"))
		}, timeout, interval).Should(Succeed())
		Expect(k8sClient.Get(ctx, npKey, &networkingv1.NetworkPolicy{})).To(Succeed())

		envClient.failNetworkPolicyDelete.Store(false)
		poke(ctx, key, "1")
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, npKey, &networkingv1.NetworkPolicy{}))
		}, timeout, interval).Should(BeTrue())
	})

	It("marks the environment Degraded when runner pods keep failing at start", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := fixedEnv(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionFleetAvailable), timeout, interval).ShouldNot(BeNil())

		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "platform-runner-abc", Namespace: ns,
			Labels: builders.RunnerSelectorLabels(env)},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: builders.RunnerContainerName, Image: runnerImage}}}}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		now := metav1.Now()
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: builders.RunnerContainerName, RestartCount: 3,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 1, StartedAt: metav1.NewTime(now.Add(-5 * time.Second)), FinishedAt: now,
				Message: "[runner:fatal] --use-anthropic-git-proxy requires --capacity 1"}}}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(
			And(haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonRunnerFailedStart),
				HaveField("Message", ContainSubstring("[runner:fatal]"))))
	})
})

func mustQuantity(s string) resource.Quantity { return resource.MustParse(s) }

func TestDeleteFailureIsReported(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, rbacv1.AddToScheme, networkingv1.AddToScheme, selfhostedv1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	// The environment has neither an access list nor a network policy, so its
	// runner Role and egress NetworkPolicy are no longer needed; deleting them fails.
	env := fixedEnv("delete-fails")
	env.UID = "00000000-0000-4000-8000-0000000000ee"
	cases := []struct {
		obj       client.Object
		reconcile func(*ClaudeEnvironmentReconciler, *selfhostedv1alpha1.ClaudeEnvironment, *statusPass) error
	}{
		{&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: builders.RunnerRBACName(env), Namespace: env.Namespace}},
			func(r *ClaudeEnvironmentReconciler, e *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass) error {
				return r.reconcileRunnerRBAC(context.Background(), e, pass)
			}},
		{&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: builders.EnvironmentNetworkPolicy(env).Name, Namespace: env.Namespace}},
			func(r *ClaudeEnvironmentReconciler, e *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass) error {
				return r.reconcileNetworkPolicy(context.Background(), e, pass)
			}},
	}
	for _, tc := range cases {
		kind := reflect.TypeOf(tc.obj).Elem().Name()
		t.Run(kind, func(t *testing.T) {
			if err := controllerutil.SetControllerReference(env, tc.obj, scheme); err != nil {
				t.Fatal(err)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(env.DeepCopy(), tc.obj).WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if reflect.TypeOf(obj) == reflect.TypeOf(tc.obj) && obj.GetName() == tc.obj.GetName() {
						return apierrors.NewForbidden(schema.GroupResource{}, obj.GetName(), errors.New("injected"))
					}
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()
			rec := record.NewFakeRecorder(10)
			r := &ClaudeEnvironmentReconciler{Client: c, Reader: c, Scheme: scheme, Recorder: rec}
			e := env.DeepCopy()
			pass := newStatusPass(e)

			if err := tc.reconcile(r, e, pass); !apierrors.IsForbidden(err) {
				t.Fatalf("reconcile = %v, want the failed delete", err)
			}
			want := "could not delete " + kind + " (Forbidden)"
			if c := meta.FindStatusCondition(e.Status.Conditions, selfhostedv1alpha1.ConditionFleetAvailable); c == nil ||
				c.Status != metav1.ConditionFalse || c.Reason != selfhostedv1alpha1.ReasonWorkloadDeleteFailed || !strings.HasPrefix(c.Message, want) {
				t.Errorf("FleetAvailable = %+v, want False, reason %s, with a message that starts %q", c, selfhostedv1alpha1.ReasonWorkloadDeleteFailed, want)
			}
			close(rec.Events)
			var events []string
			for ev := range rec.Events {
				events = append(events, ev)
			}
			if len(events) != 1 || !strings.HasPrefix(events[0], corev1.EventTypeWarning+" "+selfhostedv1alpha1.ReasonWorkloadDeleteFailed+" "+want) {
				t.Errorf("events = %q, want one Warning that names the %s", events, kind)
			}
		})
	}
}

// A protected fleet without the operator's image reconciles its runner RBAC
// before it reports HookImageUnset, so a failed apply is what FleetAvailable
// shows, and the image is reported only once the RBAC is in place.
func TestHookImageUnsetComesAfterTheRunnerRBAC(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, rbacv1.AddToScheme, selfhostedv1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	env := protectedFleet("hook-unset-rbac")
	env.UID = "00000000-0000-4000-8000-0000000000ef"
	failing := true
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(env.DeepCopy()).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.ServiceAccount); ok && failing {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "serviceaccounts"}, obj.GetName(), errors.New("injected"))
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	r := &ClaudeEnvironmentReconciler{Client: c, Reader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(10)}
	reasons := func(pass *statusPass) []string {
		out := make([]string, 0, len(pass.events))
		for _, ev := range pass.events {
			out = append(out, ev.reason)
		}
		return out
	}

	e := env.DeepCopy()
	pass := newStatusPass(e)
	if _, err := r.reconcileFixed(ctx, e, pass, nil, nil); !apierrors.IsForbidden(err) {
		t.Fatalf("reconcileFixed = %v, want the failed apply", err)
	}
	if got := meta.FindStatusCondition(e.Status.Conditions, selfhostedv1alpha1.ConditionFleetAvailable); got == nil ||
		got.Reason != selfhostedv1alpha1.ReasonWorkloadApplyFailed || !strings.HasPrefix(got.Message, "could not apply ServiceAccount") {
		t.Errorf("FleetAvailable = %+v, want WorkloadApplyFailed for the ServiceAccount", got)
	}
	if got := reasons(pass); len(got) != 0 {
		t.Errorf("queued events %q on a pass whose RBAC failed, want none", got)
	}

	failing = false
	e = env.DeepCopy()
	pass = newStatusPass(e)
	if _, err := r.reconcileFixed(ctx, e, pass, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := meta.FindStatusCondition(e.Status.Conditions, selfhostedv1alpha1.ConditionFleetAvailable); got == nil ||
		got.Reason != selfhostedv1alpha1.ReasonHookImageUnset {
		t.Errorf("FleetAvailable = %+v, want HookImageUnset", got)
	}
	if got := reasons(pass); len(got) != 1 || got[0] != selfhostedv1alpha1.ReasonHookImageUnset {
		t.Errorf("queued events %q, want one HookImageUnset", got)
	}
	key := types.NamespacedName{Name: builders.RunnerRBACName(env), Namespace: env.Namespace}
	for _, obj := range []client.Object{&corev1.ServiceAccount{}, &rbacv1.Role{}, &rbacv1.RoleBinding{}} {
		if err := c.Get(ctx, key, obj); err != nil {
			t.Errorf("runner %T: %v", obj, err)
		}
	}
}

func TestTemplateServiceAccountOwned(t *testing.T) {
	entry := func(manager string, op metav1.ManagedFieldsOperationType, fields string) metav1.ManagedFieldsEntry {
		return metav1.ManagedFieldsEntry{Manager: manager, Operation: op, FieldsType: "FieldsV1",
			FieldsV1: metav1.NewFieldsV1(fields)}
	}
	const owns = `{"f:spec":{"f:template":{"f:spec":{"f:serviceAccountName":{}}}}}`
	const ownsAlias = `{"f:spec":{"f:template":{"f:spec":{"f:serviceAccount":{}}}}}`
	const other = `{"f:spec":{"f:template":{"f:spec":{"f:containers":{}}}}}`
	cases := []struct {
		name    string
		entries []metav1.ManagedFieldsEntry
		want    bool
	}{
		{"no entries", nil, false},
		{"another manager owns the name", []metav1.ManagedFieldsEntry{entry("kubectl-set", metav1.ManagedFieldsOperationUpdate, owns)}, true},
		{"another manager owns the alias", []metav1.ManagedFieldsEntry{entry("kubectl-set", metav1.ManagedFieldsOperationUpdate, ownsAlias)}, true},
		{"another manager owns other fields", []metav1.ManagedFieldsEntry{entry("kubectl-set", metav1.ManagedFieldsOperationUpdate, other)}, false},
		{"the operator owns the name by an update", []metav1.ManagedFieldsEntry{
			entry(selfhostedv1alpha1.FieldOwner, metav1.ManagedFieldsOperationUpdate, owns)}, false},
		{"the operator owns the name by an apply", []metav1.ManagedFieldsEntry{
			entry(selfhostedv1alpha1.FieldOwner, metav1.ManagedFieldsOperationApply, owns)}, false},
		{"the operator and another manager own the name", []metav1.ManagedFieldsEntry{
			entry(selfhostedv1alpha1.FieldOwner, metav1.ManagedFieldsOperationUpdate, owns),
			entry("kubectl-set", metav1.ManagedFieldsOperationUpdate, owns)}, true},
		{"another manager's entry cannot be read", []metav1.ManagedFieldsEntry{entry("kubectl-set", metav1.ManagedFieldsOperationUpdate, `{`)}, true},
		{"the operator's own entry cannot be read", []metav1.ManagedFieldsEntry{
			entry(selfhostedv1alpha1.FieldOwner, metav1.ManagedFieldsOperationUpdate, `{`)}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := templateServiceAccountOwned(tc.entries); got != tc.want {
				t.Errorf("templateServiceAccountOwned = %v, want %v", got, tc.want)
			}
		})
	}
}

// protectedFleet is a fixed fleet of two runners with an access list in
// Enforce mode.
func protectedFleet(ns string) *selfhostedv1alpha1.ClaudeEnvironment {
	env := fixedEnv(ns)
	env.Spec.Authorization = accessListSpec(selfhostedv1alpha1.AuthorizationEnforce)
	return env
}

// fleetTemplate reads the pod template of the fleet's Deployment in ns.
func fleetTemplate(ctx context.Context, ns string) func() (corev1.PodTemplateSpec, error) {
	return func() (corev1.PodTemplateSpec, error) {
		dep := &appsv1.Deployment{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: runnerName, Namespace: ns}, dep)
		return dep.Spec.Template, err
	}
}

// fleetGeneration reads the metadata.generation of the fleet's Deployment in ns.
func fleetGeneration(ctx context.Context, ns string) func() (int64, error) {
	return func() (int64, error) {
		dep := &appsv1.Deployment{}
		err := k8sClient.Get(ctx, types.NamespacedName{Name: runnerName, Namespace: ns}, dep)
		return dep.Generation, err
	}
}

// fleetPod creates a runner pod of env by hand, as the Deployment would;
// checked pods carry the access-check label and the installer of the fleet's
// current pod template (without its volume mounts).
func fleetPod(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, name string, checked bool) *corev1.Pod {
	labels := builders.RunnerSelectorLabels(env)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace, Labels: labels},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: builders.RunnerContainerName, Image: runnerImage}}}}
	if checked {
		labels[selfhostedv1alpha1.LabelAccessCheck] = "true"
		tpl, err := fleetTemplate(ctx, env.Namespace)()
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		for _, c := range tpl.Spec.InitContainers {
			if c.Name == builders.AccessCheckInitContainerName {
				c.VolumeMounts = nil
				pod.Spec.InitContainers = append(pod.Spec.InitContainers, c)
			}
		}
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, pod)).To(Succeed())
	return pod
}

func hasInitContainer(name string) OmegaMatcher {
	return HaveField("Spec.InitContainers", ContainElement(HaveField("Name", name)))
}

var _ = Describe("ClaudeEnvironment protected fixed fleet", func() {
	ctx := context.Background()
	const bypassed = "AccessCheckBypassed"

	// start creates the Secret, the access list and env, and waits for the
	// fleet's Deployment.
	start := func(env *selfhostedv1alpha1.ClaudeEnvironment) types.NamespacedName {
		ExpectWithOffset(1, k8sClient.Create(ctx, envSecret(env.Namespace, "environment-secret"))).To(Succeed())
		ExpectWithOffset(1, k8sClient.Create(ctx, accessList(env.Namespace, alice))).To(Succeed())
		ExpectWithOffset(1, k8sClient.Create(ctx, env)).To(Succeed())
		EventuallyWithOffset(1, fleetTemplate(ctx, env.Namespace), timeout, interval).Should(
			HaveField("Labels", HaveKeyWithValue(selfhostedv1alpha1.LabelAccessCheck, "true")))
		return client.ObjectKeyFromObject(env)
	}

	It("builds a protected fleet whose pods run the check", func() {
		env := protectedFleet(newNamespace(ctx))
		key := start(env)

		tpl, err := fleetTemplate(ctx, env.Namespace)()
		Expect(err).NotTo(HaveOccurred())
		Expect(tpl.Spec.ServiceAccountName).To(Equal(envName + "-runner"))
		Expect(tpl.Spec.InitContainers[0].Name).To(Equal(builders.AccessCheckInitContainerName))
		Expect(tpl.Spec.InitContainers[0].Image).To(Equal(testHookImage))
		args := tpl.Spec.Containers[0].Args
		Expect(args[len(args)-2:]).To(Equal([]string{"--exec-path", builders.AccessCheckMountPath + "/" + builders.AccessCheckName}))

		By("leaving the Deployment alone across reconciles of an unchanged environment")
		generation, err := fleetGeneration(ctx, env.Namespace)()
		Expect(err).NotTo(HaveOccurred())
		poke(ctx, key, "1")
		poke(ctx, key, "2")
		Consistently(fleetGeneration(ctx, env.Namespace), 3*time.Second, interval).Should(Equal(generation))
	})

	It("creates the runner ServiceAccount, Role and RoleBinding", func() {
		env := protectedFleet(newNamespace(ctx))
		start(env)
		om := types.NamespacedName{Name: builders.RunnerRBACName(env), Namespace: env.Namespace}
		Expect(k8sClient.Get(ctx, om, &corev1.ServiceAccount{})).To(Succeed())
		role := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, om, role)).To(Succeed())
		Expect(role.Rules[0].ResourceNames).To(Equal([]string{accessListName}))
		binding := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, om, binding)).To(Succeed())
		Expect(binding.Subjects).To(Equal([]rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: om.Name, Namespace: env.Namespace}}))
	})

	It("gives the access-check installer the resources fixed.accessCheckInstaller sets", func() {
		env := protectedFleet(newNamespace(ctx))
		want := corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")},
		}
		env.Spec.Fixed.AccessCheckInstaller = &selfhostedv1alpha1.HookInstallerSpec{Resources: want}
		start(env)

		tpl, err := fleetTemplate(ctx, env.Namespace)()
		Expect(err).NotTo(HaveOccurred())
		Expect(tpl.Spec.InitContainers[0].Name).To(Equal(builders.AccessCheckInitContainerName))
		got := tpl.Spec.InitContainers[0].Resources
		Expect(got.Requests.Cpu().Equal(want.Requests[corev1.ResourceCPU])).To(BeTrue(), "requests: %v", got.Requests)
		Expect(got.Requests.Memory().Equal(want.Requests[corev1.ResourceMemory])).To(BeTrue(), "requests: %v", got.Requests)
		Expect(got.Limits).To(HaveLen(1))
		Expect(got.Limits.Memory().Equal(want.Limits[corev1.ResourceMemory])).To(BeTrue(), "limits: %v", got.Limits)
	})

	It("does not start a protected fleet without a hook image", func() {
		envReconciler.SetHookImage("")
		DeferCleanup(func() { envReconciler.SetHookImage(testHookImage) })
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := protectedFleet(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)

		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionFleetAvailable), timeout, interval).Should(
			haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonHookImageUnset))
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(
			haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonHookImageUnset))
		Consistently(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: runnerName, Namespace: ns}, &appsv1.Deployment{}))
		}, 2*time.Second, interval).Should(BeTrue())
	})

	It("keeps the runner RBAC and the AccessRestricted text right without a hook image", func() {
		env := protectedFleet(newNamespace(ctx))
		key := start(env)
		rbacKey := types.NamespacedName{Name: builders.RunnerRBACName(env), Namespace: env.Namespace}
		Expect(k8sClient.Get(ctx, rbacKey, &corev1.ServiceAccount{})).To(Succeed())

		envReconciler.SetHookImage("")
		DeferCleanup(func() { envReconciler.SetHookImage(testHookImage) })
		poke(ctx, key, "unset")
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionFleetAvailable), timeout, interval).Should(
			haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonHookImageUnset))
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(And(
			haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonAccessListEnforced),
			HaveField("Message", HaveSuffix("; no new pod starts with the check until the operator's hook image is set"))))

		By("removing the operator's ServiceAccount once the pod template names its own")
		const teamSA = "fleet-team-sa"
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.Runner.PodTemplate.ServiceAccountName = teamSA })
		Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, rbacKey, &corev1.ServiceAccount{})) }, timeout, interval).Should(BeTrue())
		Eventually(func() ([]rbacv1.Subject, error) {
			got := &rbacv1.RoleBinding{}
			return got.Subjects, k8sClient.Get(ctx, rbacKey, got)
		}, timeout, interval).Should(ConsistOf(rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: teamSA, Namespace: env.Namespace}))
	})

	It("removes a running fleet when a list is added and there is no hook image", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := fixedEnv(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		Eventually(fleetTemplate(ctx, ns), timeout, interval).Should(HaveField("Labels", Not(HaveKey(selfhostedv1alpha1.LabelAccessCheck))))

		envReconciler.SetHookImage("")
		DeferCleanup(func() { envReconciler.SetHookImage(testHookImage) })
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization = accessListSpec(selfhostedv1alpha1.AuthorizationEnforce)
		})
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: runnerName, Namespace: ns}, &appsv1.Deployment{}))
		}, timeout, interval).Should(BeTrue())
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionFleetAvailable), timeout, interval).Should(
			haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonHookImageUnset))
	})

	It("rolls the fleet when the mode changes", func() {
		env := protectedFleet(newNamespace(ctx))
		key := start(env)
		before, err := fleetTemplate(ctx, env.Namespace)()
		Expect(err).NotTo(HaveOccurred())
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization.Mode = selfhostedv1alpha1.AuthorizationAudit
		})
		Eventually(fleetTemplate(ctx, env.Namespace), timeout, interval).ShouldNot(Equal(before))
		after, err := fleetTemplate(ctx, env.Namespace)()
		Expect(err).NotTo(HaveOccurred())
		Expect(after.Spec.InitContainers[0].Args).NotTo(Equal(before.Spec.InitContainers[0].Args))
	})

	It("rolls the fleet when the list's ConfigMap name or key changes", func() {
		env := protectedFleet(newNamespace(ctx))
		key := start(env)
		before, err := fleetTemplate(ctx, env.Namespace)()
		Expect(err).NotTo(HaveOccurred())
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization.AllowedAccountsFrom.ConfigMapKeyRef.Key = "other-accounts"
		})
		Eventually(fleetTemplate(ctx, env.Namespace), timeout, interval).ShouldNot(Equal(before))

		byKey, err := fleetTemplate(ctx, env.Namespace)()
		Expect(err).NotTo(HaveOccurred())
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization.AllowedAccountsFrom.ConfigMapKeyRef.Name = "other-access"
		})
		Eventually(fleetTemplate(ctx, env.Namespace), timeout, interval).ShouldNot(Equal(byKey))
	})

	It("does not roll the fleet when the list's content changes", func() {
		env := protectedFleet(newNamespace(ctx))
		key := start(env)
		before, err := fleetTemplate(ctx, env.Namespace)()
		Expect(err).NotTo(HaveOccurred())
		generation, err := fleetGeneration(ctx, env.Namespace)()
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Update(ctx, accessList(env.Namespace, alice, bob))).To(Succeed())
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(
			HaveField("Message", ContainSubstring("2 accounts allowed")))
		Consistently(fleetTemplate(ctx, env.Namespace), 2*time.Second, interval).Should(Equal(before))
		Expect(fleetGeneration(ctx, env.Namespace)()).To(Equal(generation))
	})

	It("returns to pods without the check when the access list is removed", func() {
		env := protectedFleet(newNamespace(ctx))
		env.Spec.Runner.NetworkPolicy = &selfhostedv1alpha1.NetworkPolicySpec{Enabled: true, EgressCIDRs: []string{testEgressCIDR}}
		key := start(env)
		rbacKey := types.NamespacedName{Name: builders.RunnerRBACName(env), Namespace: env.Namespace}
		checkKey := types.NamespacedName{Name: builders.AccessCheckNetworkPolicyName(env), Namespace: env.Namespace}
		Eventually(func() error { return k8sClient.Get(ctx, checkKey, &networkingv1.NetworkPolicy{}) }, timeout, interval).Should(Succeed())

		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.Authorization = nil })
		Eventually(fleetTemplate(ctx, env.Namespace), timeout, interval).Should(And(
			HaveField("Labels", Not(HaveKey(selfhostedv1alpha1.LabelAccessCheck))),
			Not(hasInitContainer(builders.AccessCheckInitContainerName)),
			HaveField("Spec.ServiceAccountName", BeEmpty()),
			HaveField("Spec.DeprecatedServiceAccount", BeEmpty()),
		))
		tpl, err := fleetTemplate(ctx, env.Namespace)()
		Expect(err).NotTo(HaveOccurred())
		Expect(tpl.Spec.Containers[0].Args).NotTo(ContainElement("--exec-path"))
		for _, obj := range []client.Object{&rbacv1.RoleBinding{}, &rbacv1.Role{}, &corev1.ServiceAccount{}, &networkingv1.NetworkPolicy{}} {
			k := rbacKey
			if _, ok := obj.(*networkingv1.NetworkPolicy); ok {
				k = checkKey
			}
			Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, k, obj)) }, timeout, interval).Should(BeTrue(), fmt.Sprintf("%T", obj))
		}
	})

	It("reports AccessRestricted False/AccessCheckPending while a pod does not run the check", func() {
		env := protectedFleet(newNamespace(ctx))
		key := start(env)
		fleetPod(ctx, env, "platform-runner-checked", true)
		fleetPod(ctx, env, "platform-runner-old", false)
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(And(
			haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonAccessCheckPending),
			HaveField("Message", Equal("1 of 2 runner pods do not run the access check yet"))))
	})

	It("reports AccessRestricted True once all pods run it", func() {
		env := protectedFleet(newNamespace(ctx))
		key := start(env)
		fleetPod(ctx, env, "platform-runner-checked", true)
		old := fleetPod(ctx, env, "platform-runner-old", false)
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(
			haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonAccessCheckPending))

		Expect(k8sClient.Delete(ctx, old)).To(Succeed())
		fleetPod(ctx, env, "platform-runner-new", true)
		poke(ctx, key, "1")
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(And(
			haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonAccessListEnforced),
			HaveField("Message", HaveSuffix("; the check runs in the runner pods"))))
	})

	It("does not count a ClaudeRunner's pod left from a warm pool as a pod without the check", func() {
		env := protectedFleet(newNamespace(ctx))
		key := start(env)
		fleetPod(ctx, env, "platform-runner-checked", true)
		leftoverStandbyPod(ctx, env, "platform-standby-a", false)
		poke(ctx, key, "1")
		enforced := And(haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonAccessListEnforced),
			HaveField("Message", HaveSuffix("; the check runs in the runner pods")))
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(enforced)
		Consistently(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), 2*time.Second, interval).Should(enforced)
	})

	It("does not say refusals are shown in the session on a fixed fleet", func() {
		env := protectedFleet(newNamespace(ctx))
		env.Spec.Authorization.Refusal = selfhostedv1alpha1.RefusalInSession
		key := start(env)
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(
			HaveField("Message", ContainSubstring("the check runs in the runner pods")))
		c, err := condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted)()
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Message).NotTo(ContainSubstring("refusals are shown in the session"))
	})

	It("reports AccessCheckPending while pods still run the check with the previous mode", func() {
		env := protectedFleet(newNamespace(ctx))
		env.Spec.Authorization.Mode = selfhostedv1alpha1.AuthorizationAudit
		key := start(env)
		fleetPod(ctx, env, "platform-runner-audit", true)
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization.Mode = selfhostedv1alpha1.AuthorizationEnforce
		})
		pending := And(haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonAccessCheckPending),
			HaveField("Message", Equal("1 of 1 runner pods do not run the access check yet")))
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(pending)
		Consistently(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), 2*time.Second, interval).Should(pending)

		By("reporting True once the pods run the check with the current mode")
		Eventually(fleetTemplate(ctx, env.Namespace), timeout, interval).Should(
			HaveField("Spec.InitContainers", ContainElement(And(
				HaveField("Name", builders.AccessCheckInitContainerName),
				HaveField("Args", Not(ContainElement(ContainSubstring(`"audit":true`))))))))
		Expect(k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "platform-runner-audit", Namespace: env.Namespace}})).To(Succeed())
		fleetPod(ctx, env, "platform-runner-enforce", true)
		poke(ctx, key, "1")
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(
			haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonAccessListEnforced))
	})

	It("reports AccessCheckPending while pods still run the check with the previous list ConfigMap", func() {
		env := protectedFleet(newNamespace(ctx))
		key := start(env)
		fleetPod(ctx, env, "platform-runner-old-list", true)
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(
			haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonAccessListEnforced))

		const renamed = "renamed-access"
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: renamed, Namespace: env.Namespace},
			Data: map[string]string{accessListKey: alice + "\n"}})).To(Succeed())
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization.AllowedAccountsFrom.ConfigMapKeyRef.Name = renamed
		})
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(And(
			haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonAccessCheckPending),
			HaveField("Message", Equal("1 of 1 runner pods do not run the access check yet"))))
	})

	It("does not report AccessRestricted True for a list added to a running fleet while the Secret is missing", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := fixedEnv(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		Eventually(fleetTemplate(ctx, ns), timeout, interval).Should(HaveField("Labels", Not(HaveKey(selfhostedv1alpha1.LabelAccessCheck))))
		fleetPod(ctx, env, "platform-runner-old", false)

		Expect(k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: envSecretName, Namespace: ns}})).To(Succeed())
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionSecretFound), timeout, interval).Should(
			haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonSecretMissing))
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization = accessListSpec(selfhostedv1alpha1.AuthorizationEnforce)
		})
		pending := And(haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonAccessCheckPending),
			HaveField("Message", Equal("1 of 1 runner pods do not run the access check yet")))
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(pending)
		Consistently(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), 2*time.Second, interval).Should(pending)
	})

	It("degrades with AccessCheckBypassed for a command lifecycle hook", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: hooksName, Namespace: ns},
			Data: map[string]string{"command": "#!/bin/sh\nexec claude \"$@\"\n"}})).To(Succeed())
		env := protectedFleet(ns)
		env.Spec.Runner.LifecycleHooks = &selfhostedv1alpha1.ConfigMapRef{Name: hooksName}
		key := start(env)
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(And(
			haveReason(metav1.ConditionTrue, bypassed),
			HaveField("Message", And(ContainSubstring("ignored"), ContainSubstring("runner.wrapperScript")))))
		Expect(fleetTemplate(ctx, ns)()).To(hasInitContainer(builders.AccessCheckInitContainerName))
	})

	It("degrades with AccessCheckBypassed for SELF_HOSTED_RUNNER_EXEC_PATH in runner.env", func() {
		env := protectedFleet(newNamespace(ctx))
		env.Spec.Runner.Env = []corev1.EnvVar{{Name: "SELF_HOSTED_RUNNER_EXEC_PATH", Value: "/usr/local/bin/claude"}}
		key := start(env)
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(And(
			haveReason(metav1.ConditionTrue, bypassed),
			HaveField("Message", And(ContainSubstring("SELF_HOSTED_RUNNER_EXEC_PATH"), ContainSubstring("ignored"),
				ContainSubstring("runner.wrapperScript")))))
	})

	It("degrades with AccessCheckBypassed for a command lifecycle hook on a warm pool", func() {
		// The lifecycle-hooks key the runner ignores once --exec-path is set.
		const commandHook = "command"
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: hooksName, Namespace: ns},
			Data: map[string]string{commandHook: "#!/bin/sh\nexec \"$@\"\n"}})).To(Succeed())
		env := protectedPool(ns)
		env.Spec.Runner.LifecycleHooks = &selfhostedv1alpha1.ConfigMapRef{Name: hooksName}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Eventually(condition(ctx, client.ObjectKeyFromObject(env), selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(And(
			haveReason(metav1.ConditionTrue, bypassed),
			HaveField("Message", And(ContainSubstring("ignored"), ContainSubstring("runner.wrapperScript")))))
	})

	It("reports neither on an on-demand environment without a pool", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: hooksName, Namespace: ns},
			Data: map[string]string{"command": "#!/bin/sh\nexec claude \"$@\"\n"}})).To(Succeed())
		env := restrictedEnv(ns, selfhostedv1alpha1.AuthorizationEnforce)
		env.Spec.Runner.LifecycleHooks = &selfhostedv1alpha1.ConfigMapRef{Name: hooksName}
		env.Spec.Runner.Env = []corev1.EnvVar{{Name: "SELF_HOSTED_RUNNER_EXEC_PATH", Value: "/usr/local/bin/claude"}}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		fleetPod(ctx, env, "platform-unchecked", false)

		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(
			haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonAccessListEnforced))
		Consistently(func(g Gomega) {
			restricted, err := condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted)()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(restricted.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(restricted.Message).NotTo(ContainSubstring("the check runs"))
			degraded, err := condition(ctx, key, selfhostedv1alpha1.ConditionDegraded)()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(degraded.Message).NotTo(ContainSubstring(bypassed))
		}, 2*time.Second, interval).Should(Succeed())
	})

	It("creates the check's NetworkPolicy for a protected fleet with runner.networkPolicy.enabled", func() {
		env := protectedFleet(newNamespace(ctx))
		env.Spec.Runner.NetworkPolicy = &selfhostedv1alpha1.NetworkPolicySpec{Enabled: true, EgressCIDRs: []string{testEgressCIDR}}
		start(env)
		np := &networkingv1.NetworkPolicy{}
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: builders.AccessCheckNetworkPolicyName(env), Namespace: env.Namespace}, np)
		}, timeout, interval).Should(Succeed())
		Expect(np.Name).To(Equal(envName + "-egress-apiserver-check"))
		Expect(np.Spec.PodSelector.MatchLabels).To(HaveKeyWithValue(selfhostedv1alpha1.LabelAccessCheck, "true"))
		Expect(np.Spec.Egress).To(HaveLen(1))
		Expect(np.Spec.Egress[0].To).NotTo(BeEmpty())
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: builders.NetworkPolicyName(env), Namespace: env.Namespace}, &networkingv1.NetworkPolicy{})
		}, timeout, interval).Should(Succeed())
		By("creating no API server policy of its own: a fleet has no orchestrator")
		Consistently(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: builders.APIServerNetworkPolicyName(env), Namespace: env.Namespace}, &networkingv1.NetworkPolicy{}))
		}, time.Second, interval).Should(BeTrue())
	})

	It("applies default-deny egress to a protected fleet even when the API server addresses cannot be read", func() {
		envReader.fail.Store(true)
		DeferCleanup(func() { envReader.fail.Store(false) })
		env := protectedFleet(newNamespace(ctx))
		env.Spec.Runner.NetworkPolicy = &selfhostedv1alpha1.NetworkPolicySpec{Enabled: true, EgressCIDRs: []string{testEgressCIDR}}
		key := start(env)

		Eventually(func(g Gomega) {
			c, err := condition(ctx, key, selfhostedv1alpha1.ConditionFleetAvailable)()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(c.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(c.Reason).To(Equal(selfhostedv1alpha1.ReasonWorkloadApplyFailed))
			g.Expect(c.Message).To(ContainSubstring("injected endpoints failure"))
		}, timeout, interval).Should(Succeed())
		Eventually(func() error {
			return k8sClient.Get(ctx, types.NamespacedName{Name: builders.NetworkPolicyName(env), Namespace: env.Namespace}, &networkingv1.NetworkPolicy{})
		}, timeout, interval).Should(Succeed())
		Consistently(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: builders.AccessCheckNetworkPolicyName(env), Namespace: env.Namespace}, &networkingv1.NetworkPolicy{}))
		}, 2*time.Second, interval).Should(BeTrue())
	})
})
