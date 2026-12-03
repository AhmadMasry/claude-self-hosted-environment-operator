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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/authz"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/metrics"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/redact"
)

// runnerGone reports whether the runner that wrote lock has exited, from the
// runner container's times, never from its state alone. Both times come from
// the node's clock with one-second precision. The runner is gone when:
//   - it runs and was started after lock.Spec.CheckedAt, or its previous run
//     (the last termination state) finished at or after it: a runner
//     restarted within the lock's second, which the check in the pod already
//     tells apart by the runner's start ticks;
//   - it is terminated, and finished at or after it;
//   - it waits, and its last run finished at or after it.
//
// A run that finished before the lock was written does not count, such as the
// back-off of a runner that failed at start and has since taken a session. A
// missing time counts as not gone: that only delays the replacement to the
// next status update, while the check in the pod still holds it to one
// account, whereas a wrong "gone" would interrupt a listed person's session.
// The previous-run rule is wrong only for a lock written in the very second in
// which the previous run ended, which needs the runner to restart, register,
// take a session, clone and reach the check within that second, or when the
// node's clock steps backwards between that end and the lock's write (an NTP
// step, a VM resume): the pod is then replaced while the runner that wrote the
// lock serves it. A clock set back after the lock was written hides a restart
// from both rules instead; the check in the pod notices that and answers by the
// times, so it does not hold sessions for a replacement that does not come.
func runnerGone(pod *corev1.Pod, lock *selfhostedv1alpha1.ClaudeRunnerLock) bool {
	checkedAt := lock.Spec.CheckedAt.Time
	endedSince := func(t *corev1.ContainerStateTerminated) bool {
		return t != nil && !t.FinishedAt.IsZero() && !t.FinishedAt.Time.Before(checkedAt)
	}
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.Name != builders.RunnerContainerName {
			continue
		}
		switch {
		case cs.State.Running != nil:
			return cs.State.Running.StartedAt.After(checkedAt) || endedSince(cs.LastTerminationState.Terminated)
		case cs.State.Terminated != nil:
			return endedSince(cs.State.Terminated)
		default:
			return endedSince(cs.LastTerminationState.Terminated)
		}
	}
	return false
}

// runnerStoppable reports whether the runner container of pod would act on a
// SIGTERM now, from its status: it runs and is ready, or it waits, so no
// process runs. The runner is the first process of its container and installs
// its SIGTERM handler when it registers, the moment its /healthz starts to
// answer; the kernel drops a signal sent to a first process before that, and
// a runner restarted after an exit would then stay registered, and could take
// a queued session, for the pod's whole termination grace period. Readiness,
// from the /healthz probe, says that the handler exists. A container that is
// terminated now is about to be restarted by the kubelet, or held back, and
// the next status update decides.
func runnerStoppable(pod *corev1.Pod) bool {
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.Name != builders.RunnerContainerName {
			continue
		}
		switch {
		case cs.State.Running != nil:
			return cs.Ready
		case cs.State.Waiting != nil:
			return true
		default:
			return false
		}
	}
	return false
}

// reconcileLocks removes the environment's orphan locks and, on a fixed fleet,
// deletes the pods the spec's table names.
//
// A lock belongs to a pod only when its name is the pod's UID and its
// spec.podName is the pod's name; the environment label only finds it. Without
// an access list every lock that carries the label is removed and no pod is
// deleted. On a fixed fleet that runs the access check, a pod whose runner has
// exited since its lock was written is replaced, and a pod whose lock records
// a started session for an account the list now refuses is deleted. A pod with
// a refusal lock is left until its runner exits: the runner reports the
// refusal to the session first. A pod a ClaudeRunner controls is left to the
// ClaudeRunner controller, and its lock is kept while the pod lives.
//
// A failure that concerns one lock or its pod does not hold back the others:
// the pass goes on and returns every such failure, so it is retried. A failed
// read of what all locks share (see sharedReadError) ends the pass at once.
func (r *ClaudeEnvironmentReconciler) reconcileLocks(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment) error {
	locks := &selfhostedv1alpha1.ClaudeRunnerLockList{}
	if err := r.List(ctx, locks, client.InNamespace(env.Namespace),
		client.MatchingLabels{selfhostedv1alpha1.LabelEnvironment: env.Name}); err != nil {
		return fmt.Errorf("list runner locks: %w", err)
	}
	if len(locks.Items) == 0 {
		return nil
	}
	if env.Spec.Authorization == nil {
		return r.removeUnlistedLocks(ctx, env, locks.Items)
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(env.Namespace), client.MatchingLabels(builders.RunnerSelectorLabels(env))); err != nil {
		return fmt.Errorf("list runner pods: %w", err)
	}
	byUID := make(map[types.UID]*corev1.Pod, len(pods.Items))
	for i := range pods.Items {
		byUID[pods.Items[i].UID] = &pods.Items[i]
	}
	fleet := env.Spec.Fixed != nil && builders.RunsAccessCheck(env)
	var errs []error
	for i := range locks.Items {
		lock := &locks.Items[i]
		pod := byUID[types.UID(lock.Name)]
		var err error
		switch {
		case pod == nil || pod.Name != lock.Spec.PodName:
			err = r.removeOrphanLock(ctx, lock)
		case fleet && pod.DeletionTimestamp.IsZero() && !controlledByRunner(pod):
			err = r.actOnFleetLock(ctx, env, pod, lock)
		}
		if err == nil {
			continue
		}
		errs = append(errs, err)
		if isSharedRead(err) {
			break
		}
	}
	return errors.Join(errs...)
}

// removeUnlistedLocks removes the locks an environment without an access list
// still carries, once the API server confirms the list is gone: the cached
// environment can lag behind a list that was added back.
func (r *ClaudeEnvironmentReconciler) removeUnlistedLocks(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment,
	locks []selfhostedv1alpha1.ClaudeRunnerLock) error {
	fresh := &selfhostedv1alpha1.ClaudeEnvironment{}
	if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(env), fresh); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("confirm the environment before removing runner locks: %w", err)
	}
	if fresh.Spec.Authorization != nil {
		return nil
	}
	var errs []error
	for i := range locks {
		if err := r.deleteLock(ctx, &locks[i], lockListRemoved); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// removeOrphanLock removes a lock that matches no runner pod of the
// environment in the cache, once an uncached read shows that the pod it names
// does not exist or has another UID. A lock whose pod exists with the lock's
// name as UID is some live pod's lock and is kept.
func (r *ClaudeEnvironmentReconciler) removeOrphanLock(ctx context.Context, lock *selfhostedv1alpha1.ClaudeRunnerLock) error {
	pod := &corev1.Pod{}
	err := r.Reader.Get(ctx, types.NamespacedName{Name: lock.Spec.PodName, Namespace: lock.Namespace}, pod)
	switch {
	case err == nil && string(pod.UID) == lock.Name:
		return nil
	case err != nil && !apierrors.IsNotFound(err):
		return fmt.Errorf("confirm the pod of a runner lock: %w", err)
	}
	return r.deleteLock(ctx, lock, lockOrphaned)
}

// lockRemoval is why a lock is removed; its value is the log message.
type lockRemoval string

const (
	lockOrphaned    lockRemoval = "Removed a runner lock that matches no runner pod of the environment"
	lockListRemoved lockRemoval = "Removed a runner lock of an environment whose access list was removed"
)

// deleteLock deletes lock and logs why. A lock that is already gone is not
// logged.
func (r *ClaudeEnvironmentReconciler) deleteLock(ctx context.Context, lock *selfhostedv1alpha1.ClaudeRunnerLock, why lockRemoval) error {
	err := r.Delete(ctx, lock, client.Preconditions{UID: &lock.UID})
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("delete a runner lock: %w", err)
	}
	logf.FromContext(ctx).Info(string(why), "lock", lock.Name, "pod", lock.Spec.PodName)
	return nil
}

// actOnFleetLock replaces a fleet pod whose runner has exited since its lock
// was written, once the restarted runner can be stopped (see runnerStoppable),
// and deletes one whose lock records a started session for an account the
// list refuses now. Until the restarted runner can be stopped nothing is done:
// its readiness change is a container-status change, which reconciles the
// environment again. Nothing here comes from the cache but the pod and its
// lock (see confirmRefusal); the report is made only by the pass whose delete
// succeeded.
func (r *ClaudeEnvironmentReconciler) actOnFleetLock(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment,
	pod *corev1.Pod, lock *selfhostedv1alpha1.ClaudeRunnerLock) error {
	log := logf.FromContext(ctx).WithValues("pod", pod.Name, "accountID", redact.String(lock.Spec.AccountID))
	if runnerGone(pod, lock) {
		if !runnerStoppable(pod) {
			return nil
		}
		rep, err := r.replacementReport(ctx, env, pod, lock)
		if err != nil {
			return err
		}
		deleted, err := r.deleteRunnerPod(ctx, pod)
		if err != nil || !deleted {
			return err
		}
		log.Info("Replaced a runner pod whose runner has exited")
		r.send(env, rep)
		return nil
	}
	if lock.Spec.Refused {
		return nil
	}
	d, refused, err := confirmRefusal(ctx, r.Reader, env, lock.Spec.AccountID)
	if err != nil || !refused {
		return err
	}
	deleted, err := r.deleteRunnerPod(ctx, pod)
	if err != nil || !deleted {
		return err
	}
	log.Info("Deleted a runner pod whose account the access list refuses")
	r.send(env, podReport{reason: selfhostedv1alpha1.ReasonUnauthorized, count: true,
		message: fmt.Sprintf("deleted runner pod %s, which served session %s: %s", pod.Name, sessionOf(lock), d.Message)})
	return nil
}

// podReport is the event, and whether the unauthorized count goes with it,
// for a fleet pod the operator deletes. An empty reason reports nothing.
type podReport struct {
	reason, message string
	count           bool
}

// replacementReport says how the replacement of a pod whose runner has exited
// is reported: Unauthorized and counted when its lock is a refusal or its
// account is refused now, UnauthorizedAudit when Audit mode let an account the
// list does not allow run, and not at all for a listed account. In Audit mode
// a list that cannot be read is logged and the pod is replaced unreported, as
// audit reporting never holds anything back.
func (r *ClaudeEnvironmentReconciler) replacementReport(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment,
	pod *corev1.Pod, lock *selfhostedv1alpha1.ClaudeRunnerLock) (podReport, error) {
	if lock.Spec.Refused {
		return podReport{reason: selfhostedv1alpha1.ReasonUnauthorized, count: true,
			message: fmt.Sprintf("replaced runner pod %s: %s", pod.Name, refusalLockMessage(lock))}, nil
	}
	if authz.Enforced(env) {
		d, refused, err := confirmRefusal(ctx, r.Reader, env, lock.Spec.AccountID)
		if err != nil || !refused {
			return podReport{}, err
		}
		return podReport{reason: selfhostedv1alpha1.ReasonUnauthorized, count: true,
			message: fmt.Sprintf("replaced runner pod %s, which served session %s: %s", pod.Name, sessionOf(lock), d.Message)}, nil
	}
	d, err := authz.Check(ctx, r.Reader, env, lock.Spec.AccountID)
	if err != nil {
		logf.FromContext(ctx).Error(err, "Failed to read the access list, audit mode reports nothing for the replaced runner pod", "pod", pod.Name)
		return podReport{}, nil
	}
	if d.Allowed {
		return podReport{}, nil
	}
	return podReport{reason: selfhostedv1alpha1.ReasonUnauthorizedAudit,
		message: fmt.Sprintf("runner pod %s served session %s, which the access list would have refused; audit mode let it run: %s",
			pod.Name, sessionOf(lock), d.Message)}, nil
}

// send makes rep's event on the environment and its count.
func (r *ClaudeEnvironmentReconciler) send(env *selfhostedv1alpha1.ClaudeEnvironment, rep podReport) {
	if rep.reason == "" {
		return
	}
	r.Recorder.Event(env, corev1.EventTypeWarning, rep.reason, rep.message)
	if rep.count {
		metrics.CountRunner(env.Namespace, env.Name, metrics.OutcomeUnauthorized)
	}
}

// deleteRunnerPod deletes pod as the cache has it. The UID precondition keeps
// a pod recreated under the same name from being deleted; the resourceVersion
// precondition keeps a pass that has not seen an earlier delete yet from
// deleting, and reporting, the same pod twice. deleted is false when the pod
// is already gone; a pod that changed is an error, so the pass is retried.
func (r *ClaudeEnvironmentReconciler) deleteRunnerPod(ctx context.Context, pod *corev1.Pod) (deleted bool, err error) {
	err = r.Delete(ctx, pod, client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion})
	switch {
	case err == nil:
		return true, nil
	case apierrors.IsNotFound(err):
		return false, nil
	default:
		return false, fmt.Errorf("delete runner pod %s: %w", pod.Name, err)
	}
}

// sessionOf names the first session a lock records, or "unknown" when it
// records none.
func sessionOf(lock *selfhostedv1alpha1.ClaudeRunnerLock) string {
	if lock.Spec.SessionID == "" {
		return "unknown"
	}
	return lock.Spec.SessionID
}

// environmentOfLock maps a lock to the environment its label names. Which
// lock counts is decided in the reconcile.
func environmentOfLock(_ context.Context, obj client.Object) []reconcile.Request {
	name := obj.GetLabels()[selfhostedv1alpha1.LabelEnvironment]
	if name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: name, Namespace: obj.GetNamespace()}}}
}
