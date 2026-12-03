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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/metrics"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/metrics/metricstest"
)

const (
	accessListName = "platform-access"
	accessListKey  = "accounts"
	alice          = "user_01EXAMPLE0000000000000001"
	bob            = "user_01EXAMPLE0000000000000002"
)

func accessListSpec(mode selfhostedv1alpha1.AuthorizationMode) *selfhostedv1alpha1.AuthorizationSpec {
	return &selfhostedv1alpha1.AuthorizationSpec{Mode: mode, AllowedAccountsFrom: selfhostedv1alpha1.AccountListSource{
		ConfigMapKeyRef: selfhostedv1alpha1.ConfigMapKeyRef{Name: accessListName, Key: accessListKey}}}
}

func accessList(ns string, lines ...string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: accessListName, Namespace: ns},
		Data: map[string]string{accessListKey: strings.Join(lines, "\n")}}
}

// restrictedEnv is an on-demand environment with an access list; an empty mode
// is left for the API server to default.
func restrictedEnv(ns string, mode selfhostedv1alpha1.AuthorizationMode) *selfhostedv1alpha1.ClaudeEnvironment {
	env := onDemandEnvObj(ns)
	env.Spec.Authorization = accessListSpec(mode)
	return env
}

// refusingInSession enforces an access list and delivers refusals in the session.
func refusingInSession(ns string) *selfhostedv1alpha1.ClaudeEnvironment {
	env := restrictedEnv(ns, selfhostedv1alpha1.AuthorizationEnforce)
	env.Spec.Authorization.Refusal = selfhostedv1alpha1.RefusalInSession
	return env
}

// startRefusedRunner creates the work order and the refusal runner the hook
// would for bob, an account the access list refuses.
func startRefusedRunner(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, order string) types.NamespacedName {
	ExpectWithOffset(1, k8sClient.Create(ctx, hookWorkOrder(env, order))).To(Succeed())
	r := ownedBy(runnerObj(env.Namespace, order), env)
	r.Spec.AccountID, r.Spec.Refused = bob, true
	ExpectWithOffset(1, k8sClient.Create(ctx, r)).To(Succeed())
	return client.ObjectKeyFromObject(r)
}

// startRunner creates the work order and the ClaudeRunner the hook would for account.
func startRunner(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, order, account string) types.NamespacedName {
	ExpectWithOffset(1, k8sClient.Create(ctx, hookWorkOrder(env, order))).To(Succeed())
	r := ownedBy(runnerObj(env.Namespace, order), env)
	r.Spec.AccountID = account
	ExpectWithOffset(1, k8sClient.Create(ctx, r)).To(Succeed())
	return client.ObjectKeyFromObject(r)
}

// runUntilRunning starts a runner for account and reports its pod Running.
func runUntilRunning(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, order, account string) types.NamespacedName {
	key := startRunner(ctx, env, order, account)
	EventuallyWithOffset(1, func() error { return k8sClient.Get(ctx, key, &corev1.Pod{}) }, timeout, interval).Should(Succeed())
	setPodPhase(ctx, key, corev1.PodRunning, nil)
	EventuallyWithOffset(1, runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))
	return key
}

func setAccessList(ctx context.Context, ns string, lines ...string) {
	ExpectWithOffset(1, k8sClient.Update(ctx, accessList(ns, lines...))).To(Succeed())
}

func updateEnv(ctx context.Context, key types.NamespacedName, mutate func(*selfhostedv1alpha1.ClaudeEnvironment)) {
	ExpectWithOffset(1, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		env := &selfhostedv1alpha1.ClaudeEnvironment{}
		if err := k8sClient.Get(ctx, key, env); err != nil {
			return err
		}
		mutate(env)
		return k8sClient.Update(ctx, env)
	})).To(Succeed())
}

// expectStopped waits for the runner to fail as Unauthorized with its pod gone
// and returns the message it carries.
func expectStopped(ctx context.Context, key types.NamespacedName) string {
	EventuallyWithOffset(1, runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
	got := &selfhostedv1alpha1.ClaudeRunner{}
	ExpectWithOffset(1, k8sClient.Get(ctx, key, got)).To(Succeed())
	ExpectWithOffset(1, got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonUnauthorized))
	EventuallyWithOffset(1, func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Pod{})) }, timeout, interval).Should(BeTrue())
	return got.Status.Message
}

var _ = Describe("Access list", func() {
	ctx := context.Background()

	It("refuses an account that is not on the list, and a session without one, before any pod exists", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := restrictedEnv(ns, "")
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Expect(env.Spec.Authorization.Mode).To(Equal(selfhostedv1alpha1.AuthorizationEnforce), "an unset mode must default to Enforce")

		Expect(expectStopped(ctx, startRunner(ctx, env, "order-denied", bob))).To(ContainSubstring("account " + bob + " is not on"))
		Expect(expectStopped(ctx, startRunner(ctx, env, "order-anon", ""))).To(ContainSubstring("no user account ID"))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeUnauthorized)).To(Equal(2.0))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeFailed)).To(Equal(2.0))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeCreated)).To(Equal(0.0), "no pod may be created for a refused account")
	})

	It("stops a running session once its account is taken off the list, and leaves the others alone", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice+"  # lead", bob))).To(Succeed())
		env := restrictedEnv(ns, selfhostedv1alpha1.AuthorizationEnforce)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		aliceRunner := runUntilRunning(ctx, env, "order-alice", alice)
		bobRunner := runUntilRunning(ctx, env, "order-bob", bob)

		setAccessList(ctx, ns, bob)
		Expect(expectStopped(ctx, aliceRunner)).To(ContainSubstring("account " + alice + " is not on"))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeUnauthorized)).To(Equal(1.0))
		Consistently(runnerPhase(ctx, bobRunner), "2s", interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))
		Expect(k8sClient.Get(ctx, bobRunner, &corev1.Pod{})).To(Succeed())
	})

	It("reports a stopped session as Unauthorized only, while its pod is still being deleted", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := restrictedEnv(ns, selfhostedv1alpha1.AuthorizationEnforce)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := startRunner(ctx, env, "order-held", alice)
		pod := &corev1.Pod{}
		Eventually(func() error { return k8sClient.Get(ctx, key, pod) }, timeout, interval).Should(Succeed())
		holdDeletion(ctx, pod)
		setPodPhase(ctx, key, corev1.PodRunning, nil)
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))

		setAccessList(ctx, ns, bob)
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
		Eventually(func() *metav1.Time {
			cur := &corev1.Pod{}
			_ = k8sClient.Get(ctx, key, cur)
			return cur.DeletionTimestamp
		}, timeout, interval).ShouldNot(BeNil())
		Consistently(func() string {
			cur := &selfhostedv1alpha1.ClaudeRunner{}
			_ = k8sClient.Get(ctx, key, cur)
			return cur.Status.Reason
		}, "2s", interval).Should(Equal(selfhostedv1alpha1.ReasonUnauthorized))
		Expect(eventMessages(ctx, ns, selfhostedv1alpha1.ReasonPodLost)()).To(BeEmpty())
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeFailed)).To(Equal(1.0))
	})

	It("stops a runner that names the environment without carrying its label", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := restrictedEnv(ns, selfhostedv1alpha1.AuthorizationEnforce)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Expect(k8sClient.Create(ctx, hookWorkOrder(env, "order-bare"))).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-bare"), env)
		r.Labels, r.Spec.AccountID = nil, alice
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)
		Eventually(func() error { return k8sClient.Get(ctx, key, &corev1.Pod{}) }, timeout, interval).Should(Succeed())
		setPodPhase(ctx, key, corev1.PodRunning, nil)
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))

		setAccessList(ctx, ns, bob)
		Expect(expectStopped(ctx, key)).To(ContainSubstring("account " + alice + " is not on"))
	})

	It("stops nobody while the list cannot be read, and applies the edit once it can", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := restrictedEnv(ns, selfhostedv1alpha1.AuthorizationEnforce)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := runUntilRunning(ctx, env, "order-unread", alice)

		runnerReader.fail.Store(true)
		DeferCleanup(func() { runnerReader.fail.Store(false) })
		setAccessList(ctx, ns, bob)
		Consistently(runnerPhase(ctx, key), "2s", interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))
		Expect(k8sClient.Get(ctx, key, &corev1.Pod{})).To(Succeed())

		// The failed passes are retried with a growing delay; a change to the
		// runner brings the next pass forward so the spec does not wait on it.
		runnerReader.fail.Store(false)
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			cur := &selfhostedv1alpha1.ClaudeRunner{}
			if err := k8sClient.Get(ctx, key, cur); err != nil {
				return err
			}
			cur.Annotations = map[string]string{"test/reads-are-back": "1"}
			return k8sClient.Update(ctx, cur)
		})).To(Succeed())
		Expect(expectStopped(ctx, key)).To(ContainSubstring("account " + alice + " is not on"))
	})

	It("records a session that finished as Succeeded even when its account has since left the list", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := restrictedEnv(ns, selfhostedv1alpha1.AuthorizationEnforce)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := runUntilRunning(ctx, env, "order-done", alice)

		// While the list cannot be read, the edit cannot be applied: only the
		// pod's own outcome can end the runner. Reads come back once that
		// outcome is recorded, so the order of the two does not depend on timing.
		runnerReader.fail.Store(true)
		DeferCleanup(func() { runnerReader.fail.Store(false) })
		setAccessList(ctx, ns, bob)
		setPodPhase(ctx, key, corev1.PodSucceeded, &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: metav1.Now()})
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerSucceeded))

		runnerReader.fail.Store(false)
		Consistently(runnerPhase(ctx, key), "2s", interval).Should(Equal(selfhostedv1alpha1.RunnerSucceeded))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeUnauthorized)).To(Equal(0.0))
	})

	It("stops every running session when the list is deleted", func() {
		ns := newNamespace(ctx)
		list := accessList(ns, alice)
		Expect(k8sClient.Create(ctx, list)).To(Succeed())
		env := restrictedEnv(ns, selfhostedv1alpha1.AuthorizationEnforce)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := runUntilRunning(ctx, env, "order-gone", alice)

		Expect(k8sClient.Delete(ctx, list)).To(Succeed())
		Expect(expectStopped(ctx, key)).To(ContainSubstring("access list is unavailable"))
	})

	It("lets an unlisted account run in Audit mode, reports it, and stops it once the mode is Enforce", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := restrictedEnv(ns, selfhostedv1alpha1.AuthorizationAudit)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := runUntilRunning(ctx, env, "order-audit", bob)
		Eventually(eventMessages(ctx, ns, selfhostedv1alpha1.ReasonUnauthorizedAudit), timeout, interval).
			Should(ContainElement(ContainSubstring("account " + bob + " is not on")))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeUnauthorized)).To(Equal(0.0))

		updateEnv(ctx, client.ObjectKeyFromObject(env), func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization.Mode = selfhostedv1alpha1.AuthorizationEnforce
		})
		Expect(expectStopped(ctx, key)).To(ContainSubstring("account " + bob + " is not on"))
	})

	It("reports a refusal in the session with a pod that never runs Claude", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := refusingInSession(ns)
		env.Spec.Runner.WrapperScript = &selfhostedv1alpha1.ConfigMapKeyRef{Name: "wrapper", Key: "wrapper.sh"}
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "wrapper", Namespace: ns},
			Data: map[string]string{"wrapper.sh": "exec \"$@\""}})).To(Succeed())
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := startRefusedRunner(ctx, env, "order-refused")

		pod := &corev1.Pod{}
		Eventually(func() error { return k8sClient.Get(ctx, key, pod) }, timeout, interval).Should(Succeed())
		Expect(pod.Labels).To(HaveKeyWithValue(selfhostedv1alpha1.LabelRefusal, "true"))
		Expect(pod.Spec.InitContainers[0].Name).To(Equal(builders.RefusalInitContainerName))
		Expect(pod.Spec.InitContainers[0].Image).To(Equal(testHookImage))
		Expect(pod.Spec.InitContainers[0].Args).To(ConsistOf("--install-refusal", builders.RefusalInstallDir, ContainSubstring("account "+bob+" is not on")))
		Expect(pod.Spec.Containers[0].Args).To(ContainElements("--exec-path", builders.RefusalMountPath+"/"+builders.RefusalWrapperName,
			"--hooks-dir", builders.RefusalMountPath+"/"+builders.RefusalHooksDirName))
		Expect(pod.Spec.Containers[0].Args).NotTo(ContainElement(ContainSubstring(builders.WrapperMountPath)), "the environment's own wrapper must not run")
		Expect(pod.Spec.ActiveDeadlineSeconds).To(HaveValue(Equal(builders.RefusalDeadlineSeconds(env))))

		By("letting the pod run: it is not a session to stop, also when the list changes")
		setPodPhase(ctx, key, corev1.PodRunning, nil)
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))
		setAccessList(ctx, ns, "# nobody")
		Consistently(runnerPhase(ctx, key), "2s", interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))
		Expect(k8sClient.Get(ctx, key, &corev1.Pod{})).To(Succeed())

		By("ending as Unauthorized once the pod has reported, however the pod itself exited")
		setPodPhase(ctx, key, corev1.PodSucceeded, &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: metav1.Now()})
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonUnauthorized))
		Expect(got.Status.Message).To(ContainSubstring("account " + bob + " is not on"))
		Consistently(func() error { return k8sClient.Get(ctx, key, &corev1.Pod{}) }, "2s", interval).Should(Succeed(), "the finished pod is kept until the TTL")
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeCreated)).To(Equal(1.0))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeUnauthorized)).To(Equal(1.0))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeFailed)).To(Equal(1.0))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeSucceeded)).To(Equal(0.0))
		Eventually(eventMessages(ctx, ns, selfhostedv1alpha1.ReasonUnauthorized), timeout, interval).Should(ContainElement(ContainSubstring("account " + bob + " is not on")))

		By("giving the hook what it needs to count refusal runners, and saying so on the environment")
		Eventually(func() ([]string, error) {
			role := &rbacv1.Role{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: orchestratorObjName, Namespace: ns}, role); err != nil {
				return nil, err
			}
			return role.Rules[1].Verbs, nil
		}, timeout, interval).Should(ContainElement("list"))
		Eventually(condition(ctx, client.ObjectKeyFromObject(env), selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(
			HaveField("Message", ContainSubstring("refusals are shown in the session")))
	})

	It("refuses a runner the hook refused even when its account is on the list by now", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice, bob))).To(Succeed())
		env := refusingInSession(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := startRefusedRunner(ctx, env, "order-late")

		pod := &corev1.Pod{}
		Eventually(func() error { return k8sClient.Get(ctx, key, pod) }, timeout, interval).Should(Succeed())
		Expect(pod.Labels).To(HaveKeyWithValue(selfhostedv1alpha1.LabelRefusal, "true"))
		Expect(pod.Spec.InitContainers[0].Args[2]).To(And(ContainSubstring("send a new message to try again"), Not(ContainSubstring(bob))))
		Expect(pod.Spec.Containers[0].Args).To(ContainElement(builders.RefusalMountPath + "/" + builders.RefusalWrapperName))
	})

	It("says so when the refusal pod fails before it can report", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := refusingInSession(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := startRefusedRunner(ctx, env, "order-oom")
		pod := &corev1.Pod{}
		Eventually(func() error { return k8sClient.Get(ctx, key, pod) }, timeout, interval).Should(Succeed())

		// The installer is killed: the pod fails and its runner never starts.
		pod.Status.Phase = corev1.PodFailed
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: builders.RefusalInitContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}}}}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: builders.RunnerContainerName,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonUnauthorized))
		Expect(got.Status.Message).To(And(ContainSubstring("account "+bob+" is not on"),
			ContainSubstring("the refusal pod failed (pod failed: init container install-refusal exited with code 137 (OOMKilled))"),
			ContainSubstring("the session may not show this")))
	})

	It("says so when a refusal pod never starts, and removes it", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := refusingInSession(ns)
		env.Spec.OnDemand.Orchestrator.ExpectedSpawnSeconds = 30
		env.Spec.OnDemand.Orchestrator.HookTimeoutSeconds = 15
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := startRefusedRunner(ctx, env, "order-stuck")
		pod := &corev1.Pod{}
		Eventually(func() error { return k8sClient.Get(ctx, key, pod) }, timeout, interval).Should(Succeed())
		Expect(pod.Spec.ActiveDeadlineSeconds).To(HaveValue(Equal(int64(30+180))), "the deadline follows the time a runner pod is given to start")
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerPending))

		clock.Shift(2 * time.Minute)
		DeferCleanup(func() { clock.Shift(0) })
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			cur := &selfhostedv1alpha1.ClaudeRunner{}
			if err := k8sClient.Get(ctx, key, cur); err != nil {
				return err
			}
			cur.Annotations = map[string]string{"test/spawn-deadline": "passed"}
			return k8sClient.Update(ctx, cur)
		})).To(Succeed())

		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonSpawnTimeout))
		Expect(got.Status.Message).To(And(HavePrefix("refusal pod did not start within 30 seconds"), ContainSubstring("was not shown in the session")))
		Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Pod{})) }, timeout, interval).Should(BeTrue())
	})

	It("starts nothing for an unlisted account whose runner is not marked refused, whatever the refusal setting", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := refusingInSession(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Expect(expectStopped(ctx, startRunner(ctx, env, "order-unmarked", bob))).To(ContainSubstring("account " + bob + " is not on"))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeCreated)).To(Equal(0.0))
	})

	It("flags an environment key that another environment in the namespace also uses", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := restrictedEnv(ns, selfhostedv1alpha1.AuthorizationEnforce)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		degraded := condition(ctx, key, selfhostedv1alpha1.ConditionDegraded)
		Eventually(degraded, timeout, interval).Should(HaveField("Status", metav1.ConditionFalse))

		By("a fixed fleet that registers with the same key")
		fleet := fixedEnv(ns)
		fleet.Name = "fleet"
		Expect(k8sClient.Create(ctx, fleet)).To(Succeed())
		Eventually(degraded, timeout, interval).Should(And(
			haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonEnvironmentKeyShared),
			HaveField("Message", And(ContainSubstring(`ClaudeEnvironment "fleet"`), ContainSubstring("sessions refused here can run there")))))
		Expect(condition(ctx, client.ObjectKeyFromObject(fleet), selfhostedv1alpha1.ConditionDegraded)()).To(
			HaveField("Status", metav1.ConditionFalse), "only the environment with the access list is flagged")

		By("clearing once the fleet uses a key of its own, without waiting for a resync")
		Expect(k8sClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "fleet-key", Namespace: ns},
			Data: map[string][]byte{"environment-secret": []byte("ccenvkey_other")}})).To(Succeed())
		updateEnv(ctx, client.ObjectKeyFromObject(fleet), func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.EnvironmentSecretRef.Name = "fleet-key"
		})
		Eventually(degraded, timeout, interval).Should(HaveField("Status", metav1.ConditionFalse))

		By("leaving alone a second environment held to the same list")
		twin := restrictedEnv(ns, selfhostedv1alpha1.AuthorizationEnforce)
		twin.Name = "twin"
		Expect(k8sClient.Create(ctx, twin)).To(Succeed())
		Consistently(degraded, "2s", interval).Should(HaveField("Status", metav1.ConditionFalse))

		By("flagging it once it only audits")
		updateEnv(ctx, client.ObjectKeyFromObject(twin), func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization.Mode = selfhostedv1alpha1.AuthorizationAudit
		})
		Eventually(degraded, timeout, interval).Should(And(
			haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonEnvironmentKeyShared), HaveField("Message", ContainSubstring(`"twin"`))))

		By("clearing when that environment is deleted")
		Expect(k8sClient.Delete(ctx, twin)).To(Succeed())
		Eventually(degraded, timeout, interval).Should(HaveField("Status", metav1.ConditionFalse))
	})

	It("reports the access list on the environment and grants the orchestrator that one ConfigMap", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		list := accessList(ns, alice, bob)
		Expect(k8sClient.Create(ctx, list)).To(Succeed())
		env := restrictedEnv(ns, selfhostedv1alpha1.AuthorizationEnforce)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := client.ObjectKeyFromObject(env)
		orch := types.NamespacedName{Name: orchestratorObjName, Namespace: ns}
		grant := rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"}, ResourceNames: []string{accessListName}}
		roleRules := func() ([]rbacv1.PolicyRule, error) {
			role := &rbacv1.Role{}
			return role.Rules, k8sClient.Get(ctx, orch, role)
		}

		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(And(
			haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonAccessListEnforced), HaveField("Message", ContainSubstring("2 accounts allowed"))))
		Eventually(roleRules, timeout, interval).Should(ContainElement(grant))

		By("ignoring lines that are not account IDs and reporting their numbers, never their text")
		setAccessList(ctx, ns, alice, "bob@example.com", "user_")
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(And(
			haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonAccessListInvalid),
			HaveField("Message", And(ContainSubstring("lines 2, 3 are not account IDs"), Not(ContainSubstring("bob@example.com"))))))
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(
			HaveField("Message", ContainSubstring("1 account allowed")))
		Expect(eventMessages(ctx, ns, selfhostedv1alpha1.ReasonAccessListInvalid)()).NotTo(ContainElement(ContainSubstring("bob@example.com")))

		By("saying that everyone is refused once the list is gone")
		Expect(k8sClient.Delete(ctx, list)).To(Succeed())
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(And(
			haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonAccessListMissing), HaveField("Message", ContainSubstring("every session is refused"))))

		By("reporting Audit mode as not restricting")
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization.Mode = selfhostedv1alpha1.AuthorizationAudit
		})
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionAccessRestricted), timeout, interval).Should(
			haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonAccessListAudited))

		By("dropping the condition and the grant with spec.authorization")
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.Authorization = nil })
		Eventually(func() (*metav1.Condition, error) {
			got := &selfhostedv1alpha1.ClaudeEnvironment{}
			err := k8sClient.Get(ctx, key, got)
			return meta.FindStatusCondition(got.Status.Conditions, selfhostedv1alpha1.ConditionAccessRestricted), err
		}, timeout, interval).Should(BeNil())
		Eventually(roleRules, timeout, interval).ShouldNot(ContainElement(grant))
		Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(HaveField("Status", metav1.ConditionFalse))
	})
})
