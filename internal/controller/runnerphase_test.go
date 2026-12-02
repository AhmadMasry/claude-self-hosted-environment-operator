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
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/metrics"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/metrics/metricstest"
)

func podIn(phase corev1.PodPhase, cs corev1.ContainerStatus) *corev1.Pod {
	start := metav1.NewTime(time.Now().Add(-time.Minute))
	cs.Name = builders.RunnerContainerName
	return &corev1.Pod{Status: corev1.PodStatus{Phase: phase, StartTime: &start, ContainerStatuses: []corev1.ContainerStatus{cs}}}
}

func TestDerivePhase(t *testing.T) {
	end := metav1.Now()
	cases := []struct {
		name    string
		pod     *corev1.Pod
		phase   selfhostedv1alpha1.RunnerPhase
		reason  string
		contain string
		started bool
		ended   bool
	}{
		{"no pod", nil, selfhostedv1alpha1.RunnerPending, selfhostedv1alpha1.ReasonPodPending, "not created", false, false},
		{"pending, image pull", podIn(corev1.PodPending, corev1.ContainerStatus{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "pull failed"}}}),
			selfhostedv1alpha1.RunnerPending, "ImagePullBackOff", "pull failed", false, false},
		{"pending, unschedulable", func() *corev1.Pod {
			p := podIn(corev1.PodPending, corev1.ContainerStatus{})
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: "0/3 nodes"}}
			return p
		}(), selfhostedv1alpha1.RunnerPending, "Unschedulable", "0/3 nodes", false, false},
		{"running", podIn(corev1.PodRunning, corev1.ContainerStatus{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}),
			selfhostedv1alpha1.RunnerRunning, selfhostedv1alpha1.ReasonPodRunning, "", true, false},
		{"succeeded", podIn(corev1.PodSucceeded, corev1.ContainerStatus{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: end}}}),
			selfhostedv1alpha1.RunnerSucceeded, selfhostedv1alpha1.ReasonPodSucceeded, "", true, true},
		{"failed with redaction", podIn(corev1.PodFailed, corev1.ContainerStatus{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error", FinishedAt: end,
			Message: "[runner:fatal] bad token for someone@example.com"}}}),
			selfhostedv1alpha1.RunnerFailed, selfhostedv1alpha1.ReasonPodFailed, "exit code 1", true, true},
		{"failed with a bare JWT", podIn(corev1.PodFailed, corev1.ContainerStatus{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "StartError", FinishedAt: end,
			Message: "[runner:fatal] token eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9 rejected"}}}),
			selfhostedv1alpha1.RunnerFailed, selfhostedv1alpha1.ReasonPodFailed, "[redacted]", true, true},
		{"unknown", podIn(corev1.PodUnknown, corev1.ContainerStatus{}), selfhostedv1alpha1.RunnerFailed, selfhostedv1alpha1.ReasonPodFailed, "Unknown", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := derivePhase(tc.pod, time.Now())
			if got.Phase != tc.phase || got.Reason != tc.reason {
				t.Fatalf("got %s/%s want %s/%s", got.Phase, got.Reason, tc.phase, tc.reason)
			}
			if tc.contain != "" && !strings.Contains(got.Message, tc.contain) {
				t.Fatalf("message %q lacks %q", got.Message, tc.contain)
			}
			if strings.Contains(got.Message, "@example.com") || strings.Contains(got.Message, "eyJ") {
				t.Fatal("message leaked a credential")
			}
			if (got.StartedAt != nil) != tc.started || (got.FinishedAt != nil) != tc.ended {
				t.Fatalf("timestamps: started=%v ended=%v", got.StartedAt != nil, got.FinishedAt != nil)
			}
		})
	}
}

func TestDeletedBeforeFinished(t *testing.T) {
	due := time.Date(2026, 12, 2, 10, 0, 30, 0, time.UTC)
	grace := int64(30) // the deletion was requested at 10:00:00
	deleting := func(grace *int64, statuses ...corev1.ContainerStatus) *corev1.Pod {
		ts := metav1.NewTime(due)
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &ts, DeletionGracePeriodSeconds: grace},
			Status: corev1.PodStatus{ContainerStatuses: statuses}}
	}
	running := corev1.ContainerStatus{Name: builders.RunnerContainerName,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(due.Add(-time.Hour))}}}
	terminated := func(at time.Time) corev1.ContainerStatus {
		return corev1.ContainerStatus{Name: builders.RunnerContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: metav1.NewTime(at)}}}
	}
	requested := due.Add(-time.Duration(grace) * time.Second)
	cases := []struct {
		name string
		pod  *corev1.Pod
		want bool
	}{
		{"not being deleted", &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{running}}}, false},
		{"runner still running", deleting(&grace, running), true},
		{"runner terminated after the request: SIGTERM ended it", deleting(&grace, terminated(requested.Add(4*time.Second))), true},
		{"runner terminated before the request: it finished by itself", deleting(&grace, terminated(requested.Add(-5*time.Second))), false},
		{"runner terminated in the second of the request", deleting(&grace, terminated(requested)), false},
		{"no grace period recorded: the request is the deletion timestamp", deleting(nil, terminated(due.Add(-time.Second))), false},
		{"no grace period recorded, runner still running", deleting(nil, running), true},
		{"no container status", deleting(&grace), true},
		{"only another container's status", deleting(&grace, corev1.ContainerStatus{Name: "log-shipper",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{FinishedAt: metav1.NewTime(requested.Add(-time.Minute))}}}), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := deletedBeforeFinished(tc.pod); got != tc.want {
				t.Errorf("deletedBeforeFinished = %v, want %v", got, tc.want)
			}
		})
	}
}

const deletedPodEnv, deletedPodOrder = "platform", "order-a"

// deletedPodRunner stores, in namespace ns of a fake client, an on-demand
// environment and a runner in phase whose pod started at started and is
// being deleted while its runner runs, and returns a reconciler, its
// recorder and the runner as read back.
func deletedPodRunner(t *testing.T, ns string, phase selfhostedv1alpha1.RunnerPhase,
	started metav1.Time) (*ClaudeRunnerReconciler, *record.FakeRecorder, *selfhostedv1alpha1.ClaudeRunner) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := selfhostedv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	requested := metav1.NewTime(started.Add(30 * time.Second))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: deletedPodOrder, Namespace: ns, Finalizers: []string{"example.com/keep"},
		DeletionTimestamp: &requested, DeletionGracePeriodSeconds: new(int64(30))},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, StartTime: &started, ContainerStatuses: []corev1.ContainerStatus{{Name: builders.RunnerContainerName,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
	runner := &selfhostedv1alpha1.ClaudeRunner{ObjectMeta: metav1.ObjectMeta{Name: deletedPodOrder, Namespace: ns},
		Spec:   selfhostedv1alpha1.ClaudeRunnerSpec{EnvironmentRef: selfhostedv1alpha1.LocalObjectRef{Name: deletedPodEnv}},
		Status: selfhostedv1alpha1.ClaudeRunnerStatus{Phase: phase, PodName: deletedPodOrder}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&selfhostedv1alpha1.ClaudeRunner{}).WithObjects(
		&selfhostedv1alpha1.ClaudeEnvironment{ObjectMeta: metav1.ObjectMeta{Name: deletedPodEnv, Namespace: ns},
			Spec: selfhostedv1alpha1.ClaudeEnvironmentSpec{OnDemand: &selfhostedv1alpha1.OnDemandSpec{}}},
		pod, runner).Build()
	cached := &selfhostedv1alpha1.ClaudeRunner{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(runner), cached); err != nil {
		t.Fatal(err)
	}
	rec := record.NewFakeRecorder(10)
	return &ClaudeRunnerReconciler{Client: c, Reader: c, Scheme: scheme, Recorder: rec}, rec, cached
}

// drainEvents returns the events rec holds.
func drainEvents(rec *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

// A pass that reads a runner the controller has just stopped from a cache that
// still shows it running sees its pod being deleted. It must count and report
// nothing: the outcome is stored first, and that update is refused. A runner
// whose pod started and is being deleted on the first pass that sees it
// running ends PodLost with its start time, and its spawn is observed once.
func TestDeletedPodCountsOnlyOnceStored(t *testing.T) {
	const env = deletedPodEnv
	started := metav1.NewTime(time.Now().Truncate(time.Second))
	setup := func(t *testing.T, ns string, phase selfhostedv1alpha1.RunnerPhase) (*ClaudeRunnerReconciler, *record.FakeRecorder, *selfhostedv1alpha1.ClaudeRunner) {
		return deletedPodRunner(t, ns, phase, started)
	}

	t.Run("the controller stopped the runner already", func(t *testing.T) {
		const ns = "deleted-pod-stale"
		// The stale copy has not seen the pod running, so a pass that took it
		// for fresh would also observe the spawn.
		r, rec, cached := setup(t, ns, selfhostedv1alpha1.RunnerPending)
		stored := cached.DeepCopy()
		stored.Status.Phase, stored.Status.Reason = selfhostedv1alpha1.RunnerFailed, selfhostedv1alpha1.ReasonUnauthorized
		if err := r.Status().Update(context.Background(), stored); err != nil {
			t.Fatal(err)
		}
		if _, err := r.reconcile(context.Background(), cached); err != nil {
			t.Fatal(err)
		}
		if got := metricstest.RunnersTotal(ns, env, metrics.OutcomeFailed); got != 0 {
			t.Errorf("failed counted %v times for a runner already stored as Failed", got)
		}
		if got := drainEvents(rec); len(got) != 0 {
			t.Errorf("events for a runner already stored as Failed: %q", got)
		}
		if got := metricstest.SpawnCount(ns, env); got != 0 {
			t.Errorf("spawn observed %d times for a runner already stored as Failed", got)
		}
		now := &selfhostedv1alpha1.ClaudeRunner{}
		if err := r.Get(context.Background(), client.ObjectKeyFromObject(cached), now); err != nil {
			t.Fatal(err)
		}
		if now.Status.Reason != selfhostedv1alpha1.ReasonUnauthorized {
			t.Errorf("stored reason %q, want Unauthorized", now.Status.Reason)
		}
	})

	t.Run("someone else deleted the pod", func(t *testing.T) {
		const ns = "deleted-pod-fresh"
		r, rec, cached := setup(t, ns, selfhostedv1alpha1.RunnerRunning)
		if _, err := r.reconcile(context.Background(), cached); err != nil {
			t.Fatal(err)
		}
		if got := metricstest.RunnersTotal(ns, env, metrics.OutcomeFailed); got != 1 {
			t.Errorf("failed counted %v times, want 1", got)
		}
		if got := drainEvents(rec); len(got) != 1 || !strings.Contains(got[0], "PodLost runner pod order-a was deleted before it finished") {
			t.Errorf("events: %q", got)
		}
		if got := metricstest.SpawnCount(ns, env); got != 0 {
			t.Errorf("spawn observed %d times for a runner seen running before", got)
		}
	})

	t.Run("the pod is deleted on the first pass that sees it running", func(t *testing.T) {
		const ns = "deleted-pod-first-pass"
		r, rec, cached := setup(t, ns, selfhostedv1alpha1.RunnerPending)
		if _, err := r.reconcile(context.Background(), cached); err != nil {
			t.Fatal(err)
		}
		stored := &selfhostedv1alpha1.ClaudeRunner{}
		if err := r.Get(context.Background(), client.ObjectKeyFromObject(cached), stored); err != nil {
			t.Fatal(err)
		}
		if stored.Status.Phase != selfhostedv1alpha1.RunnerFailed || stored.Status.Reason != selfhostedv1alpha1.ReasonPodLost {
			t.Errorf("stored %s/%s, want Failed/PodLost", stored.Status.Phase, stored.Status.Reason)
		}
		if stored.Status.StartedAt == nil || !stored.Status.StartedAt.Equal(&started) {
			t.Errorf("stored startedAt %v, want %v", stored.Status.StartedAt, started)
		}
		if got := metricstest.RunnersTotal(ns, env, metrics.OutcomeFailed); got != 1 {
			t.Errorf("failed counted %v times, want 1", got)
		}
		if got := drainEvents(rec); len(got) != 1 || !strings.Contains(got[0], "PodLost runner pod order-a was deleted before it finished") {
			t.Errorf("events: %q", got)
		}
		if got := metricstest.SpawnCount(ns, env); got != 1 {
			t.Errorf("spawn observed %d times, want 1", got)
		}
	})
}

// A pod first seen with its runner terminated after the delete request ends
// its runner PodLost with its start time, but its spawn is not observed: no
// pass saw it running, and the normal path would not observe it either.
func TestDeletedPodFirstSeenFinishedObservesNoSpawn(t *testing.T) {
	const ns, env = "deleted-pod-first-seen-done", deletedPodEnv
	ctx := context.Background()
	started := metav1.NewTime(time.Now().Truncate(time.Second))
	r, rec, cached := deletedPodRunner(t, ns, selfhostedv1alpha1.RunnerPending, started)
	pod := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: deletedPodOrder}, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Phase = corev1.PodSucceeded
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		FinishedAt: metav1.NewTime(pod.DeletionTimestamp.Add(time.Second))}}
	if err := r.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcile(ctx, cached); err != nil {
		t.Fatal(err)
	}
	stored := &selfhostedv1alpha1.ClaudeRunner{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(cached), stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Phase != selfhostedv1alpha1.RunnerFailed || stored.Status.Reason != selfhostedv1alpha1.ReasonPodLost {
		t.Errorf("stored %s/%s, want Failed/PodLost", stored.Status.Phase, stored.Status.Reason)
	}
	if stored.Status.StartedAt == nil || !stored.Status.StartedAt.Equal(&started) {
		t.Errorf("stored startedAt %v, want %v", stored.Status.StartedAt, started)
	}
	if got := metricstest.RunnersTotal(ns, env, metrics.OutcomeFailed); got != 1 {
		t.Errorf("failed counted %v times, want 1", got)
	}
	if got := drainEvents(rec); len(got) != 1 || !strings.Contains(got[0], "PodLost runner pod order-a was deleted before it finished") {
		t.Errorf("events: %q", got)
	}
	if got := metricstest.SpawnCount(ns, env); got != 0 {
		t.Errorf("spawn observed %d times for a runner never seen running, want 0", got)
	}
}

// A refusal runner's pod has no session to cut: deleted before it finished,
// it still ends its runner Unauthorized once it has finished, as before the
// PodLost rule.
func TestDeletedRefusalPodEndsUnauthorized(t *testing.T) {
	const ns, env, order = "deleted-refusal-pod", deletedPodEnv, deletedPodOrder
	ctx := context.Background()
	r, rec, runner := deletedPodRunner(t, ns, selfhostedv1alpha1.RunnerPending, metav1.NewTime(time.Now().Truncate(time.Second)))
	runner.Spec.Refused = true
	if err := r.Update(ctx, runner); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcile(ctx, runner); err != nil {
		t.Fatal(err)
	}
	if runner.Status.Phase != selfhostedv1alpha1.RunnerRunning {
		t.Fatalf("phase %s/%s while the refusal pod runs, want Running", runner.Status.Phase, runner.Status.Reason)
	}

	// Its runner exits 0 on SIGTERM.
	pod := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: order}, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Phase = corev1.PodSucceeded
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		FinishedAt: metav1.NewTime(pod.DeletionTimestamp.Add(time.Second))}}
	if err := r.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcile(ctx, runner); err != nil {
		t.Fatal(err)
	}
	stored := &selfhostedv1alpha1.ClaudeRunner{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(runner), stored); err != nil {
		t.Fatal(err)
	}
	if stored.Status.Phase != selfhostedv1alpha1.RunnerFailed || stored.Status.Reason != selfhostedv1alpha1.ReasonUnauthorized {
		t.Errorf("stored %s/%s, want Failed/Unauthorized", stored.Status.Phase, stored.Status.Reason)
	}
	for outcome, want := range map[string]float64{metrics.OutcomeFailed: 1, metrics.OutcomeUnauthorized: 1} {
		if got := metricstest.RunnersTotal(ns, env, outcome); got != want {
			t.Errorf("%s counted %v times, want %v", outcome, got, want)
		}
	}
	if got := drainEvents(rec); len(got) != 1 || !strings.HasPrefix(got[0], corev1.EventTypeWarning+" "+selfhostedv1alpha1.ReasonUnauthorized+" ") {
		t.Errorf("events: %q, want one Warning Unauthorized", got)
	}
}

func TestLostReason(t *testing.T) {
	if got := lostReason(selfhostedv1alpha1.ReasonSpawnTimeout); got != selfhostedv1alpha1.ReasonSpawnTimeout {
		t.Fatalf("a timed-out runner whose pod is gone must stay SpawnTimeout, got %s", got)
	}
	for _, current := range []string{"", selfhostedv1alpha1.ReasonPodPending, selfhostedv1alpha1.ReasonPodRunning} {
		if got := lostReason(current); got != selfhostedv1alpha1.ReasonPodLost {
			t.Fatalf("lostReason(%q) = %s, want PodLost", current, got)
		}
	}
}

func TestSpawnDuration(t *testing.T) {
	created := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	runner := &selfhostedv1alpha1.ClaudeRunner{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(created)}}
	now := created.Add(time.Minute)
	started := metav1.NewTime(created.Add(7 * time.Second))
	if got := spawnDuration(runner, &corev1.Pod{Status: corev1.PodStatus{StartTime: &started}}, now); got != 7*time.Second {
		t.Fatalf("with a pod start time: got %s, want 7s", got)
	}
	if got := spawnDuration(runner, &corev1.Pod{}, now); got != time.Minute {
		t.Fatalf("without a pod start time: got %s, want 1m", got)
	}
}

// The spawn of a runner seen running for the first time is observed only once
// the status that records Running is stored: a pass whose update is refused,
// with a conflict or another error, observes nothing, and the pass after it
// observes the spawn once, from the pod's start time.
func TestSpawnObservedOnlyOnceRunningIsStored(t *testing.T) {
	const env, order = deletedPodEnv, deletedPodOrder
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := selfhostedv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	started := metav1.NewTime(time.Now().Truncate(time.Second))
	const spawn = 7 * time.Second
	for _, tc := range []struct {
		name, ns string
		refusal  func(name string) error
		returned bool // whether Reconcile returns the refusal
	}{
		{"a conflict", "spawn-stored-conflict", func(name string) error {
			return apierrors.NewConflict(schema.GroupResource{Resource: "clauderunners"}, name, errors.New("injected"))
		}, false},
		{"another error", "spawn-stored-unavailable", func(string) error {
			return apierrors.NewServiceUnavailable("injected")
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := tc.ns
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: order, Namespace: ns},
				Status: corev1.PodStatus{Phase: corev1.PodRunning, StartTime: &started, ContainerStatuses: []corev1.ContainerStatus{{
					Name: builders.RunnerContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
			runner := &selfhostedv1alpha1.ClaudeRunner{ObjectMeta: metav1.ObjectMeta{Name: order, Namespace: ns,
				CreationTimestamp: metav1.NewTime(started.Add(-spawn)), Finalizers: []string{selfhostedv1alpha1.RunnerFinalizer}},
				Spec:   selfhostedv1alpha1.ClaudeRunnerSpec{EnvironmentRef: selfhostedv1alpha1.LocalObjectRef{Name: env}},
				Status: selfhostedv1alpha1.ClaudeRunnerStatus{Phase: selfhostedv1alpha1.RunnerPending, PodName: order}}
			refusals := 1
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&selfhostedv1alpha1.ClaudeRunner{}).WithObjects(
				&selfhostedv1alpha1.ClaudeEnvironment{ObjectMeta: metav1.ObjectMeta{Name: env, Namespace: ns},
					Spec: selfhostedv1alpha1.ClaudeEnvironmentSpec{OnDemand: &selfhostedv1alpha1.OnDemandSpec{}}},
				pod, runner).WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if _, ok := obj.(*selfhostedv1alpha1.ClaudeRunner); ok && refusals > 0 {
						refusals--
						return tc.refusal(obj.GetName())
					}
					return c.SubResource(sub).Update(ctx, obj, opts...)
				},
			}).Build()
			r := &ClaudeRunnerReconciler{Client: c, Reader: c, Scheme: scheme, Recorder: record.NewFakeRecorder(10)}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(runner)}
			phase := func() selfhostedv1alpha1.RunnerPhase {
				got := &selfhostedv1alpha1.ClaudeRunner{}
				if err := c.Get(ctx, req.NamespacedName, got); err != nil {
					t.Fatal(err)
				}
				return got.Status.Phase
			}

			for i, want := range []struct {
				phase selfhostedv1alpha1.RunnerPhase
				spawn uint64
			}{
				{selfhostedv1alpha1.RunnerPending, 0}, // the update that records Running is refused
				{selfhostedv1alpha1.RunnerRunning, 1},
				{selfhostedv1alpha1.RunnerRunning, 1},
			} {
				_, err := r.Reconcile(ctx, req)
				if i == 0 && tc.returned {
					if !apierrors.IsServiceUnavailable(err) {
						t.Fatalf("pass 1: Reconcile = %v, want the refused update", err)
					}
				} else if err != nil {
					t.Fatalf("pass %d: %v", i+1, err)
				}
				if got := phase(); got != want.phase {
					t.Errorf("pass %d: stored phase %s, want %s", i+1, got, want.phase)
				}
				if got := metricstest.SpawnCount(ns, env); got != want.spawn {
					t.Errorf("pass %d: spawn observed %d times, want %d", i+1, got, want.spawn)
				}
			}
			if got := metricstest.SpawnSum(ns, env); got != spawn.Seconds() {
				t.Errorf("spawn observed as %vs, want %vs from creation to the pod's start", got, spawn.Seconds())
			}
		})
	}
}
