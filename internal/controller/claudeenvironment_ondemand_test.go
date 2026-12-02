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
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
)

const (
	orchestratorObjName = "platform-orchestrator"
	sharedConfigMap     = "shared"
	hostConfigName      = "host-cfg"
	hostConfigVolume    = "host-config"
	settingsKey         = "settings.json"
)

func markDeploymentAvailable(ctx context.Context, key types.NamespacedName) {
	dep := &appsv1.Deployment{}
	EventuallyWithOffset(1, func() error { return k8sClient.Get(ctx, key, dep) }, timeout, interval).Should(Succeed())
	replicas := int32(1)
	if dep.Spec.Replicas != nil {
		replicas = *dep.Spec.Replicas
	}
	dep.Status.Replicas, dep.Status.ReadyReplicas, dep.Status.AvailableReplicas, dep.Status.UpdatedReplicas = replicas, replicas, replicas, replicas
	dep.Status.ObservedGeneration = dep.Generation
	dep.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "MinimumReplicasAvailable"}}
	ExpectWithOffset(1, k8sClient.Status().Update(ctx, dep)).To(Succeed())
}

var _ = Describe("ClaudeEnvironment on-demand mode", func() {
	ctx := context.Background()

	It("creates the orchestrator with its RBAC and reports Ready once available", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := onDemandEnvObj(ns)
		env.Spec.OnDemand.Orchestrator.Replicas = ptr.To[int32](2)
		env.Spec.OnDemand.MaxConcurrentRunners = 3
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		orch := types.NamespacedName{Name: orchestratorObjName, Namespace: ns}

		dep := &appsv1.Deployment{}
		Eventually(func() error { return k8sClient.Get(ctx, orch, dep) }, timeout, interval).Should(Succeed())
		Expect(*dep.Spec.Replicas).To(Equal(int32(2)))
		Expect(dep.Spec.Template.Spec.InitContainers[0].Image).To(Equal("example.com/claude-selfhosted-operator:test"))
		Expect(dep.Spec.Template.Spec.Containers[0].Args[:2]).To(Equal([]string{"self-hosted-runner", "orchestrator"}))
		Expect(dep.Spec.Template.Spec.ServiceAccountName).To(Equal(orchestratorObjName))
		Expect(dep.OwnerReferences[0].Name).To(Equal("platform"))
		Expect(k8sClient.Get(ctx, orch, &corev1.ServiceAccount{})).To(Succeed())
		role := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, orch, role)).To(Succeed())
		Expect(role.Rules[1].Verbs).To(ContainElement("list"))
		Expect(k8sClient.Get(ctx, orch, &rbacv1.RoleBinding{})).To(Succeed())
		Expect(dep.Spec.Strategy.RollingUpdate.MaxUnavailable.IntValue()).To(Equal(0))
		Expect(dep.Spec.Strategy.RollingUpdate.MaxSurge.IntValue()).To(Equal(1))
		pdb := &policyv1.PodDisruptionBudget{}
		Eventually(func() error { return k8sClient.Get(ctx, orch, pdb) }, timeout, interval).Should(Succeed())
		Expect(pdb.Spec.MinAvailable.IntValue()).To(Equal(1))
		Expect(pdb.Spec.Selector.MatchLabels).To(Equal(dep.Spec.Selector.MatchLabels))
		Expect(pdb.OwnerReferences[0].Name).To(Equal("platform"))

		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionSecretOnRunners), timeout, interval).Should(haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonOnDemandSecretOnOrchestrator))
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionFleetAvailable), timeout, interval).Should(HaveField("Status", metav1.ConditionFalse))

		markDeploymentAvailable(ctx, orch)
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionReady), timeout, interval).Should(HaveField("Status", metav1.ConditionTrue))
		got := &selfhostedv1alpha1.ClaudeEnvironment{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Mode).To(Equal("onDemand"))
		Expect(got.Status.OnDemand.OrchestratorReadyReplicas).To(Equal(int32(2)))

		By("dropping the budget once a single replica could not satisfy it")
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		got.Spec.OnDemand.Orchestrator.Replicas = ptr.To[int32](1)
		Expect(k8sClient.Update(ctx, got)).To(Succeed())
		Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, orch, &policyv1.PodDisruptionBudget{})) }, timeout, interval).Should(BeTrue())
	})

	It("announces FleetAvailable once when the status update that records it conflicts", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := onDemandEnvObj(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionFleetAvailable), timeout, interval).Should(HaveField("Status", metav1.ConditionFalse))

		// The first status update that records FleetAvailable=True loses to a
		// concurrent write of the environment, a genuine conflict.
		var raced atomic.Bool
		envClient.onStatusUpdate(func(obj client.Object) {
			got, ok := obj.(*selfhostedv1alpha1.ClaudeEnvironment)
			if !ok || got.Namespace != ns || raced.Load() ||
				!meta.IsStatusConditionTrue(got.Status.Conditions, selfhostedv1alpha1.ConditionFleetAvailable) {
				return
			}
			raced.Store(true)
			_ = retry.RetryOnConflict(retry.DefaultRetry, func() error {
				cur := &selfhostedv1alpha1.ClaudeEnvironment{}
				if err := k8sClient.Get(ctx, key, cur); err != nil {
					return err
				}
				cur.Annotations = map[string]string{"test/race": "1"}
				return k8sClient.Update(ctx, cur)
			})
		})
		markDeploymentAvailable(ctx, types.NamespacedName{Name: orchestratorObjName, Namespace: ns})

		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionFleetAvailable), timeout, interval).Should(HaveField("Status", metav1.ConditionTrue))
		Expect(raced.Load()).To(BeTrue(), "the race must have run")
		Eventually(eventCount(ctx, ns, selfhostedv1alpha1.ReasonFleetAvailable), timeout, interval).Should(Equal(int32(1)))
		Consistently(eventCount(ctx, ns, selfhostedv1alpha1.ReasonFleetAvailable), 3*time.Second, interval).Should(Equal(int32(1)))
	})

	It("degrades with HookImageUnset when the operator has no hook image", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		DeferCleanup(func() { envReconciler.SetHookImage(testHookImage) })
		env := onDemandEnvObj(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		got := &selfhostedv1alpha1.ClaudeEnvironment{}
		// Status.OnDemand is populated first, so the nil below is a clearing, not an absence.
		Eventually(func() *selfhostedv1alpha1.OnDemandStatus {
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			return got.Status.OnDemand
		}, timeout, interval).ShouldNot(BeNil())
		envReconciler.SetHookImage("")
		poke(ctx, key, "unset")
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonHookImageUnset))
		Eventually(func() *selfhostedv1alpha1.OnDemandStatus {
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			return got.Status.OnDemand
		}, timeout, interval).Should(BeNil())
	})

	It("warns once per degradation when two hold at the same time", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		envReconciler.SetHookImage("")
		DeferCleanup(func() { envReconciler.SetHookImage(testHookImage) })
		env := onDemandEnvObj(ns)
		env.Spec.Runner.TerminationGracePeriodSeconds = ptr.To[int64](30)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(
			HaveField("Message", And(ContainSubstring("terminationGracePeriodSeconds"), ContainSubstring("hook image"))))

		grace := eventCount(ctx, ns, selfhostedv1alpha1.ReasonGracePeriodTooShort)
		hook := eventCount(ctx, ns, selfhostedv1alpha1.ReasonHookImageUnset)
		Eventually(grace, timeout, interval).Should(Equal(int32(1)))
		Eventually(hook, timeout, interval).Should(Equal(int32(1)))
		poke(ctx, key, "1")
		poke(ctx, key, "2")
		Consistently(func() []int32 { g, _ := grace(); h, _ := hook(); return []int32{g, h} }, 3*time.Second, interval).
			Should(Equal([]int32{1, 1}))

		// Clearing one degradation and bringing it back warns exactly once more.
		envReconciler.SetHookImage(testHookImage)
		poke(ctx, key, "3")
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(
			HaveField("Message", Not(ContainSubstring("hook image"))))
		envReconciler.SetHookImage("")
		poke(ctx, key, "4")
		Eventually(hook, timeout, interval).Should(Equal(int32(2)))
		Consistently(func() []int32 { g, _ := grace(); h, _ := hook(); return []int32{g, h} }, 3*time.Second, interval).
			Should(Equal([]int32{1, 2}))
	})

	It("counts runners by phase", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := onDemandEnvObj(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionFleetAvailable), timeout, interval).ShouldNot(BeNil())
		Expect(k8sClient.Get(ctx, key, env)).To(Succeed())

		// Phases are driven through pod status so the ClaudeRunner controller
		// derives them itself: c1 stays Pending, c2 and c3 run, c4 finishes.
		for _, name := range []string{"c1", "c2", "c3", "c4"} {
			Expect(k8sClient.Create(ctx, hookWorkOrder(env, name))).To(Succeed())
			r := ownedBy(runnerObj(ns, name), env)
			Expect(k8sClient.Create(ctx, r)).To(Succeed())
			Eventually(func() error { return k8sClient.Get(ctx, client.ObjectKeyFromObject(r), &corev1.Pod{}) }, timeout, interval).Should(Succeed())
		}
		setPodPhase(ctx, types.NamespacedName{Name: "c2", Namespace: ns}, corev1.PodRunning, nil)
		setPodPhase(ctx, types.NamespacedName{Name: "c3", Namespace: ns}, corev1.PodRunning, nil)
		setPodPhase(ctx, types.NamespacedName{Name: "c4", Namespace: ns}, corev1.PodSucceeded, &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: metav1.Now()})

		Eventually(func() (int32, error) {
			got := &selfhostedv1alpha1.ClaudeEnvironment{}
			if err := k8sClient.Get(ctx, key, got); err != nil || got.Status.OnDemand == nil {
				return -1, err
			}
			return got.Status.OnDemand.RunningRunners, nil
		}, timeout, interval).Should(Equal(int32(2)))
		got := &selfhostedv1alpha1.ClaudeEnvironment{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.OnDemand.PendingRunners).To(Equal(int32(1)))
	})

	It("deletes orphaned work-order Secrets after the spawn deadline and keeps the rest", func() {
		ns := newNamespace(ctx)
		// The environment key Secret itself carries every mark a work order
		// does, so only the explicit name guard keeps it.
		envKey := envSecret(ns, "environment-secret")
		envKey.Name = "envkey" + selfhostedv1alpha1.WorkOrderSecretSuffix
		envKey.Labels = map[string]string{selfhostedv1alpha1.LabelEnvironment: envName, selfhostedv1alpha1.LabelOrderID: "envkey"}
		Expect(k8sClient.Create(ctx, envKey)).To(Succeed())
		env := onDemandEnvObj(ns)
		env.Spec.EnvironmentSecretRef.Name = envKey.Name
		env.Spec.OnDemand.Orchestrator.ExpectedSpawnSeconds = 30
		env.Spec.OnDemand.Orchestrator.HookTimeoutSeconds = 15
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Eventually(condition(ctx, client.ObjectKeyFromObject(env), selfhostedv1alpha1.ConditionFleetAvailable), timeout, interval).ShouldNot(BeNil())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), env)).To(Succeed())
		envOwned := func(s *corev1.Secret) *corev1.Secret {
			s.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(env, selfhostedv1alpha1.GroupVersion.WithKind("ClaudeEnvironment"))}
			return s
		}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(envKey), envKey)).To(Succeed())
		Expect(k8sClient.Update(ctx, envOwned(envKey))).To(Succeed())
		workOrder := func(order, environment string) *corev1.Secret {
			s := workOrderSecret(ns, order)
			s.Labels = map[string]string{selfhostedv1alpha1.LabelEnvironment: environment, selfhostedv1alpha1.LabelOrderID: order}
			return s
		}

		// The hook creates the Secret owned by the environment, then crashes
		// before creating the ClaudeRunner.
		orphan := envOwned(workOrder("orphan", envName))
		referenced := envOwned(workOrder("kept", envName))
		userSecret := envOwned(workOrderSecret(ns, "user"))
		noOrderLabel := envOwned(workOrderSecret(ns, "noorder"))
		noOrderLabel.Labels = map[string]string{selfhostedv1alpha1.LabelEnvironment: envName}
		noSuffix := envOwned(workOrder("nosuffix", envName))
		noSuffix.Name = "nosuffix"
		notOwned := workOrder("unowned", envName)
		otherEnv := envOwned(workOrder("other", "other-environment"))
		for _, s := range []*corev1.Secret{orphan, referenced, userSecret, noOrderLabel, noSuffix, notOwned, otherEnv} {
			Expect(k8sClient.Create(ctx, s)).To(Succeed())
		}
		Expect(k8sClient.Create(ctx, ownedBy(runnerObj(ns, "kept"), env))).To(Succeed())

		poke(ctx, client.ObjectKeyFromObject(env), "0")
		Consistently(func() error { return k8sClient.Get(ctx, client.ObjectKeyFromObject(orphan), &corev1.Secret{}) }, 3*time.Second, interval).Should(Succeed(), "younger than the deadline must be kept")
		clock.Shift(time.Minute)
		DeferCleanup(func() { clock.Shift(0) })
		poke(ctx, client.ObjectKeyFromObject(env), "1")
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(orphan), &corev1.Secret{}))
		}, timeout, interval).Should(BeTrue())
		for why, s := range map[string]*corev1.Secret{
			"referenced by a ClaudeRunner": referenced, "a user Secret without operator labels": userSecret,
			"missing the order-id label": noOrderLabel, "without the work-order suffix": noSuffix,
			"not controlled by the environment": notOwned, "labelled for another environment": otherEnv,
			"the environment key Secret": envKey,
		} {
			Consistently(func() error { return k8sClient.Get(ctx, client.ObjectKeyFromObject(s), &corev1.Secret{}) }, time.Second, interval).Should(Succeed(), why+" must be kept")
		}
		Eventually(func() bool {
			events := &corev1.EventList{}
			if err := k8sClient.List(ctx, events, client.InNamespace(ns)); err != nil {
				return false
			}
			for _, e := range events.Items {
				if e.Reason == selfhostedv1alpha1.ReasonOrphanedWorkOrderDeleted && e.InvolvedObject.Name == envName {
					return true
				}
			}
			return false
		}, timeout, interval).Should(BeTrue())
	})

	It("keeps a work-order Secret whose ClaudeRunner the cache has not seen yet", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := onDemandEnvObj(ns)
		env.Spec.OnDemand.Orchestrator.ExpectedSpawnSeconds = 30
		env.Spec.OnDemand.Orchestrator.HookTimeoutSeconds = 15
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Eventually(condition(ctx, client.ObjectKeyFromObject(env), selfhostedv1alpha1.ConditionFleetAvailable), timeout, interval).ShouldNot(BeNil())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(env), env)).To(Succeed())
		workOrder := func(order string) *corev1.Secret {
			s := workOrderSecret(ns, order)
			s.Labels = map[string]string{selfhostedv1alpha1.LabelEnvironment: envName, selfhostedv1alpha1.LabelOrderID: order}
			s.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(env, selfhostedv1alpha1.GroupVersion.WithKind("ClaudeEnvironment"))}
			return s
		}
		orphan, lagging := workOrder("orphan"), workOrder("lagging")
		Expect(k8sClient.Create(ctx, orphan)).To(Succeed())
		Expect(k8sClient.Create(ctx, lagging)).To(Succeed())
		// Without the environment label the ClaudeRunner never shows up in the
		// sweep's cached list, as if the informer had not caught up with a
		// redelivery's create; only the API server knows it exists.
		r := ownedBy(runnerObj(ns, "lagging"), env)
		r.Labels = nil
		Expect(k8sClient.Create(ctx, r)).To(Succeed())

		clock.Shift(time.Minute)
		DeferCleanup(func() { clock.Shift(0) })
		poke(ctx, client.ObjectKeyFromObject(env), "1")
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(orphan), &corev1.Secret{}))
		}, timeout, interval).Should(BeTrue(), "the sweep must have run")
		Consistently(func() error { return k8sClient.Get(ctx, client.ObjectKeyFromObject(lagging), &corev1.Secret{}) }, 2*time.Second, interval).
			Should(Succeed(), "a Secret with a live ClaudeRunner must be kept")
		events := &corev1.EventList{}
		Expect(k8sClient.List(ctx, events, client.InNamespace(ns))).To(Succeed())
		for _, e := range events.Items {
			if e.Reason == selfhostedv1alpha1.ReasonOrphanedWorkOrderDeleted {
				Expect(e.Message).NotTo(ContainSubstring(lagging.Name))
			}
		}
	})

	It("switches fixed to onDemand and back, cleaning up each mode's objects", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := fixedEnv(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		fixedKey := types.NamespacedName{Name: "platform-runner", Namespace: ns}
		orch := types.NamespacedName{Name: orchestratorObjName, Namespace: ns}
		Eventually(func() error { return k8sClient.Get(ctx, fixedKey, &appsv1.Deployment{}) }, timeout, interval).Should(Succeed())

		Expect(k8sClient.Get(ctx, key, env)).To(Succeed())
		env.Spec.Fixed = nil
		env.Spec.OnDemand = &selfhostedv1alpha1.OnDemandSpec{}
		Expect(k8sClient.Update(ctx, env)).To(Succeed())
		Eventually(func() error { return k8sClient.Get(ctx, orch, &appsv1.Deployment{}) }, timeout, interval).Should(Succeed())
		Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, fixedKey, &appsv1.Deployment{})) }, timeout, interval).Should(BeTrue())
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionSecretOnRunners), timeout, interval).Should(HaveField("Status", metav1.ConditionFalse))

		Expect(k8sClient.Get(ctx, key, env)).To(Succeed())
		env.Spec.OnDemand = nil
		env.Spec.Fixed = &selfhostedv1alpha1.FixedFleetSpec{Replicas: ptr.To[int32](1)}
		Expect(k8sClient.Update(ctx, env)).To(Succeed())
		Eventually(func() error { return k8sClient.Get(ctx, fixedKey, &appsv1.Deployment{}) }, timeout, interval).Should(Succeed())
		for _, obj := range []client.Object{&policyv1.PodDisruptionBudget{}, &appsv1.Deployment{}, &rbacv1.RoleBinding{}, &rbacv1.Role{}, &corev1.ServiceAccount{}} {
			Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, orch, obj)) }, timeout, interval).Should(BeTrue())
		}
	})

	It("checks the wrapper key even when the wrapper and host config share a ConfigMap", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: sharedConfigMap, Namespace: ns}, Data: map[string]string{settingsKey: "{}"}})).To(Succeed())
		env := fixedEnv(ns)
		env.Spec.Runner.HostConfig = &selfhostedv1alpha1.ConfigMapRef{Name: sharedConfigMap}
		env.Spec.Runner.WrapperScript = &selfhostedv1alpha1.ConfigMapKeyRef{Name: sharedConfigMap, Key: "wrap.sh"}
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Eventually(condition(ctx, client.ObjectKeyFromObject(env), selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonConfigMapMissing))
	})
})

var _ = Describe("ClaudeEnvironment protected warm pool", func() {
	ctx := context.Background()
	runnerKey := func(ns string) types.NamespacedName {
		return types.NamespacedName{Name: envName + "-runner", Namespace: ns}
	}
	gone := func(key types.NamespacedName, obj client.Object) func() bool {
		return func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, obj)) }
	}
	// expectRunnerRBACGone waits until the runner ServiceAccount, Role and RoleBinding are deleted.
	expectRunnerRBACGone := func(key types.NamespacedName) {
		for _, obj := range []client.Object{&corev1.ServiceAccount{}, &rbacv1.Role{}, &rbacv1.RoleBinding{}} {
			EventuallyWithOffset(1, gone(key, obj), timeout, interval).Should(BeTrue(), "%T", obj)
		}
	}
	// createPool creates a protected warm pool, its Secret and its access list,
	// and waits for the runner RBAC.
	createPool := func(ns string, mutate func(*selfhostedv1alpha1.ClaudeEnvironment)) types.NamespacedName {
		ExpectWithOffset(1, k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		ExpectWithOffset(1, k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := restrictedEnv(ns, selfhostedv1alpha1.AuthorizationEnforce)
		env.Spec.OnDemand.Orchestrator.MinIdle = 1
		if mutate != nil {
			mutate(env)
		}
		ExpectWithOffset(1, k8sClient.Create(ctx, env)).To(Succeed())
		EventuallyWithOffset(1, func() error { return k8sClient.Get(ctx, runnerKey(ns), &rbacv1.RoleBinding{}) }, timeout, interval).Should(Succeed())
		return client.ObjectKeyFromObject(env)
	}

	It("creates the runner ServiceAccount, Role and RoleBinding for a protected pool", func() {
		ns := newNamespace(ctx)
		key := createPool(ns, nil)
		rk := runnerKey(ns)

		sa := &corev1.ServiceAccount{}
		Expect(k8sClient.Get(ctx, rk, sa)).To(Succeed())
		Expect(sa.OwnerReferences[0].Name).To(Equal(envName))
		env := &selfhostedv1alpha1.ClaudeEnvironment{}
		Expect(k8sClient.Get(ctx, key, env)).To(Succeed())
		role := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, rk, role)).To(Succeed())
		Expect(role.Rules).To(Equal(builders.RunnerRole(env).Rules))
		Expect(role.Rules[0].ResourceNames).To(Equal([]string{accessListName}))
		binding := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, rk, binding)).To(Succeed())
		Expect(binding.RoleRef.Name).To(Equal(rk.Name))
		Expect(binding.Subjects).To(ConsistOf(rbacv1.Subject{Kind: "ServiceAccount", Name: rk.Name, Namespace: ns}))

		By("granting the new ConfigMap when the access list moves")
		const movedList = "moved-list"
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: movedList, Namespace: ns},
			Data: map[string]string{accessListKey: alice}})).To(Succeed())
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization.AllowedAccountsFrom.ConfigMapKeyRef.Name = movedList
		})
		Eventually(func() ([]string, error) {
			got := &rbacv1.Role{}
			if err := k8sClient.Get(ctx, rk, got); err != nil {
				return nil, err
			}
			return got.Rules[0].ResourceNames, nil
		}, timeout, interval).Should(Equal([]string{movedList}))

		By("binding the pod template's own ServiceAccount and removing the one the operator made")
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.PodTemplate.ServiceAccountName = "team-runner"
		})
		Eventually(func() ([]rbacv1.Subject, error) {
			got := &rbacv1.RoleBinding{}
			return got.Subjects, k8sClient.Get(ctx, rk, got)
		}, timeout, interval).Should(ConsistOf(rbacv1.Subject{Kind: "ServiceAccount", Name: "team-runner", Namespace: ns}))
		Eventually(gone(rk, &corev1.ServiceAccount{}), timeout, interval).Should(BeTrue())
	})

	It("removes them when the access list is removed", func() {
		ns := newNamespace(ctx)
		key := createPool(ns, nil)
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.Authorization = nil })
		expectRunnerRBACGone(runnerKey(ns))
	})

	It("removes them without a hook image when the access list is removed", func() {
		ns := newNamespace(ctx)
		key := createPool(ns, nil)
		envReconciler.SetHookImage("")
		DeferCleanup(func() { envReconciler.SetHookImage(testHookImage) })
		poke(ctx, key, "unset")
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(
			haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonHookImageUnset))
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(And(
			haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonAccessListEnforced),
			HaveField("Message", HaveSuffix("; no new pod starts with the check until the operator's hook image is set"))))

		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.Authorization = nil })
		expectRunnerRBACGone(runnerKey(ns))
	})

	It("removes them when minIdle returns to 0", func() {
		ns := newNamespace(ctx)
		key := createPool(ns, nil)
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.OnDemand.Orchestrator.MinIdle = 0 })
		expectRunnerRBACGone(runnerKey(ns))
	})

	It("creates the check's NetworkPolicy with runner.networkPolicy.enabled, and removes it with the access list", func() {
		ns := newNamespace(ctx)
		key := createPool(ns, nil)
		env := &selfhostedv1alpha1.ClaudeEnvironment{}
		Expect(k8sClient.Get(ctx, key, env)).To(Succeed())
		checkKey := types.NamespacedName{Name: builders.AccessCheckNetworkPolicyName(env), Namespace: ns}
		apiKey := types.NamespacedName{Name: builders.APIServerNetworkPolicyName(env), Namespace: ns}
		Consistently(gone(checkKey, &networkingv1.NetworkPolicy{}), "2s", interval).Should(BeTrue(), "not without runner.networkPolicy.enabled")

		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.NetworkPolicy = &selfhostedv1alpha1.NetworkPolicySpec{Enabled: true, EgressCIDRs: []string{testEgressCIDR}}
		})
		check, api := &networkingv1.NetworkPolicy{}, &networkingv1.NetworkPolicy{}
		Eventually(func() error { return k8sClient.Get(ctx, checkKey, check) }, timeout, interval).Should(Succeed())
		Expect(k8sClient.Get(ctx, apiKey, api)).To(Succeed())
		Expect(check.Name).To(Equal(envName + "-egress-apiserver-check"))
		Expect(check.Spec.PodSelector.MatchLabels).To(HaveKeyWithValue(selfhostedv1alpha1.LabelAccessCheck, "true"))
		Expect(check.Spec.Egress).To(Equal(api.Spec.Egress))
		Expect(check.OwnerReferences[0].Name).To(Equal(envName))

		By("removing it with the access list, and keeping the orchestrator's")
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.Authorization = nil })
		Eventually(gone(checkKey, &networkingv1.NetworkPolicy{}), timeout, interval).Should(BeTrue())
		Expect(k8sClient.Get(ctx, apiKey, &networkingv1.NetworkPolicy{})).To(Succeed())

		By("removing it when minIdle returns to 0")
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization = accessListSpec(selfhostedv1alpha1.AuthorizationEnforce)
		})
		Eventually(func() error { return k8sClient.Get(ctx, checkKey, &networkingv1.NetworkPolicy{}) }, timeout, interval).Should(Succeed())
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.OnDemand.Orchestrator.MinIdle = 0 })
		Eventually(gone(checkKey, &networkingv1.NetworkPolicy{}), timeout, interval).Should(BeTrue())

		By("removing it when runner.networkPolicy is disabled")
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.OnDemand.Orchestrator.MinIdle = 1 })
		Eventually(func() error { return k8sClient.Get(ctx, checkKey, &networkingv1.NetworkPolicy{}) }, timeout, interval).Should(Succeed())
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.Runner.NetworkPolicy.Enabled = false })
		Eventually(gone(checkKey, &networkingv1.NetworkPolicy{}), timeout, interval).Should(BeTrue())
	})

	// liveStandby starts a standby runner on the pool and waits for its pod.
	liveStandby := func(key types.NamespacedName, order string) types.NamespacedName {
		env := &selfhostedv1alpha1.ClaudeEnvironment{}
		ExpectWithOffset(1, k8sClient.Get(ctx, key, env)).To(Succeed())
		rk := startStandby(ctx, env, order)
		EventuallyWithOffset(1, func() error { return k8sClient.Get(ctx, rk, &corev1.Pod{}) }, timeout, interval).Should(Succeed())
		setPodPhase(ctx, rk, corev1.PodRunning, nil)
		EventuallyWithOffset(1, runnerPhase(ctx, rk), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))
		return rk
	}
	present := func(key types.NamespacedName, obj client.Object) func() error {
		return func() error { return k8sClient.Get(ctx, key, obj) }
	}
	// expectRunnerRBACKept checks for a while that the runner ServiceAccount, Role and RoleBinding stay.
	expectRunnerRBACKept := func(key types.NamespacedName) {
		ConsistentlyWithOffset(1, func(g Gomega) {
			for _, obj := range []client.Object{&corev1.ServiceAccount{}, &rbacv1.Role{}, &rbacv1.RoleBinding{}} {
				g.Expect(k8sClient.Get(ctx, key, obj)).To(Succeed(), "%T", obj)
			}
		}, "2s", interval).Should(Succeed())
	}
	finish := func(rk types.NamespacedName) {
		setPodPhase(ctx, rk, corev1.PodSucceeded, &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: metav1.Now()})
		EventuallyWithOffset(1, runnerPhase(ctx, rk), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerSucceeded))
	}

	It("keeps the runner ServiceAccount, Role and RoleBinding at minIdle 0 while a standby runner has not ended, and removes them once the last standby runner has ended", func() {
		ns := newNamespace(ctx)
		key := createPool(ns, nil)
		first, second := liveStandby(key, "order-standby-1"), liveStandby(key, "order-standby-2")

		By("keeping them at minIdle 0 while a standby runner has not ended")
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.OnDemand.Orchestrator.MinIdle = 0 })
		expectRunnerRBACKept(runnerKey(ns))
		finish(first)
		expectRunnerRBACKept(runnerKey(ns))

		By("removing them once the last standby runner has ended")
		finish(second)
		expectRunnerRBACGone(runnerKey(ns))
	})

	It("keeps the check's NetworkPolicy under the same condition", func() {
		ns := newNamespace(ctx)
		key := createPool(ns, func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.NetworkPolicy = &selfhostedv1alpha1.NetworkPolicySpec{Enabled: true, EgressCIDRs: []string{testEgressCIDR}}
		})
		checkKey := types.NamespacedName{Name: envName + "-egress-apiserver-check", Namespace: ns}
		Eventually(present(checkKey, &networkingv1.NetworkPolicy{}), timeout, interval).Should(Succeed())
		rk := liveStandby(key, "order-standby-np")

		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.OnDemand.Orchestrator.MinIdle = 0 })
		Consistently(present(checkKey, &networkingv1.NetworkPolicy{}), "2s", interval).Should(Succeed())
		finish(rk)
		Eventually(gone(checkKey, &networkingv1.NetworkPolicy{}), timeout, interval).Should(BeTrue())
	})

	It("still removes them at once when the access list is removed", func() {
		ns := newNamespace(ctx)
		key := createPool(ns, func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.NetworkPolicy = &selfhostedv1alpha1.NetworkPolicySpec{Enabled: true, EgressCIDRs: []string{testEgressCIDR}}
		})
		checkKey := types.NamespacedName{Name: envName + "-egress-apiserver-check", Namespace: ns}
		Eventually(present(checkKey, &networkingv1.NetworkPolicy{}), timeout, interval).Should(Succeed())
		rk := liveStandby(key, "order-standby-unlisted")

		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.Authorization = nil })
		expectRunnerRBACGone(runnerKey(ns))
		Eventually(gone(checkKey, &networkingv1.NetworkPolicy{}), timeout, interval).Should(BeTrue())
		Expect(runnerPhase(ctx, rk)()).To(Equal(selfhostedv1alpha1.RunnerRunning), "the standby runner had not ended")
	})
})
