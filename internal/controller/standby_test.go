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
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/metrics"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/metrics/metricstest"
)

const standbySession = "cse_01EXAMPLE0000000000000001"

// runningStandby starts a standby runner on env, reports its pod Running and
// returns the runner's key and its pod.
func runningStandby(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, order string) (types.NamespacedName, *corev1.Pod) {
	key := startStandby(ctx, env, order)
	pod := &corev1.Pod{}
	EventuallyWithOffset(1, func() error { return k8sClient.Get(ctx, key, pod) }, timeout, interval).Should(Succeed())
	setPodPhase(ctx, key, corev1.PodRunning, nil)
	EventuallyWithOffset(1, runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))
	return key, pod
}

// writeLock creates the lock the pod's access check would write, named after
// the pod's UID. podName is normally the pod's own name.
func writeLock(ctx context.Context, pod *corev1.Pod, podName, account string, refused bool) {
	lock := &selfhostedv1alpha1.ClaudeRunnerLock{
		ObjectMeta: metav1.ObjectMeta{Name: string(pod.UID), Namespace: pod.Namespace},
		Spec: selfhostedv1alpha1.ClaudeRunnerLockSpec{PodName: podName, AccountID: account, SessionID: standbySession,
			Refused: refused, CheckedAt: metav1.Now()},
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, lock)).To(Succeed())
}

// pokeRunner changes an annotation so the runner is reconciled again.
func pokeRunner(ctx context.Context, key types.NamespacedName, value string) {
	ExpectWithOffset(1, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cur := &selfhostedv1alpha1.ClaudeRunner{}
		if err := k8sClient.Get(ctx, key, cur); err != nil {
			return err
		}
		cur.Annotations = map[string]string{"test/standby-poke": value}
		return k8sClient.Update(ctx, cur)
	})).To(Succeed())
}

// startPrewarmed creates the runner the hook writes for a pre-warm request of
// an environment without an access list: no session, no account, not standby.
func startPrewarmed(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, order string) types.NamespacedName {
	ExpectWithOffset(1, k8sClient.Create(ctx, hookWorkOrder(env, order))).To(Succeed())
	r := ownedBy(runnerObj(env.Namespace, order), env)
	r.Spec.SessionID = ""
	ExpectWithOffset(1, k8sClient.Create(ctx, r)).To(Succeed())
	return client.ObjectKeyFromObject(r)
}

func auditPool(ns string) *selfhostedv1alpha1.ClaudeEnvironment {
	env := protectedPool(ns)
	env.Spec.Authorization.Mode = selfhostedv1alpha1.AuthorizationAudit
	return env
}

var _ = Describe("ClaudeRunner controller and the locks of standby runners", func() {
	ctx := context.Background()

	stillRunning := func(key types.NamespacedName) {
		ConsistentlyWithOffset(1, runnerPhase(ctx, key), "2s", interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))
		ExpectWithOffset(1, k8sClient.Get(ctx, key, &corev1.Pod{})).To(Succeed())
	}

	It("leaves a standby runner without a lock alone", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := protectedPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key, _ := runningStandby(ctx, env, "order-no-lock")

		setAccessList(ctx, ns, "# nobody")
		stillRunning(key)
	})

	It("stops a standby runner whose lock names an account that is not listed", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := protectedPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key, pod := runningStandby(ctx, env, "order-unlisted")

		writeLock(ctx, pod, pod.Name, bob, false)
		Expect(expectStopped(ctx, key)).To(ContainSubstring("account " + bob + " is not on"))
		Eventually(eventMessages(ctx, ns, selfhostedv1alpha1.ReasonUnauthorized), timeout, interval).
			Should(ContainElement(ContainSubstring("account " + bob + " is not on")))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeUnauthorized)).To(Equal(1.0))
		events := &corev1.EventList{}
		Expect(k8sClient.List(ctx, events, client.InNamespace(ns))).To(Succeed())
		found := 0
		for _, e := range events.Items {
			if e.Reason == selfhostedv1alpha1.ReasonUnauthorized {
				found++
				Expect(e.Type).To(Equal(corev1.EventTypeWarning), "event %q", e.Message)
			}
		}
		Expect(found).To(BeNumerically(">", 0), "no Unauthorized event to check")
	})

	It("stops it when the account is taken off the list later", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := protectedPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key, pod := runningStandby(ctx, env, "order-removed")
		writeLock(ctx, pod, pod.Name, alice, false)
		stillRunning(key)

		setAccessList(ctx, ns, bob)
		Expect(expectStopped(ctx, key)).To(ContainSubstring("account " + alice + " is not on"))
	})

	It("does not stop on a refusal lock while the pod runs", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := protectedPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key, pod := runningStandby(ctx, env, "order-refusing")

		writeLock(ctx, pod, pod.Name, bob, true)
		stillRunning(key)
	})

	It("ends a runner Failed/Unauthorized when its pod finished with a refusal lock", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := protectedPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key, pod := runningStandby(ctx, env, "order-refused")
		writeLock(ctx, pod, pod.Name, bob, true)

		setPodPhase(ctx, key, corev1.PodSucceeded, &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: metav1.Now()})
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonUnauthorized))
		Expect(got.Status.Message).To(And(ContainSubstring(standbySession), ContainSubstring(bob)))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeUnauthorized)).To(Equal(1.0))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeSucceeded)).To(Equal(0.0))

		By("keeping the finished pod, as for any finished runner")
		pokeRunner(ctx, key, "after-refusal")
		Consistently(func() error { return k8sClient.Get(ctx, key, &corev1.Pod{}) }, "2s", interval).Should(Succeed())
	})

	It("notes that the session may not show the refusal when the pod failed with a refusal lock", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := protectedPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key, pod := runningStandby(ctx, env, "order-refused-failed")
		writeLock(ctx, pod, pod.Name, bob, true)

		setPodPhase(ctx, key, corev1.PodFailed, &corev1.ContainerStateTerminated{ExitCode: 1, FinishedAt: metav1.Now()})
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonUnauthorized))
		Expect(got.Status.Message).To(And(ContainSubstring(standbySession), ContainSubstring(bob),
			ContainSubstring("so the session may not show the refusal")))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeUnauthorized)).To(Equal(1.0))
	})

	It("stops nothing in Audit mode when a standby pod does not run the check", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := auditPool(ns)
		env.Spec.Authorization = nil
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key, pod := runningStandby(ctx, env, "order-audit-unchecked")
		Expect(pod.Labels).NotTo(HaveKey(selfhostedv1alpha1.LabelAccessCheck))

		updateEnv(ctx, client.ObjectKeyFromObject(env), func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization = accessListSpec(selfhostedv1alpha1.AuthorizationAudit)
		})
		// The manager's cache holds the list once the environment reports it.
		Eventually(condition(ctx, client.ObjectKeyFromObject(env), selfhostedv1alpha1.ConditionAccessRestricted),
			timeout, interval).ShouldNot(BeNil())
		pokeRunner(ctx, key, "audit-unchecked")
		stillRunning(key)
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeUnauthorized)).To(Equal(0.0))
	})

	It("stops a standby runner whose pod does not run the check", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := protectedPool(ns)
		env.Spec.Authorization = nil
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key, pod := runningStandby(ctx, env, "order-unchecked")
		Expect(pod.Labels).NotTo(HaveKey(selfhostedv1alpha1.LabelAccessCheck))

		updateEnv(ctx, client.ObjectKeyFromObject(env), func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization = accessListSpec(selfhostedv1alpha1.AuthorizationEnforce)
		})
		Expect(expectStopped(ctx, key)).To(ContainSubstring("does not run the access check"))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeUnauthorized)).To(Equal(1.0))
	})

	It("stops nobody in Audit mode and reports when the pod finishes", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := auditPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key, pod := runningStandby(ctx, env, "order-audit")
		writeLock(ctx, pod, pod.Name, bob, false)

		stillRunning(key)
		Expect(eventMessages(ctx, ns, selfhostedv1alpha1.ReasonUnauthorizedAudit)()).To(BeEmpty(), "reported when the pod finishes, not before")

		setPodPhase(ctx, key, corev1.PodSucceeded, &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: metav1.Now()})
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerSucceeded))
		Eventually(eventMessages(ctx, ns, selfhostedv1alpha1.ReasonUnauthorizedAudit), timeout, interval).
			Should(ConsistOf(ContainSubstring("account " + bob + " is not on")))
		pokeRunner(ctx, key, "after-audit")
		Consistently(eventMessages(ctx, ns, selfhostedv1alpha1.ReasonUnauthorizedAudit), "2s", interval).Should(HaveLen(1))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeUnauthorized)).To(Equal(0.0))
	})

	It("stops a standby runner started under Audit once the mode is Enforce", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := auditPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key, pod := runningStandby(ctx, env, "order-audit-agent")
		// An agent session has no user account; Audit mode let it start.
		writeLock(ctx, pod, pod.Name, "", false)
		stillRunning(key)

		updateEnv(ctx, client.ObjectKeyFromObject(env), func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization.Mode = selfhostedv1alpha1.AuthorizationEnforce
		})
		Expect(expectStopped(ctx, key)).To(ContainSubstring("no user account ID"))
	})

	It("stops a standby runner without a lock whose pod runs the check in Audit mode once the mode is Enforce", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := auditPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		// Audit mode may start a session whose lock could not be written.
		key, _ := runningStandby(ctx, env, "order-audit-unrecorded")
		stillRunning(key)

		updateEnv(ctx, client.ObjectKeyFromObject(env), func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization.Mode = selfhostedv1alpha1.AuthorizationEnforce
		})
		Expect(expectStopped(ctx, key)).To(ContainSubstring("runs the access check in Audit mode"))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeUnauthorized)).To(Equal(1.0))
	})

	It("keeps a standby runner started under Audit whose lock names a listed account", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := auditPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key, pod := runningStandby(ctx, env, "order-audit-listed")
		writeLock(ctx, pod, pod.Name, alice, false)

		updateEnv(ctx, client.ObjectKeyFromObject(env), func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization.Mode = selfhostedv1alpha1.AuthorizationEnforce
		})
		// A pass under Enforce, so that the wait below proves something.
		pokeRunner(ctx, key, "enforce")
		stillRunning(key)
	})

	It("stops a pre-warmed runner created before the list applied", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := protectedPool(ns)
		env.Spec.Authorization = nil
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		// Without a list the hook writes a pre-warm request as a plain runner:
		// no session, no account, not marked standby.
		key := startPrewarmed(ctx, env, "order-old-prewarm")
		Eventually(func() error { return k8sClient.Get(ctx, key, &corev1.Pod{}) }, timeout, interval).Should(Succeed())
		setPodPhase(ctx, key, corev1.PodRunning, nil)
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))

		updateEnv(ctx, client.ObjectKeyFromObject(env), func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization = accessListSpec(selfhostedv1alpha1.AuthorizationEnforce)
		})
		msg := expectStopped(ctx, key)
		Expect(msg).To(ContainSubstring("requested before the access list applied"))
		Expect(msg).NotTo(ContainSubstring("no user account ID"))
		Eventually(eventMessages(ctx, ns, selfhostedv1alpha1.ReasonUnauthorized), timeout, interval).
			Should(ContainElement(ContainSubstring("requested before the access list applied")))
	})

	It("stops the runner of an agent session created before the list applied, as a session without an account", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := protectedPool(ns)
		env.Spec.Authorization = nil
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := runUntilRunning(ctx, env, "order-old-agent", "")

		updateEnv(ctx, client.ObjectKeyFromObject(env), func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization = accessListSpec(selfhostedv1alpha1.AuthorizationEnforce)
		})
		Expect(expectStopped(ctx, key)).To(ContainSubstring("no user account ID"))
	})

	It("reports a pre-warmed runner created before the list applied in Audit mode, and starts it", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := auditPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		// The hook marks a pre-warm request standby once the list is there; a
		// plain one was written just before.
		key := startPrewarmed(ctx, env, "order-audit-prewarm")

		Eventually(func() error { return k8sClient.Get(ctx, key, &corev1.Pod{}) }, timeout, interval).Should(Succeed())
		Eventually(eventMessages(ctx, ns, selfhostedv1alpha1.ReasonUnauthorizedAudit), timeout, interval).
			Should(ContainElement(HaveSuffix("so its pod does not run the access check")))
		Expect(eventMessages(ctx, ns, selfhostedv1alpha1.ReasonUnauthorizedAudit)()).
			NotTo(ContainElement(ContainSubstring("no user account ID")))
	})

	It("retries when the list cannot be read", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := protectedPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key, pod := runningStandby(ctx, env, "order-unread")

		runnerReader.fail.Store(true)
		DeferCleanup(func() { runnerReader.fail.Store(false) })
		writeLock(ctx, pod, pod.Name, bob, false)
		stillRunning(key)

		runnerReader.fail.Store(false)
		pokeRunner(ctx, key, "reads-are-back")
		Expect(expectStopped(ctx, key)).To(ContainSubstring("account " + bob + " is not on"))
	})

	It("ignores a lock for a runner that is not a standby runner", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := protectedPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := runUntilRunning(ctx, env, "order-on-demand", alice)
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, key, pod)).To(Succeed())

		writeLock(ctx, pod, pod.Name, bob, false)
		stillRunning(key)
	})

	It("ignores a lock whose podName is another pod's", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := protectedPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key, pod := runningStandby(ctx, env, "order-foreign-lock")

		writeLock(ctx, pod, "another-pod", bob, false)
		pokeRunner(ctx, key, "foreign-lock")
		stillRunning(key)
	})
})

func TestStopStandbyLeavesARunnerWhenTheEnvironmentNowAudits(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := selfhostedv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const ns = "standby-mode-switch"
	// The cache still has the environment in Enforce mode; the API server
	// already has it in Audit mode.
	cached := protectedPool(ns)
	fresh := auditPool(ns)
	runner := &selfhostedv1alpha1.ClaudeRunner{ObjectMeta: metav1.ObjectMeta{Name: "order-a", Namespace: ns},
		Spec:   selfhostedv1alpha1.ClaudeRunnerSpec{EnvironmentRef: selfhostedv1alpha1.LocalObjectRef{Name: cached.Name}, Standby: true},
		Status: selfhostedv1alpha1.ClaudeRunnerStatus{Phase: selfhostedv1alpha1.RunnerRunning, PodName: "order-a"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&selfhostedv1alpha1.ClaudeRunner{}).
		WithObjects(cached, runner.DeepCopy()).Build()
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fresh).Build()
	rec := record.NewFakeRecorder(10)
	r := &ClaudeRunnerReconciler{Client: c, Reader: reader, Scheme: scheme, Recorder: rec}

	res, stopped, err := r.stopStandby(context.Background(), cached, runner, "Stopping", "stopped")
	if err != nil || stopped || !res.IsZero() {
		t.Fatalf("stopStandby = %+v, %v, %v; want nothing stopped", res, stopped, err)
	}
	if runner.Status.Phase != selfhostedv1alpha1.RunnerRunning {
		t.Errorf("runner phase %s, want Running", runner.Status.Phase)
	}
	stored := &selfhostedv1alpha1.ClaudeRunner{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(runner), stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Phase != selfhostedv1alpha1.RunnerRunning {
		t.Errorf("stored phase %s, want Running", stored.Status.Phase)
	}
	if len(rec.Events) != 0 {
		t.Errorf("%d events, want none", len(rec.Events))
	}
}

// A standby runner whose pod the operator cannot build gets a Warning event
// and an error the manager retries; it stays as it was, with no pod.
func TestStandbyPodBuildFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := selfhostedv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const ns, order = "standby-build-failure", "order-a"
	ctx := context.Background()
	env := protectedPool(ns)
	env.UID = "env-uid"
	runner := ownedBy(runnerObj(ns, order), env)
	runner.Spec.Standby, runner.Spec.SessionID = true, ""
	runner.Status = selfhostedv1alpha1.ClaudeRunnerStatus{Phase: selfhostedv1alpha1.RunnerPending,
		Reason: selfhostedv1alpha1.ReasonWorkOrderMissing, Message: "waiting"}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&selfhostedv1alpha1.ClaudeRunner{}).
		WithObjects(env, runner, hookWorkOrder(env, order)).Build()
	rec := record.NewFakeRecorder(10)
	// The real builder's error, as WithAccessCheck returns it.
	const builderErr = "builders: the runner's arguments do not end with the wrapper's --exec-path and the extraArgs"
	r := &ClaudeRunnerReconciler{Client: c, Reader: c, Scheme: scheme, Recorder: rec, HookImage: "operator:1",
		AccessCheck: func(*metav1.ObjectMeta, *corev1.PodSpec, *selfhostedv1alpha1.ClaudeEnvironment, string) error {
			return errors.New(builderErr)
		}}
	stored := &selfhostedv1alpha1.ClaudeRunner{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(runner), stored); err != nil {
		t.Fatal(err)
	}
	before := stored.Status.DeepCopy()

	_, err := r.reconcile(ctx, stored)
	const want = "could not build the runner's pod: builders: the runner's arguments do not end with the wrapper's --exec-path and the extraArgs"
	if err == nil || err.Error() != want {
		t.Fatalf("reconcile error %v, want %q", err, want)
	}
	if got := drainEvents(rec); len(got) != 1 || got[0] != corev1.EventTypeWarning+" "+selfhostedv1alpha1.ReasonPodBuildFailed+" "+want {
		t.Errorf("events %q, want one Warning PodBuildFailed %q", got, want)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: order}, &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Errorf("pod get: %v, want NotFound", err)
	}
	if !equality.Semantic.DeepEqual(before, &stored.Status) {
		t.Errorf("status changed: %+v, was %+v", stored.Status, *before)
	}
	for _, outcome := range []string{metrics.OutcomeCreated, metrics.OutcomeSucceeded, metrics.OutcomeFailed,
		metrics.OutcomeSpawnTimeout, metrics.OutcomeUnauthorized} {
		if got := metricstest.RunnersTotal(ns, env.Name, outcome); got != 0 {
			t.Errorf("%s counted %v times", outcome, got)
		}
	}
}

// podGetFailer is a client whose pod reads fail with err.
type podGetFailer struct {
	client.Client
	err error
}

func (c podGetFailer) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Pod); ok {
		return c.err
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestStoppedStandbyPodReadError(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := selfhostedv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const env, order = "platform", "order-a"
	// run reconciles a standby runner that ended Unauthorized after its pod
	// refused a session and finished, with the cached client's pod reads
	// failing with readErr. It returns the pass's error and whether the pod
	// is still there.
	run := func(t *testing.T, ns string, readErr error) (bool, error) {
		t.Helper()
		finished := metav1.NewTime(time.Now())
		runner := &selfhostedv1alpha1.ClaudeRunner{ObjectMeta: metav1.ObjectMeta{Name: order, Namespace: ns, UID: "00000000-0000-4000-8000-0000000000aa"},
			Spec: selfhostedv1alpha1.ClaudeRunnerSpec{EnvironmentRef: selfhostedv1alpha1.LocalObjectRef{Name: env}, Standby: true},
			Status: selfhostedv1alpha1.ClaudeRunnerStatus{Phase: selfhostedv1alpha1.RunnerFailed, Reason: selfhostedv1alpha1.ReasonUnauthorized,
				PodName: order, FinishedAt: &finished}}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: order, Namespace: ns},
			Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{Name: builders.RunnerContainerName,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: finished}}}}}}
		if err := controllerutil.SetControllerReference(runner, pod, scheme); err != nil {
			t.Fatal(err)
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			&selfhostedv1alpha1.ClaudeEnvironment{ObjectMeta: metav1.ObjectMeta{Name: env, Namespace: ns},
				Spec: selfhostedv1alpha1.ClaudeEnvironmentSpec{OnDemand: &selfhostedv1alpha1.OnDemandSpec{}}},
			pod, runner).Build()
		r := &ClaudeRunnerReconciler{Client: podGetFailer{Client: c, err: readErr}, Reader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(10)}
		_, err := r.reconcile(context.Background(), runner)
		return c.Get(context.Background(), client.ObjectKeyFromObject(pod), &corev1.Pod{}) == nil, err
	}

	t.Run("a read error ends the pass and deletes nothing", func(t *testing.T) {
		kept, err := run(t, "standby-read-error", apierrors.NewServiceUnavailable("injected pod read failure"))
		if !apierrors.IsServiceUnavailable(err) {
			t.Errorf("reconcile = %v, want the pod read error", err)
		}
		if !kept {
			t.Error("the kept pod of a standby runner that finished by itself was deleted over a read error")
		}
	})

	t.Run("not found means there is no finished pod", func(t *testing.T) {
		kept, err := run(t, "standby-not-found", apierrors.NewNotFound(corev1.Resource("pods"), order))
		if err != nil {
			t.Errorf("reconcile = %v, want no error", err)
		}
		if kept {
			t.Error("a pod the uncached read finds is deleted, as for a runner the controller stopped")
		}
	})
}
