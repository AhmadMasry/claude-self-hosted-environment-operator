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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/metrics"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/metrics/metricstest"
)

// crashLoopBackOff is the kubelet's reason for a container waiting to restart.
const crashLoopBackOff = "CrashLoopBackOff"

func TestRunnerGone(t *testing.T) {
	checkedAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	lock := &selfhostedv1alpha1.ClaudeRunnerLock{Spec: selfhostedv1alpha1.ClaudeRunnerLockSpec{CheckedAt: metav1.NewTime(checkedAt)}}
	running := func(at time.Time, restarts int32) []corev1.ContainerStatus {
		return []corev1.ContainerStatus{{Name: builders.RunnerContainerName, RestartCount: restarts,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(at)}}}}
	}
	terminated := func(finished time.Time) []corev1.ContainerStatus {
		return []corev1.ContainerStatus{{Name: builders.RunnerContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: metav1.NewTime(finished)}}}}
	}
	backOff := func(finished time.Time) []corev1.ContainerStatus {
		return []corev1.ContainerStatus{{Name: builders.RunnerContainerName, RestartCount: 1,
			State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: crashLoopBackOff}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, FinishedAt: metav1.NewTime(finished)}}}}
	}
	// restarted is a runner running since at after a previous run that ended at finished.
	restarted := func(at, finished time.Time) []corev1.ContainerStatus {
		s := running(at, 1)
		s[0].LastTerminationState = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: metav1.NewTime(finished)}}
		return s
	}
	cases := []struct {
		name     string
		statuses []corev1.ContainerStatus
		want     bool
	}{
		{"running since the lock's second, after a run that ended in that second", restarted(checkedAt, checkedAt), true},
		{"running since the lock's second, after a run that ended a second before", restarted(checkedAt, checkedAt.Add(-time.Second)), false},
		{"running since the lock's second, no previous run", running(checkedAt, 0), false},
		{"running since the lock's second, previous run with no finish time", restarted(checkedAt, time.Time{}), false},
		{"running since before the lock", running(checkedAt.Add(-10*time.Second), 0), false},
		{"restarted once before the lock, then served", running(checkedAt.Add(-10*time.Second), 1), false},
		{"running since after the lock", running(checkedAt.Add(25*time.Second), 1), true},
		{"running since the lock's second", running(checkedAt, 1), false},
		{"terminated after the lock", terminated(checkedAt.Add(20 * time.Second)), true},
		{"terminated in the lock's second", terminated(checkedAt), true},
		{"terminated before the lock: the status is older than the lock", terminated(checkedAt.Add(-5 * time.Second)), false},
		{"terminated with no finish time", terminated(time.Time{}), false},
		{"waiting in back-off after a run that ended after the lock", backOff(checkedAt.Add(20 * time.Second)), true},
		{"Review Focus 1: failed at start, restarted, the status still shows the back-off", backOff(checkedAt.Add(-5 * time.Second)), false},
		{"waiting with no last termination", []corev1.ContainerStatus{{Name: builders.RunnerContainerName,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}}}, false},
		{"no status for the runner container", []corev1.ContainerStatus{{Name: "sidecar",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: tc.statuses}}
			if got := runnerGone(pod, lock); got != tc.want {
				t.Errorf("runnerGone = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRunnerStoppable(t *testing.T) {
	startedAt := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 25, 0, time.UTC))
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: startedAt}}
	terminated := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: startedAt}}
	failed := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, FinishedAt: startedAt}}
	runner := func(state corev1.ContainerState, ready bool) corev1.ContainerStatus {
		return corev1.ContainerStatus{Name: builders.RunnerContainerName, RestartCount: 1, State: state, Ready: ready}
	}
	readySidecar := corev1.ContainerStatus{Name: "istio-proxy", State: running, Ready: true}
	cases := []struct {
		name     string
		statuses []corev1.ContainerStatus
		want     bool
	}{
		{"running and ready", []corev1.ContainerStatus{runner(running, true)}, true},
		{"running, not ready", []corev1.ContainerStatus{runner(running, false)}, false},
		{"waiting in back-off", []corev1.ContainerStatus{runner(corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{Reason: crashLoopBackOff}}, false)}, true},
		{"waiting for any other reason", []corev1.ContainerStatus{runner(corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}, false)}, true},
		{"terminated", []corev1.ContainerStatus{runner(terminated, false)}, false},
		{"terminated with a failure", []corev1.ContainerStatus{runner(failed, false)}, false},
		{"no status for the runner container", []corev1.ContainerStatus{readySidecar}, false},
		{"another container's status is ignored", []corev1.ContainerStatus{readySidecar, runner(running, false)}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: tc.statuses}}
			if got := runnerStoppable(pod); got != tc.want {
				t.Errorf("runnerStoppable = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDeleteLockLogsWhy(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := selfhostedv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	lock := func() *selfhostedv1alpha1.ClaudeRunnerLock {
		return &selfhostedv1alpha1.ClaudeRunnerLock{ObjectMeta: metav1.ObjectMeta{Name: "00000000-0000-4000-8000-000000000001", Namespace: "claude"},
			Spec: selfhostedv1alpha1.ClaudeRunnerLockSpec{PodName: "platform-runner-a"}}
	}
	run := func(t *testing.T, stored bool, reason lockRemoval) string {
		t.Helper()
		b := fake.NewClientBuilder().WithScheme(scheme)
		if stored {
			b = b.WithObjects(lock())
		}
		r := &ClaudeEnvironmentReconciler{Client: b.Build()}
		var lines []string
		ctx := logf.IntoContext(context.Background(), funcr.New(func(prefix, args string) { lines = append(lines, args) }, funcr.Options{}))
		if err := r.deleteLock(ctx, lock(), reason); err != nil {
			t.Fatal(err)
		}
		return strings.Join(lines, "\n")
	}
	if got := run(t, true, lockOrphaned); !strings.Contains(got, "Removed a runner lock that matches no runner pod of the environment") {
		t.Errorf("orphan: %s", got)
	}
	if got := run(t, true, lockListRemoved); !strings.Contains(got, "Removed a runner lock of an environment whose access list was removed") {
		t.Errorf("list removed: %s", got)
	}
	if got := run(t, false, lockOrphaned); strings.Contains(got, "Removed") {
		t.Errorf("a lock that was already gone is not reported removed: %s", got)
	}
}

func TestReconcileLocksGoesOnPastOneLock(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := selfhostedv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	// setup makes a protected fleet with two pods whose locks name bob, whom
	// the list refuses. The client fails the first pod delete when failDelete
	// is set; the reader fails every access list read when failList is set and
	// counts them.
	setup := func(t *testing.T, ns string, failDelete, failList bool) (*ClaudeEnvironmentReconciler, client.Client, *atomic.Int32) {
		t.Helper()
		env := protectedFleet(ns)
		checkedAt := metav1.NewTime(time.Now().Truncate(time.Second))
		objs := make([]client.Object, 0, 6)
		objs = append(objs, env, accessList(ns, alice))
		for i, name := range []string{"platform-runner-a", "platform-runner-b"} {
			uid := types.UID(fmt.Sprintf("00000000-0000-4000-8000-00000000000%d", i+1))
			objs = append(objs,
				&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: uid, Labels: builders.RunnerSelectorLabels(env)}},
				&selfhostedv1alpha1.ClaudeRunnerLock{ObjectMeta: metav1.ObjectMeta{Name: string(uid), Namespace: ns,
					Labels: map[string]string{selfhostedv1alpha1.LabelEnvironment: env.Name}},
					Spec: selfhostedv1alpha1.ClaudeRunnerLockSpec{PodName: name, AccountID: bob, SessionID: standbySession, CheckedAt: checkedAt}})
		}
		var deletes, listReads atomic.Int32
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, ok := obj.(*corev1.Pod); ok && deletes.Add(1) == 1 && failDelete {
					return apierrors.NewConflict(corev1.Resource("pods"), obj.GetName(), errors.New("injected stale pod"))
				}
				return c.Delete(ctx, obj, opts...)
			},
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.ConfigMap); ok {
					listReads.Add(1)
					if failList {
						return apierrors.NewServiceUnavailable("injected access list read failure")
					}
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
		r := &ClaudeEnvironmentReconciler{Client: c, Reader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(10)}
		return r, c, &listReads
	}
	pods := func(t *testing.T, c client.Client, ns string) int {
		t.Helper()
		list := &corev1.PodList{}
		if err := c.List(context.Background(), list, client.InNamespace(ns)); err != nil {
			t.Fatal(err)
		}
		return len(list.Items)
	}

	t.Run("a failed pod delete does not keep the next pod", func(t *testing.T) {
		const ns = "locks-one-fails"
		r, c, _ := setup(t, ns, true, false)
		env := &selfhostedv1alpha1.ClaudeEnvironment{}
		if err := c.Get(context.Background(), types.NamespacedName{Name: envName, Namespace: ns}, env); err != nil {
			t.Fatal(err)
		}
		err := r.reconcileLocks(context.Background(), env)
		if !apierrors.IsConflict(err) {
			t.Errorf("reconcileLocks = %v, want the conflict of the first delete", err)
		}
		if got := pods(t, c, ns); got != 1 {
			t.Errorf("%d pods left, want 1: the second pod is deleted on the same pass", got)
		}
	})

	t.Run("an unreadable list ends the pass at its first read", func(t *testing.T) {
		const ns = "locks-list-fails"
		r, c, listReads := setup(t, ns, false, true)
		env := &selfhostedv1alpha1.ClaudeEnvironment{}
		if err := c.Get(context.Background(), types.NamespacedName{Name: envName, Namespace: ns}, env); err != nil {
			t.Fatal(err)
		}
		if err := r.reconcileLocks(context.Background(), env); !apierrors.IsServiceUnavailable(err) {
			t.Errorf("reconcileLocks = %v, want the failed list read", err)
		}
		if got := listReads.Load(); got != 1 {
			t.Errorf("%d access list reads, want 1", got)
		}
		if got := pods(t, c, ns); got != 2 {
			t.Errorf("%d pods left, want 2", got)
		}
	})
}

// setRunnerState reports the runner container of pod in state, after restarts.
// A running container is reported ready, as the kubelet reports it once its
// readiness probe has passed; setRunnerStatus reports any other status.
func setRunnerState(ctx context.Context, pod *corev1.Pod, state corev1.ContainerState, restarts int32) {
	GinkgoHelper()
	setRunnerStatus(ctx, pod, corev1.ContainerStatus{RestartCount: restarts, State: state, Ready: state.Running != nil})
}

// setRunnerStatus reports cs as the status of the runner container of pod.
func setRunnerStatus(ctx context.Context, pod *corev1.Pod, cs corev1.ContainerStatus) {
	GinkgoHelper()
	cur := &corev1.Pod{}
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), cur)).To(Succeed())
	cur.Status.Phase = corev1.PodRunning
	cs.Name = builders.RunnerContainerName
	cur.Status.ContainerStatuses = []corev1.ContainerStatus{cs}
	Expect(k8sClient.Status().Update(ctx, cur)).To(Succeed())
}

func runningSince(at time.Time) corev1.ContainerState {
	return corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(at)}}
}

// exitedAt is a runner container that exited at finished.
func exitedAt(finished time.Time) corev1.ContainerState {
	return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: metav1.NewTime(finished)}}
}

// backOffAfter is a runner container the kubelet holds in back-off after a run
// that ended at finished.
func backOffAfter(finished time.Time) corev1.ContainerStatus {
	return corev1.ContainerStatus{RestartCount: 1,
		State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: crashLoopBackOff}},
		LastTerminationState: exitedAt(finished)}
}

// restartedNotReady is a runner container the kubelet restarted at startedAt
// whose readiness probe has not passed yet.
func restartedNotReady(startedAt time.Time) corev1.ContainerStatus {
	return corev1.ContainerStatus{RestartCount: 1, State: runningSince(startedAt), Ready: false}
}

// fleetLock creates, as the access check would, a lock for pod that carries
// the environment label. podName is normally the pod's own name.
func fleetLock(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, pod *corev1.Pod, podName, account string,
	refused bool, checkedAt time.Time) *selfhostedv1alpha1.ClaudeRunnerLock {
	lock := &selfhostedv1alpha1.ClaudeRunnerLock{
		ObjectMeta: metav1.ObjectMeta{Name: string(pod.UID), Namespace: pod.Namespace,
			Labels: map[string]string{selfhostedv1alpha1.LabelEnvironment: env.Name}},
		Spec: selfhostedv1alpha1.ClaudeRunnerLockSpec{PodName: podName, AccountID: account, SessionID: standbySession,
			Refused: refused, CheckedAt: metav1.NewTime(checkedAt)},
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, lock)).To(Succeed())
	return lock
}

// leftoverStandbyPod creates a runner pod of env controlled by a ClaudeRunner
// (one that does not exist, so that only the environment controller acts),
// as a warm pool leaves one behind when the environment becomes a fixed fleet.
// checked pods carry the access-check label.
func leftoverStandbyPod(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, name string, checked bool) *corev1.Pod {
	labels := builders.RunnerSelectorLabels(env)
	if checked {
		labels[selfhostedv1alpha1.LabelAccessCheck] = "true"
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace, Labels: labels,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: selfhostedv1alpha1.GroupVersion.String(), Kind: "ClaudeRunner",
				Name: name, UID: "00000000-0000-4000-8000-0000000000aa", Controller: new(true)}}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: builders.RunnerContainerName, Image: runnerImage}}},
	}
	ExpectWithOffset(1, k8sClient.Create(ctx, pod)).To(Succeed())
	return pod
}

var _ = Describe("ClaudeEnvironment controller and the locks of fleet pods", func() {
	ctx := context.Background()

	// startFleet creates the Secret, the access list and env, and waits for the
	// fleet's Deployment.
	startFleet := func(env *selfhostedv1alpha1.ClaudeEnvironment) types.NamespacedName {
		ExpectWithOffset(1, k8sClient.Create(ctx, envSecret(env.Namespace, "environment-secret"))).To(Succeed())
		ExpectWithOffset(1, k8sClient.Create(ctx, accessList(env.Namespace, alice))).To(Succeed())
		ExpectWithOffset(1, k8sClient.Create(ctx, env)).To(Succeed())
		EventuallyWithOffset(1, fleetTemplate(ctx, env.Namespace), timeout, interval).Should(
			HaveField("Labels", HaveKeyWithValue(selfhostedv1alpha1.LabelAccessCheck, "true")))
		return client.ObjectKeyFromObject(env)
	}
	// servingPod creates a checked fleet pod whose runner runs since startedAt.
	servingPod := func(env *selfhostedv1alpha1.ClaudeEnvironment, name string, startedAt time.Time) *corev1.Pod {
		pod := fleetPod(ctx, env, name, true)
		setRunnerState(ctx, pod, runningSince(startedAt), 0)
		return pod
	}
	gone := func(obj client.Object) func() bool {
		return func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj.DeepCopyObject().(client.Object)))
		}
	}
	kept := func(pod *corev1.Pod) {
		ConsistentlyWithOffset(1, func() (types.UID, error) {
			cur := &corev1.Pod{}
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), cur)
			return cur.UID, err
		}, "2s", interval).Should(Equal(pod.UID))
	}
	// seen waits until the manager's cache has pod as the API server has it
	// now, then makes the controller reconcile the environment at key.
	seen := func(key types.NamespacedName, pod *corev1.Pod, value string) {
		GinkgoHelper()
		want := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), want)).To(Succeed())
		Eventually(func() (string, error) {
			cur := &corev1.Pod{}
			err := envClient.Get(ctx, client.ObjectKeyFromObject(pod), cur)
			return cur.ResourceVersion, err
		}, timeout, interval).Should(Equal(want.ResourceVersion))
		poke(ctx, key, value)
	}
	unauthorized := func(ns string) float64 { return metricstest.RunnersTotal(ns, envName, metrics.OutcomeUnauthorized) }
	// now is truncated to the second, as the lock and the container status store it.
	now := func() time.Time { return time.Now().Truncate(time.Second) }

	It("keeps a pod whose account is listed", func() {
		env := protectedFleet(newNamespace(ctx))
		key := startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))
		fleetLock(ctx, env, pod, pod.Name, alice, false, t)
		poke(ctx, key, "1")
		kept(pod)
	})

	It("deletes a pod whose lock names an account that is not listed", func() {
		env := protectedFleet(newNamespace(ctx))
		key := startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))
		fleetLock(ctx, env, pod, pod.Name, bob, false, t)

		Eventually(gone(pod), timeout, interval).Should(BeTrue())
		Eventually(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized), timeout, interval).Should(
			ConsistOf(And(ContainSubstring(pod.Name), ContainSubstring(standbySession), ContainSubstring("account "+bob+" is not on"))))
		Expect(unauthorized(env.Namespace)).To(Equal(1.0))

		By("making both once")
		poke(ctx, key, "1")
		Consistently(eventCount(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized), "2s", interval).Should(Equal(int32(1)))
		Expect(unauthorized(env.Namespace)).To(Equal(1.0))
	})

	It("deletes it when the account is taken off the list later", func() {
		env := protectedFleet(newNamespace(ctx))
		startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))
		fleetLock(ctx, env, pod, pod.Name, alice, false, t)
		kept(pod)

		setAccessList(ctx, env.Namespace, bob)
		Eventually(gone(pod), timeout, interval).Should(BeTrue())
		Eventually(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized), timeout, interval).Should(
			ConsistOf(ContainSubstring("account " + alice + " is not on")))
	})

	It("does not delete a pod over a refusal lock while its runner runs", func() {
		env := protectedFleet(newNamespace(ctx))
		key := startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))
		fleetLock(ctx, env, pod, pod.Name, bob, true, t)
		poke(ctx, key, "1")
		kept(pod)
		Expect(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized)()).To(BeEmpty())
	})

	It("deletes a pod with a refusal lock once its runner has exited", func() {
		env := protectedFleet(newNamespace(ctx))
		key := startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))
		fleetLock(ctx, env, pod, pod.Name, bob, true, t)
		kept(pod)

		setRunnerStatus(ctx, pod, backOffAfter(t.Add(20*time.Second)))
		Eventually(gone(pod), timeout, interval).Should(BeTrue())
		Eventually(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized), timeout, interval).Should(
			ConsistOf(And(ContainSubstring(pod.Name), ContainSubstring("refused session "+standbySession), ContainSubstring(bob))))
		poke(ctx, key, "1")
		Consistently(eventCount(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized), "2s", interval).Should(Equal(int32(1)))
		Expect(unauthorized(env.Namespace)).To(Equal(1.0))
	})

	It("leaves a ClaudeRunner's pod to its runner: no replacement over a refusal lock, no event", func() {
		env := protectedFleet(newNamespace(ctx))
		key := startFleet(env)
		t := now()
		pod := leftoverStandbyPod(ctx, env, "platform-standby-a", true)
		By("reporting a status on which a fleet pod would be replaced, so that only the ClaudeRunner keeps it")
		setRunnerStatus(ctx, pod, backOffAfter(t.Add(20*time.Second)))
		lock := fleetLock(ctx, env, pod, pod.Name, bob, true, t)
		poke(ctx, key, "1")
		kept(pod)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lock), &selfhostedv1alpha1.ClaudeRunnerLock{})).To(Succeed())
		Expect(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized)()).To(BeEmpty())
		Expect(unauthorized(env.Namespace)).To(Equal(0.0))
	})

	It("leaves a ClaudeRunner's pod to its runner: no deletion over a refused account, no event", func() {
		env := protectedFleet(newNamespace(ctx))
		key := startFleet(env)
		t := now()
		pod := leftoverStandbyPod(ctx, env, "platform-standby-a", true)
		setRunnerState(ctx, pod, runningSince(t.Add(-10*time.Second)), 0)
		lock := fleetLock(ctx, env, pod, pod.Name, bob, false, t)
		poke(ctx, key, "1")
		kept(pod)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lock), &selfhostedv1alpha1.ClaudeRunnerLock{})).To(Succeed())
		Expect(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized)()).To(BeEmpty())
		Expect(unauthorized(env.Namespace)).To(Equal(0.0))
	})

	It("replaces a pod whose runner exited after serving a listed account", func() {
		env := protectedFleet(newNamespace(ctx))
		startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))
		fleetLock(ctx, env, pod, pod.Name, alice, false, t)
		kept(pod)

		By("restarting the runner after the lock was written")
		setRunnerState(ctx, pod, runningSince(t.Add(25*time.Second)), 1)
		Eventually(gone(pod), timeout, interval).Should(BeTrue())
		Consistently(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized), "2s", interval).Should(BeEmpty())
		Expect(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorizedAudit)()).To(BeEmpty())
		Expect(unauthorized(env.Namespace)).To(Equal(0.0))
	})

	It("replaces a pod whose runner restarted in the second its lock was written, once it is ready", func() {
		env := protectedFleet(newNamespace(ctx))
		startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))
		fleetLock(ctx, env, pod, pod.Name, alice, false, t)
		kept(pod)

		By("restarting the runner within the lock's second")
		cs := corev1.ContainerStatus{RestartCount: 1, State: runningSince(t), Ready: true, LastTerminationState: exitedAt(t)}
		setRunnerStatus(ctx, pod, cs)
		Eventually(gone(pod), timeout, interval).Should(BeTrue())
		Consistently(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized), "2s", interval).Should(BeEmpty())
		Expect(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorizedAudit)()).To(BeEmpty())
		Expect(unauthorized(env.Namespace)).To(Equal(0.0))
	})

	It("waits for a restarted runner to be ready before it replaces the pod", func() {
		env := protectedFleet(newNamespace(ctx))
		key := startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))
		fleetLock(ctx, env, pod, pod.Name, bob, true, t)
		kept(pod)

		By("keeping the pod while the restarted runner is not ready")
		setRunnerStatus(ctx, pod, restartedNotReady(t.Add(25*time.Second)))
		seen(key, pod, "1")
		kept(pod)
		Expect(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized)()).To(BeEmpty())
		Expect(unauthorized(env.Namespace)).To(Equal(0.0))

		By("replacing it once the runner is ready")
		setRunnerState(ctx, pod, runningSince(t.Add(25*time.Second)), 1)
		Eventually(gone(pod), timeout, interval).Should(BeTrue())
		Eventually(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized), timeout, interval).Should(
			ConsistOf(And(ContainSubstring("replaced runner pod "+pod.Name), ContainSubstring("refused session "+standbySession))))
		Expect(unauthorized(env.Namespace)).To(Equal(1.0))
	})

	It("keeps a pod whose runner has terminated until the kubelet reports it waiting", func() {
		env := protectedFleet(newNamespace(ctx))
		key := startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))
		fleetLock(ctx, env, pod, pod.Name, alice, false, t)
		kept(pod)

		By("keeping the pod while the runner container is terminated")
		setRunnerState(ctx, pod, exitedAt(t.Add(20*time.Second)), 0)
		seen(key, pod, "1")
		kept(pod)

		By("replacing it once the container waits with that run as its last state")
		setRunnerStatus(ctx, pod, backOffAfter(t.Add(20*time.Second)))
		Eventually(gone(pod), timeout, interval).Should(BeTrue())
		Expect(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized)()).To(BeEmpty())
	})

	It("keeps a pod that restarted before its lock was written", func() {
		env := protectedFleet(newNamespace(ctx))
		key := startFleet(env)
		t := now()
		pod := fleetPod(ctx, env, "platform-runner-a", true)
		setRunnerState(ctx, pod, runningSince(t.Add(-10*time.Second)), 1)
		fleetLock(ctx, env, pod, pod.Name, alice, false, t)
		poke(ctx, key, "1")
		kept(pod)
	})

	It("keeps a pod whose status still shows the back-off from before its lock was written", func() {
		env := protectedFleet(newNamespace(ctx))
		key := startFleet(env)
		t := now()
		pod := fleetPod(ctx, env, "platform-runner-a", true)
		setRunnerStatus(ctx, pod, backOffAfter(t.Add(-5*time.Second)))
		fleetLock(ctx, env, pod, pod.Name, alice, false, t)
		poke(ctx, key, "1")
		kept(pod)
	})

	It("leaves a pod without a lock to the kubelet", func() {
		env := protectedFleet(newNamespace(ctx))
		key := startFleet(env)
		pod := fleetPod(ctx, env, "platform-runner-a", true)
		setRunnerState(ctx, pod, corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: crashLoopBackOff}}, 1)
		poke(ctx, key, "1")
		kept(pod)
	})

	It("deletes nothing when the list cannot be read", func() {
		env := protectedFleet(newNamespace(ctx))
		key := startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))

		envReader.failConfigMaps.Store(true)
		DeferCleanup(func() { envReader.failConfigMaps.Store(false) })
		fleetLock(ctx, env, pod, pod.Name, bob, false, t)
		poke(ctx, key, "1")
		kept(pod)

		envReader.failConfigMaps.Store(false)
		poke(ctx, key, "2")
		Eventually(gone(pod), timeout, interval).Should(BeTrue())
	})

	It("in Audit mode deletes no running pod and reports UnauthorizedAudit when the pod is replaced", func() {
		env := protectedFleet(newNamespace(ctx))
		env.Spec.Authorization.Mode = selfhostedv1alpha1.AuthorizationAudit
		key := startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))
		fleetLock(ctx, env, pod, pod.Name, bob, false, t)
		poke(ctx, key, "1")
		kept(pod)
		Expect(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorizedAudit)()).To(BeEmpty(), "reported when the pod is replaced, not before")

		setRunnerStatus(ctx, pod, backOffAfter(t.Add(20*time.Second)))
		Eventually(gone(pod), timeout, interval).Should(BeTrue())
		Eventually(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorizedAudit), timeout, interval).Should(
			ConsistOf(And(ContainSubstring(pod.Name), ContainSubstring("account "+bob+" is not on"))))
		poke(ctx, key, "2")
		Consistently(eventCount(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorizedAudit), "2s", interval).Should(Equal(int32(1)))
		Expect(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized)()).To(BeEmpty())
		Expect(unauthorized(env.Namespace)).To(Equal(0.0))
	})

	It("deletes with a UID precondition", func() {
		env := protectedFleet(newNamespace(ctx))
		startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))

		By("recreating the pod under the same name just before the operator deletes it")
		var once sync.Once
		recreated := make(chan types.UID, 1)
		envClient.onPodDelete(func(obj client.Object) {
			if obj.GetName() != pod.Name {
				return
			}
			once.Do(func() {
				old := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace}}
				if err := k8sClient.Delete(ctx, old); err != nil {
					return
				}
				fresh := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace, Labels: pod.Labels},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: builders.RunnerContainerName, Image: runnerImage}}}}
				if err := k8sClient.Create(ctx, fresh); err == nil {
					recreated <- fresh.UID
				}
			})
		})
		lock := fleetLock(ctx, env, pod, pod.Name, bob, false, t)

		var uid types.UID
		Eventually(recreated, timeout, interval).Should(Receive(&uid))
		Expect(uid).NotTo(Equal(pod.UID))
		kept(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace, UID: uid}})
		Expect(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized)()).To(BeEmpty())
		Expect(unauthorized(env.Namespace)).To(Equal(0.0))

		By("removing the old pod's lock, which no live pod has now")
		Eventually(gone(lock), timeout, interval).Should(BeTrue())
	})

	It("removes a lock whose pod is gone", func() {
		env := protectedFleet(newNamespace(ctx))
		startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))
		lock := fleetLock(ctx, env, pod, pod.Name, alice, false, t)
		kept(pod)

		Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
		Eventually(gone(lock), timeout, interval).Should(BeTrue())

		By("doing the same on an on-demand environment with a pool")
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		pool := protectedPool(ns)
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		ghost := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "platform-runner-gone", Namespace: ns,
			UID: "00000000-0000-4000-8000-000000000001"}}
		poolLock := fleetLock(ctx, pool, ghost, ghost.Name, alice, false, t)
		Eventually(gone(poolLock), timeout, interval).Should(BeTrue())
	})

	It("removes a lock whose podName is not the pod with that UID", func() {
		env := protectedFleet(newNamespace(ctx))
		startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))
		other := servingPod(env, "platform-runner-b", t.Add(-10*time.Second))
		lock := fleetLock(ctx, env, pod, other.Name, bob, false, t)

		Eventually(gone(lock), timeout, interval).Should(BeTrue())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(other), &corev1.Pod{})).To(Succeed())
	})

	It("keeps a lock whose pod is alive with the lock's UID but is not one of the environment's runner pods", func() {
		env := protectedFleet(newNamespace(ctx))
		key := startFleet(env)
		t := now()
		other := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "platform-other-a", Namespace: env.Namespace},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: builders.RunnerContainerName, Image: runnerImage}}}}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		lock := fleetLock(ctx, env, other, other.Name, bob, false, t)
		poke(ctx, key, "1")

		Consistently(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(lock), &selfhostedv1alpha1.ClaudeRunnerLock{})
		}, "2s", interval).Should(Succeed())
		kept(other)
		Expect(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized)()).To(BeEmpty())
	})

	It("removes the locks left when the access list is removed", func() {
		env := protectedFleet(newNamespace(ctx))
		key := startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))
		lock := fleetLock(ctx, env, pod, pod.Name, alice, false, t)
		kept(pod)

		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.Authorization = nil })
		Eventually(gone(lock), timeout, interval).Should(BeTrue())

		By("leaving the pod to the kubelet, even once its runner has exited")
		setRunnerStatus(ctx, pod, backOffAfter(t.Add(20*time.Second)))
		kept(pod)
	})

	// withoutSecret deletes the environment's Secret and waits until a pass has
	// reported it missing, so every later pass stops before the workload.
	withoutSecret := func(key types.NamespacedName) {
		ExpectWithOffset(1, k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: envSecretName, Namespace: key.Namespace}})).To(Succeed())
		EventuallyWithOffset(1, condition(ctx, key, selfhostedv1alpha1.ConditionSecretFound), timeout, interval).Should(
			haveReason(metav1.ConditionFalse, selfhostedv1alpha1.ReasonSecretMissing))
	}

	It("deletes a pod whose account left the list while the Secret is missing", func() {
		env := protectedFleet(newNamespace(ctx))
		key := startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))
		fleetLock(ctx, env, pod, pod.Name, alice, false, t)
		kept(pod)

		withoutSecret(key)
		setAccessList(ctx, env.Namespace, bob)
		Eventually(gone(pod), timeout, interval).Should(BeTrue())
		Eventually(eventMessages(ctx, env.Namespace, selfhostedv1alpha1.ReasonUnauthorized), timeout, interval).Should(
			ConsistOf(ContainSubstring("account " + alice + " is not on")))
	})

	It("replaces a pod whose runner has exited while the Secret is missing", func() {
		env := protectedFleet(newNamespace(ctx))
		key := startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))
		fleetLock(ctx, env, pod, pod.Name, alice, false, t)
		kept(pod)

		withoutSecret(key)
		setRunnerState(ctx, pod, runningSince(t.Add(25*time.Second)), 1)
		Eventually(gone(pod), timeout, interval).Should(BeTrue())
	})

	It("reconciles the environment when a lock appears", func() {
		env := protectedFleet(newNamespace(ctx))
		startFleet(env)
		t := now()
		pod := servingPod(env, "platform-runner-a", t.Add(-10*time.Second))
		kept(pod)

		fleetLock(ctx, env, pod, pod.Name, bob, false, t)
		Eventually(gone(pod), timeout, interval).Should(BeTrue())
	})
})
