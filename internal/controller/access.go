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
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/authz"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/metrics"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/redact"
)

// confirmRefusal reports whether env refuses account, from uncached reads of
// the list and, before a refusal, of the environment. Audit mode refuses
// nobody. The cached environment can lag behind a change of
// spec.authorization, so a refusal is confirmed against the environment as
// the API server has it: nothing is stopped over a list the environment no
// longer names. A list or an environment that cannot be read is an error,
// never a verdict, and a sharedReadError.
func confirmRefusal(ctx context.Context, reader client.Reader, env *selfhostedv1alpha1.ClaudeEnvironment,
	account string) (d authz.Decision, refused bool, err error) {
	if !authz.Enforced(env) {
		return authz.Decision{Allowed: true}, false, nil
	}
	if d, err = authz.Check(ctx, reader, env, account); err != nil {
		return d, false, sharedReadError{fmt.Errorf("read the access list: %w", err)}
	}
	if d.Allowed {
		return d, false, nil
	}
	fresh := &selfhostedv1alpha1.ClaudeEnvironment{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(env), fresh); err != nil {
		return d, false, sharedReadError{fmt.Errorf("confirm the environment before refusing: %w", err)}
	}
	if !authz.Enforced(fresh) {
		return authz.Decision{Allowed: true}, false, nil
	}
	if d, err = authz.Check(ctx, reader, fresh, account); err != nil {
		return d, false, sharedReadError{fmt.Errorf("read the access list: %w", err)}
	}
	return d, !d.Allowed, nil
}

// sharedReadError is a failed read of what every lock of an environment
// shares, the environment or its access list: every other lock would fail on
// the same read, so the lock pass ends at once.
type sharedReadError struct{ err error }

func (e sharedReadError) Error() string { return e.err.Error() }
func (e sharedReadError) Unwrap() error { return e.err }

// isSharedRead reports whether err is, or wraps, a sharedReadError.
func isSharedRead(err error) bool {
	var s sharedReadError
	return errors.As(err, &s)
}

// lockOf returns the lock of pod, or nil: the one named after its UID whose
// spec.podName is its name. Any other lock is ignored, whatever its labels say.
func lockOf(ctx context.Context, r client.Reader, pod *corev1.Pod) (*selfhostedv1alpha1.ClaudeRunnerLock, error) {
	lock := &selfhostedv1alpha1.ClaudeRunnerLock{}
	err := r.Get(ctx, types.NamespacedName{Name: string(pod.UID), Namespace: pod.Namespace}, lock)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the runner lock: %w", err)
	}
	if lock.Spec.PodName != pod.Name {
		return nil, nil
	}
	return lock, nil
}

// checkStandby acts on the access check of a standby runner's pod, for an
// environment with an access list. A standby runner has no account of its
// own: the check in its pod decides on each session and records the verdict
// in the pod's lock.
//
// While the pod runs, a pod that does not run the check is stopped in Enforce
// mode, and so is a pod without a lock whose check runs in Audit mode: it is
// idle or serves a session Audit mode started without a record. The account
// of a lock that records a started session goes through checkAccess. A lock
// that records a refusal is left alone: the runner in the pod reports the
// refusal to the session first. Once the pod has finished, a
// refusal lock ends the runner Failed/Unauthorized and the pod is kept, and in
// Audit mode an account the list would refuse is reported. stopped is true when
// the caller returns res and err.
func (r *ClaudeRunnerReconciler) checkStandby(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment,
	runner *selfhostedv1alpha1.ClaudeRunner, pod *corev1.Pod, ph phaseResult) (res ctrl.Result, stopped bool, err error) {
	// Uncached: a lock the cache has not seen yet must not let a refused
	// runner end as Succeeded.
	lock, err := lockOf(ctx, r.Reader, pod)
	if err != nil {
		return ctrl.Result{}, true, err
	}
	if !ph.Phase.IsTerminal() {
		if pod.Labels[selfhostedv1alpha1.LabelAccessCheck] != selfhostedv1alpha1.LabelAccessCheckValue {
			return r.stopStandby(ctx, env, runner,
				"Stopping a standby runner whose pod does not run the access check",
				"this standby runner's pod does not run the access check, because it started before the access list applied; it was stopped so that it serves no session unchecked")
		}
		if lock == nil && builders.RunsAccessCheckInAuditMode(pod) {
			return r.stopStandby(ctx, env, runner,
				"Stopping a standby runner whose pod runs the access check in Audit mode",
				"this standby runner's pod runs the access check in Audit mode, because it started before the environment enforced its access list; it was stopped so that it serves no session without a record")
		}
		if lock != nil && !lock.Spec.Refused {
			return r.checkAccess(ctx, env, runner, lock.Spec.AccountID)
		}
		return ctrl.Result{}, false, nil
	}
	if lock == nil {
		return ctrl.Result{}, false, nil
	}
	if lock.Spec.Refused {
		runner.Status.FinishedAt = ph.FinishedAt
		msg := refusalLockMessage(lock)
		if ph.Phase == selfhostedv1alpha1.RunnerFailed {
			msg += "; the runner pod failed (" + ph.Message + "), so the session may not show the refusal"
		}
		res, err = r.conclude(ctx, runner, selfhostedv1alpha1.ReasonUnauthorized, msg, metrics.OutcomeUnauthorized, false)
		return res, true, err
	}
	r.auditLock(ctx, env, runner, lock)
	return ctrl.Result{}, false, nil
}

// stopStandby stops, in Enforce mode, a standby runner whose pod the access
// list does not govern, logging logMsg and ending the runner with msg: its pod
// does not run the check, or runs it in Audit mode without a lock. The
// environment is read uncached first, and nothing is stopped unless it still
// enforces an access list.
func (r *ClaudeRunnerReconciler) stopStandby(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment,
	runner *selfhostedv1alpha1.ClaudeRunner, logMsg, msg string) (res ctrl.Result, stopped bool, err error) {
	if !authz.Enforced(env) {
		return ctrl.Result{}, false, nil
	}
	fresh := &selfhostedv1alpha1.ClaudeEnvironment{}
	if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(env), fresh); err != nil {
		return ctrl.Result{}, true, fmt.Errorf("confirm the environment before stopping: %w", err)
	}
	if !authz.Enforced(fresh) {
		return ctrl.Result{}, false, nil
	}
	logf.FromContext(ctx).Info(logMsg)
	res, err = r.conclude(ctx, runner, selfhostedv1alpha1.ReasonUnauthorized, msg, metrics.OutcomeUnauthorized, true)
	return res, true, err
}

// prewarmedBeforeListReason is why the list refuses a runner that
// prewarmedBeforeList reports.
const prewarmedBeforeListReason = "this pre-warmed runner was requested before the access list applied, so its pod does not run the access check"

// prewarmedBeforeList reports whether the hook wrote runner for a pre-warm
// request while its environment had no access list: no session and no
// account, like a standby runner, but not marked as one, so its pod does not
// run the access check and would serve whoever dispatches next. An agent
// session has no account either, but it has a session.
func prewarmedBeforeList(runner *selfhostedv1alpha1.ClaudeRunner) bool {
	s := runner.Spec
	return !s.Standby && !s.Refused && s.SessionID == "" && s.SessionUUID == "" && s.AccountID == ""
}

// refusalLockMessage says which session the access check refused, and for
// which account. Both are IDs; an agent session has no account.
func refusalLockMessage(lock *selfhostedv1alpha1.ClaudeRunnerLock) string {
	account := lock.Spec.AccountID
	if account == "" {
		account = "none (the session has no user account ID)"
	}
	return fmt.Sprintf("the access check refused session %s (account %s) on this self-hosted environment; the runner reported the refusal to the session", sessionOf(lock), account)
}

// auditLock reports, in Audit mode, a finished standby runner whose lock
// names an account the list would refuse. Like auditAccess it never holds a
// runner back, and it runs on the pass that records the runner's end, so a
// runner is reported once unless that pass is repeated.
func (r *ClaudeRunnerReconciler) auditLock(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment,
	runner *selfhostedv1alpha1.ClaudeRunner, lock *selfhostedv1alpha1.ClaudeRunnerLock) {
	if authz.Enforced(env) {
		return
	}
	log := logf.FromContext(ctx).WithValues("accountID", redact.String(lock.Spec.AccountID))
	d, err := authz.Check(ctx, r.Reader, env, lock.Spec.AccountID)
	switch {
	case err != nil:
		log.Error(err, "Failed to read the access list, audit mode reports nothing for the standby runner")
	case !d.Allowed:
		log.Info("Access list would have refused the standby runner's session, audit mode let it run")
		r.Recorder.Event(runner, corev1.EventTypeWarning, selfhostedv1alpha1.ReasonUnauthorizedAudit, d.Message)
	}
}

// podFinished reports whether the runner's pod has finished. A pod that is
// not found counts as not finished, so a stopped runner's pod is still
// deleted; any other read error is returned, and nothing is decided on it.
func (r *ClaudeRunnerReconciler) podFinished(ctx context.Context, runner *selfhostedv1alpha1.ClaudeRunner) (bool, error) {
	pod := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(runner), pod); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return derivePhase(pod, r.now()).Phase.IsTerminal(), nil
}

// runnerOfLock maps a lock to the runner its pod belongs to: a runner's pod
// carries the runner's name. Which lock counts is decided in the reconcile.
func runnerOfLock(_ context.Context, obj client.Object) []reconcile.Request {
	lock, ok := obj.(*selfhostedv1alpha1.ClaudeRunnerLock)
	if !ok || lock.Spec.PodName == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: lock.Spec.PodName, Namespace: lock.Namespace}}}
}
