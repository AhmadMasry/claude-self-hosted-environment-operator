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
	"maps"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	gomegatypes "github.com/onsi/gomega/types"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
)

const (
	// maxEnvName is the longest environment name on a Deployment fleet and on demand.
	maxEnvName = 63
	// maxStatefulEnvName is the longest environment name with fixed.persistentWorkspace.
	maxStatefulEnvName = 45
	// longestHash stands in for the hash a ReplicaSet or ControllerRevision
	// name ends with: an FNV-32 sum in decimal, at most 10 characters.
	longestHash = "5d8c7b9f4b"
)

// tooLongLabel matches Kubernetes' refusal of label value v as too long.
// Kubernetes 1.30 says "63 characters" where later versions say "63 bytes".
func tooLongLabel(v string) gomegatypes.GomegaMatcher {
	return MatchRegexp(regexp.QuoteMeta(`"`+v+`": must be no more than 63 `) + `(bytes|characters)`)
}

// nameOfLength is a valid environment name of n characters.
func nameOfLength(n int) string {
	return "env-" + strings.Repeat("a", n-4)
}

// createAll creates objs and expects each to be accepted.
func createAll(ctx context.Context, objs ...client.Object) {
	for _, o := range objs {
		ExpectWithOffset(1, k8sClient.Create(ctx, o)).To(Succeed(), "%T %s", o, o.GetName())
	}
}

// expectObjects waits for each of objs, which carry only a name, in ns, and
// reads it into the object.
func expectObjects(ctx context.Context, ns string, objs ...client.Object) {
	for _, o := range objs {
		key := types.NamespacedName{Name: o.GetName(), Namespace: ns}
		EventuallyWithOffset(1, func() error { return k8sClient.Get(ctx, key, o) }, timeout, interval).Should(Succeed(), "%T %s", o, key.Name)
	}
}

// named is an empty object of type T named name.
func named[T any, P interface {
	*T
	client.Object
}](name string) P {
	o := P(new(T))
	o.SetName(name)
	return o
}

// replicaSetPod is the pod a ReplicaSet of dep would create: named after the
// ReplicaSet <deployment>-<hash>, with the pod-template-hash label.
func replicaSetPod(dep *appsv1.Deployment) *corev1.Pod {
	labels := maps.Clone(dep.Spec.Template.Labels)
	labels[appsv1.DefaultDeploymentUniqueLabelKey] = longestHash
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: dep.Name + "-" + longestHash + "-", Namespace: dep.Namespace, Labels: labels},
		Spec:       *dep.Spec.Template.Spec.DeepCopy(),
	}
}

// statefulSetPod is the first pod the StatefulSet controller would create for
// sts, with the identity and labels it sets and the longest revision name.
func statefulSetPod(sts *appsv1.StatefulSet) *corev1.Pod {
	name := sts.Name + "-0"
	labels := maps.Clone(sts.Spec.Template.Labels)
	labels[appsv1.StatefulSetRevisionLabel] = sts.Name + "-" + longestHash
	labels[appsv1.StatefulSetPodNameLabel] = name
	spec := sts.Spec.Template.Spec.DeepCopy()
	spec.Hostname, spec.Subdomain = name, sts.Spec.ServiceName
	spec.Volumes = append(spec.Volumes, corev1.Volume{Name: builders.WorkspaceVolume, VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: builders.WorkspaceVolume + "-" + name}}})
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: sts.Namespace, Labels: labels}, Spec: *spec}
}

func withStatefulWorkspace(env *selfhostedv1alpha1.ClaudeEnvironment) *selfhostedv1alpha1.ClaudeEnvironment {
	env.Spec.Runner.Settings.LockToAccount = exampleLockAccount
	env.Spec.Fixed.PersistentWorkspace = &selfhostedv1alpha1.PersistentWorkspaceSpec{
		VolumeClaimTemplate: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceStorage: mustQuantity("10Gi")}}}}
	return env
}

var _ = Describe("ClaudeEnvironment name", func() {
	ctx := context.Background()

	// renamed returns env renamed to a name of n characters.
	renamed := func(env *selfhostedv1alpha1.ClaudeEnvironment, n int) *selfhostedv1alpha1.ClaudeEnvironment {
		env.Name = nameOfLength(n)
		return env
	}
	withPolicy := func(env *selfhostedv1alpha1.ClaudeEnvironment) *selfhostedv1alpha1.ClaudeEnvironment {
		env.Spec.Runner.NetworkPolicy = &selfhostedv1alpha1.NetworkPolicySpec{Enabled: true, EgressCIDRs: []string{testEgressCIDR}}
		return env
	}
	// noApplyFailure expects the environment's objects to have been applied without error.
	noApplyFailure := func(ns string) {
		n, err := eventCount(ctx, ns, selfhostedv1alpha1.ReasonWorkloadApplyFailed)()
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		ExpectWithOffset(1, n).To(BeZero())
	}

	It("builds a protected Deployment fleet whose name has 63 characters, and rejects 64", func() {
		ns := newNamespace(ctx)
		env := withPolicy(renamed(protectedFleet(ns), maxEnvName))
		createAll(ctx, envSecret(ns, "environment-secret"), accessList(ns, alice), env)

		n := env.Name
		dep := named[appsv1.Deployment](n + "-runner")
		expectObjects(ctx, ns, dep,
			named[corev1.ServiceAccount](n+"-runner"), named[rbacv1.Role](n+"-runner"), named[rbacv1.RoleBinding](n+"-runner"),
			named[networkingv1.NetworkPolicy](n+"-egress"), named[networkingv1.NetworkPolicy](n+"-egress-apiserver-check"))
		Eventually(condition(ctx, client.ObjectKeyFromObject(env), selfhostedv1alpha1.ConditionFleetAvailable), timeout, interval).
			Should(haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonWorkloadUnavailable))
		noApplyFailure(ns)

		By("accepting the pod its ReplicaSet would create")
		Expect(k8sClient.Create(ctx, replicaSetPod(dep))).To(Succeed())

		By("rejecting a name one character longer")
		err := k8sClient.Create(ctx, withPolicy(renamed(protectedFleet(ns), maxEnvName+1)))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("metadata.name must be at most 63 characters"))
		pod := replicaSetPod(dep)
		pod.Labels[selfhostedv1alpha1.LabelEnvironment] = nameOfLength(maxEnvName + 1)
		err = k8sClient.Create(ctx, pod)
		Expect(err).To(HaveOccurred(), "Kubernetes rejects the environment label with a longer name")
		Expect(err.Error()).To(tooLongLabel(nameOfLength(maxEnvName + 1)))
	})

	It("builds a fleet with a persistent workspace whose name has 45 characters, and rejects 46", func() {
		ns := newNamespace(ctx)
		env := withStatefulWorkspace(renamed(fixedEnv(ns), maxStatefulEnvName))
		createAll(ctx, envSecret(ns, "environment-secret"), env)

		sts := named[appsv1.StatefulSet](env.Name + "-runner")
		expectObjects(ctx, ns, sts)
		Eventually(condition(ctx, client.ObjectKeyFromObject(env), selfhostedv1alpha1.ConditionFleetAvailable), timeout, interval).
			Should(haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonWorkloadUnavailable))
		noApplyFailure(ns)

		By("accepting the pod and claim its StatefulSet would create, with the longest revision label")
		pod := statefulSetPod(sts)
		claim := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: pod.Spec.Volumes[len(pod.Spec.Volumes)-1].PersistentVolumeClaim.ClaimName, Namespace: ns,
				Labels: maps.Clone(sts.Spec.Selector.MatchLabels)},
			Spec: env.Spec.Fixed.PersistentWorkspace.VolumeClaimTemplate,
		}
		createAll(ctx, claim, pod)

		By("rejecting a name one character longer, whose pods Kubernetes could not label")
		longer := withStatefulWorkspace(renamed(fixedEnv(ns), maxStatefulEnvName+1))
		err := k8sClient.Create(ctx, longer)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("metadata.name must be at most 45 characters"))
		tooLong := sts.DeepCopy()
		tooLong.Name = longer.Name + "-runner"
		err = k8sClient.Create(ctx, statefulSetPod(tooLong))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(tooLongLabel(tooLong.Name + "-" + longestHash))

		By("still accepting a 63-character name without the persistent workspace")
		Expect(k8sClient.Create(ctx, renamed(fixedEnv(ns), maxEnvName))).To(Succeed())
	})

	It("builds a protected warm pool whose name has 63 characters, and rejects 64", func() {
		ns := newNamespace(ctx)
		env := withPolicy(renamed(restrictedEnv(ns, selfhostedv1alpha1.AuthorizationEnforce), maxEnvName))
		env.Spec.OnDemand.Orchestrator.Replicas = ptr.To[int32](2)
		env.Spec.OnDemand.Orchestrator.MinIdle = 1
		createAll(ctx, envSecret(ns, "environment-secret"), accessList(ns, alice), env)

		n := env.Name
		orch := named[appsv1.Deployment](n + "-orchestrator")
		expectObjects(ctx, ns, orch,
			named[corev1.ServiceAccount](n+"-orchestrator"), named[rbacv1.Role](n+"-orchestrator"), named[rbacv1.RoleBinding](n+"-orchestrator"),
			named[policyv1.PodDisruptionBudget](n+"-orchestrator"),
			named[corev1.ServiceAccount](n+"-runner"), named[rbacv1.Role](n+"-runner"), named[rbacv1.RoleBinding](n+"-runner"),
			named[networkingv1.NetworkPolicy](n+"-egress"), named[networkingv1.NetworkPolicy](n+"-egress-apiserver"),
			named[networkingv1.NetworkPolicy](n+"-egress-apiserver-check"))
		noApplyFailure(ns)

		By("accepting the pod the orchestrator's ReplicaSet would create")
		Expect(k8sClient.Create(ctx, replicaSetPod(orch))).To(Succeed())

		By("creating the pod of a standby runner, named and labelled after the environment")
		const order = "order-1"
		createAll(ctx, hookWorkOrder(env, order))
		runner := ownedBy(runnerObj(ns, order), env)
		runner.Name = builders.RunnerName(env, order)
		runner.Labels[selfhostedv1alpha1.LabelEnvironment] = n
		runner.Spec.EnvironmentRef.Name = n
		runner.Spec.Standby, runner.Spec.SessionID = true, ""
		createAll(ctx, runner)
		pod := named[corev1.Pod](runner.Name)
		expectObjects(ctx, ns, pod)
		Expect(pod.Labels).To(HaveKeyWithValue(selfhostedv1alpha1.LabelEnvironment, n))

		By("rejecting a name one character longer")
		err := k8sClient.Create(ctx, renamed(onDemandEnvObj(ns), maxEnvName+1))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("metadata.name must be at most 63 characters"))
	})

	It("refuses a dotted name with a persistent workspace, and builds a Deployment fleet and an on-demand environment under one", func() {
		const dotted = "team.dev"
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())

		By("refusing it with a persistent workspace")
		stateful := withStatefulWorkspace(fixedEnv(ns))
		stateful.Name = dotted
		err := k8sClient.Create(ctx, stateful)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("metadata.name must not contain a dot with fixed.persistentWorkspace"))
		sts := builders.FixedStatefulSet(stateful, "hash", nil)
		sts.Namespace = ns
		err = k8sClient.Create(ctx, sts, client.DryRunAll)
		Expect(err).To(HaveOccurred(), "Kubernetes refuses the StatefulSet the operator would build")
		Expect(err.Error()).To(ContainSubstring(`"` + dotted + `-runner": must not contain dots`))

		By("building a protected Deployment fleet")
		fleet := protectedFleet(ns)
		fleet.Name = dotted
		createAll(ctx, accessList(ns, alice), fleet)
		dep := named[appsv1.Deployment](dotted + "-runner")
		expectObjects(ctx, ns, dep,
			named[corev1.ServiceAccount](dotted+"-runner"), named[rbacv1.Role](dotted+"-runner"), named[rbacv1.RoleBinding](dotted+"-runner"))
		Eventually(condition(ctx, client.ObjectKeyFromObject(fleet), selfhostedv1alpha1.ConditionFleetAvailable), timeout, interval).
			Should(haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonWorkloadUnavailable))
		noApplyFailure(ns)
		Expect(k8sClient.Create(ctx, replicaSetPod(dep))).To(Succeed())

		By("building an on-demand environment and a runner pod")
		ns = newNamespace(ctx)
		env := onDemandEnvObj(ns)
		env.Name = dotted
		createAll(ctx, envSecret(ns, "environment-secret"), env)
		orch := named[appsv1.Deployment](dotted + "-orchestrator")
		expectObjects(ctx, ns, orch,
			named[corev1.ServiceAccount](dotted+"-orchestrator"), named[rbacv1.Role](dotted+"-orchestrator"), named[rbacv1.RoleBinding](dotted+"-orchestrator"))
		Expect(k8sClient.Create(ctx, replicaSetPod(orch))).To(Succeed())
		const order = "order-1"
		createAll(ctx, hookWorkOrder(env, order))
		runner := ownedBy(runnerObj(ns, order), env)
		runner.Name = builders.RunnerName(env, order)
		runner.Labels[selfhostedv1alpha1.LabelEnvironment] = dotted
		runner.Spec.EnvironmentRef.Name = dotted
		createAll(ctx, runner)
		expectObjects(ctx, ns, named[corev1.Pod](dotted+"-"+order))
		noApplyFailure(ns)
	})

	It("refuses every write to an environment stored before the rule with a longer name, and lets it be deleted", func() {
		// Store the environment as an earlier CRD would have: without the name rules.
		crdKey := types.NamespacedName{Name: "claudeenvironments." + selfhostedv1alpha1.GroupVersion.Group}
		crdKind := schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}
		rootRules := func(crd *unstructured.Unstructured) map[string]any {
			versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
			return versions[0].(map[string]any)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
		}
		setRules := func(rules any) {
			GinkgoHelper()
			Eventually(func() error {
				crd := &unstructured.Unstructured{}
				crd.SetGroupVersionKind(crdKind)
				if err := k8sClient.Get(ctx, crdKey, crd); err != nil {
					return err
				}
				versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
				root := versions[0].(map[string]any)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
				if rules == nil {
					delete(root, "x-kubernetes-validations")
				} else {
					root["x-kubernetes-validations"] = rules
				}
				if err := unstructured.SetNestedSlice(crd.Object, versions, "spec", "versions"); err != nil {
					return err
				}
				return k8sClient.Update(ctx, crd)
			}, timeout, interval).Should(Succeed())
		}
		crd := &unstructured.Unstructured{}
		crd.SetGroupVersionKind(crdKind)
		Expect(k8sClient.Get(ctx, crdKey, crd)).To(Succeed())
		saved := rootRules(crd)["x-kubernetes-validations"]
		Expect(saved).NotTo(BeNil())
		ns := newNamespace(ctx)
		const message = "metadata.name must be at most 45 characters with fixed.persistentWorkspace"
		// restoreRules puts the rules back and waits until the API server enforces
		// them; once that has succeeded, the cleanup does nothing.
		restored := false
		restoreRules := func() {
			GinkgoHelper()
			if restored {
				return
			}
			setRules(saved)
			Eventually(func() error {
				// A dry run: the probe is never stored, whether or not the rules are in force yet.
				probe := withStatefulWorkspace(renamed(fixedEnv(ns), maxStatefulEnvName+2))
				return k8sClient.Create(ctx, probe, client.DryRunAll)
			}, timeout, interval).Should(MatchError(ContainSubstring(message)))
			restored = true
		}
		setRules(nil)
		DeferCleanup(func() { restoreRules() })

		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := withStatefulWorkspace(renamed(fixedEnv(ns), maxStatefulEnvName+1))
		Eventually(func() error { return k8sClient.Create(ctx, env.DeepCopy()) }, timeout, interval).Should(Succeed())
		key := client.ObjectKeyFromObject(env)

		By("upgrading the CRD to one with the rules")
		restoreRules()

		By("refusing a status update, as the operator makes on every pass")
		got := &selfhostedv1alpha1.ClaudeEnvironment{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		apimeta.SetStatusCondition(&got.Status.Conditions, metav1.Condition{Type: "Probe", Status: metav1.ConditionTrue, Reason: "Probe"})
		err := k8sClient.Status().Update(ctx, got)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(message))

		By("refusing an edit")
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		got.Spec.Runner.Image = "registry.local/runner:2.1.281"
		err = k8sClient.Update(ctx, got)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(message))

		By("deleting it")
		Expect(k8sClient.Delete(ctx, got)).To(Succeed())
		Eventually(func() error { return k8sClient.Get(ctx, key, &selfhostedv1alpha1.ClaudeEnvironment{}) }, timeout, interval).ShouldNot(Succeed())
	})
})
