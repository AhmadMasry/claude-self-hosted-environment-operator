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
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/authz"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/metrics"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/redact"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/telemetry"
)

const (
	defaultRunnerTTL    = 300 * time.Second
	podDeletionPollWait = 2 * time.Second
	workOrderPollWait   = 2 * time.Second
)

// ClaudeRunnerReconciler turns one ClaudeRunner into one single-session pod.
type ClaudeRunnerReconciler struct {
	client.Client
	// Reader is an uncached reader for decisions a lagging informer must not
	// make: whether the environment or the work-order Secret exists, whether
	// the pod is gone and whether the access list allows the account.
	Reader   client.Reader
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// HookImage is the operator's own image. The init container of a refusal
	// pod copies the binary that reports the refusal from it.
	HookImage string
	// Clock is the time source; nil means time.Now.
	Clock Clock
	// AccessCheck adds the access check to a standby runner's pod; nil means
	// builders.WithAccessCheck.
	AccessCheck func(*metav1.ObjectMeta, *corev1.PodSpec, *selfhostedv1alpha1.ClaudeEnvironment, string) error

	mu sync.RWMutex // guards HookImage after construction
}

func (r *ClaudeRunnerReconciler) now() time.Time { return tick(r.Clock) }

func (r *ClaudeRunnerReconciler) withAccessCheck(objMeta *metav1.ObjectMeta, spec *corev1.PodSpec,
	env *selfhostedv1alpha1.ClaudeEnvironment, hookImage string) error {
	if r.AccessCheck != nil {
		return r.AccessCheck(objMeta, spec, env, hookImage)
	}
	return builders.WithAccessCheck(objMeta, spec, env, hookImage)
}

// SetHookImage replaces the hook image at runtime; tests use it.
func (r *ClaudeRunnerReconciler) SetHookImage(image string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.HookImage = image
}

func (r *ClaudeRunnerReconciler) hookImage() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.HookImage
}

// refusalFallback is the reason a refusal pod reports when the access list no
// longer refuses the account the hook refused. The hook's decision stands for
// this work order; a new message is checked again.
const refusalFallback = "this session's account was not on this self-hosted environment's access list when the session was requested; send a new message to try again"

// +kubebuilder:rbac:groups=claude.cloudeng.ps,resources=clauderunners,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=claude.cloudeng.ps,resources=clauderunners/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=claude.cloudeng.ps,resources=clauderunners/finalizers,verbs=update
// +kubebuilder:rbac:groups=claude.cloudeng.ps,resources=claudeenvironments,verbs=get;list;watch
// +kubebuilder:rbac:groups=claude.cloudeng.ps,resources=clauderunnerlocks,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile drives one ClaudeRunner: finalizer, access check, pod, phase, spawn timeout, TTL.
func (r *ClaudeRunnerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	runner := &selfhostedv1alpha1.ClaudeRunner{}
	if err := r.Get(ctx, req.NamespacedName, runner); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !runner.Status.Phase.IsTerminal() {
		ctx = telemetry.ContextWithTraceparent(ctx, runner.Annotations[selfhostedv1alpha1.AnnotationTraceparent])
	}
	log := logf.FromContext(ctx).WithValues("orderID", runner.Spec.OrderID, "sessionID", runner.Spec.SessionID)
	ctx = logf.IntoContext(ctx, log)
	ctx, span := telemetry.StartSpan(ctx, "clauderunner.reconcile",
		attribute.String("k8s.namespace.name", req.Namespace), attribute.String("order_id", runner.Spec.OrderID))
	defer span.End()
	if !runner.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, runner)
	}
	if !controllerutil.ContainsFinalizer(runner, selfhostedv1alpha1.RunnerFinalizer) {
		controllerutil.AddFinalizer(runner, selfhostedv1alpha1.RunnerFinalizer)
		if err := r.Update(ctx, runner); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil // one mutation per pass
	}

	before := runner.Status.DeepCopy()
	res, err := r.reconcile(ctx, runner)
	runner.Status.ObservedGeneration = runner.Generation
	if before.Phase != runner.Status.Phase {
		log.Info("Runner phase changed", "from", before.Phase, "to", runner.Status.Phase)
	}
	if !equality.Semantic.DeepEqual(before, &runner.Status) {
		if uerr := r.Status().Update(ctx, runner); uerr != nil {
			if apierrors.IsConflict(uerr) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, client.IgnoreNotFound(uerr)
		}
		if before.Phase != selfhostedv1alpha1.RunnerRunning && runner.Status.Phase == selfhostedv1alpha1.RunnerRunning {
			// Only the RunnerRunning case of reconcile records Running. The spawn
			// is observed once that is stored, so a pass whose update is refused
			// observes nothing and the next pass observes it once. The pass
			// recorded the pod's start time in status.startedAt.
			started := &corev1.Pod{Status: corev1.PodStatus{StartTime: runner.Status.StartedAt}}
			metrics.ObserveSpawn(runner.Namespace, runner.Spec.EnvironmentRef.Name, spawnDuration(runner, started, r.now()))
		}
	}
	return res, err
}

func (r *ClaudeRunnerReconciler) reconcile(ctx context.Context, runner *selfhostedv1alpha1.ClaudeRunner) (ctrl.Result, error) {
	if runner.Status.Phase.IsTerminal() {
		return r.reconcileTerminal(ctx, runner)
	}

	env, err := r.environment(ctx, runner)
	if err != nil {
		if apierrors.IsNotFound(err) {
			r.fail(runner, selfhostedv1alpha1.ReasonEnvironmentMissing, fmt.Sprintf("ClaudeEnvironment %q not found", runner.Spec.EnvironmentRef.Name))
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	wasRunning := runner.Status.Phase == selfhostedv1alpha1.RunnerRunning
	hadPod := runner.Status.PodName != ""
	pod, res, err := r.podFor(ctx, env, runner)
	if pod == nil || err != nil {
		return res, err
	}
	ph := derivePhase(pod, r.now())
	if !runner.Spec.Refused && deletedBeforeFinished(pod) {
		// Someone else cut the session. A refusal pod has none: however it
		// ends, the branch for Spec.Refused below ends its runner
		// Unauthorized. A pod being deleted needs no access stop.
		return r.concludePodLost(ctx, runner, pod, ph, wasRunning)
	}
	if hadPod && !ph.Phase.IsTerminal() && !runner.Spec.Refused && !runner.Spec.Standby {
		// A session that is still running ends when its account leaves the
		// list. A pod that has already finished keeps its own outcome. A
		// standby runner has no account of its own: its pod checks the session.
		if res, stopped, aerr := r.checkAccess(ctx, env, runner, runner.Spec.AccountID); stopped || aerr != nil {
			return res, aerr
		}
	}
	runner.Status.PodName = runner.Name
	if ph.StartedAt != nil {
		runner.Status.StartedAt = ph.StartedAt
	}
	if runner.Spec.Standby && env.Spec.Authorization != nil {
		if res, stopped, aerr := r.checkStandby(ctx, env, runner, pod, ph); stopped || aerr != nil {
			return res, aerr
		}
	}
	if runner.Spec.Refused && ph.Phase.IsTerminal() {
		// The pod's whole job was to report the refusal. However it ended,
		// the runner is one the access list refused.
		runner.Status.FinishedAt = ph.FinishedAt
		msg := pod.Annotations[selfhostedv1alpha1.AnnotationRefusalMessage]
		if msg == "" {
			msg = refusalFallback
		}
		if ph.Phase == selfhostedv1alpha1.RunnerFailed {
			// The runner exits 0 once it has reported a failed session.
			msg += "; the refusal pod failed (" + ph.Message + "), so the session may not show this"
		}
		return r.conclude(ctx, runner, selfhostedv1alpha1.ReasonUnauthorized, msg, metrics.OutcomeUnauthorized, false)
	}
	if ph.Phase == selfhostedv1alpha1.RunnerFailed {
		runner.Status.FinishedAt = ph.FinishedAt
		r.fail(runner, ph.Reason, ph.Message)
		return r.expire(ctx, runner)
	}
	runner.Status.Phase, runner.Status.Reason, runner.Status.Message = ph.Phase, ph.Reason, ph.Message

	switch ph.Phase {
	case selfhostedv1alpha1.RunnerPending:
		deadline := runner.CreationTimestamp.Add(time.Duration(spawnSeconds(env)) * time.Second)
		now := r.now()
		if !now.After(deadline) {
			r.setReady(runner, metav1.ConditionFalse, ph.Reason, ph.Message)
			return ctrl.Result{RequeueAfter: deadline.Sub(now) + time.Second}, nil
		}
		msg := fmt.Sprintf("pod did not start within %d seconds (%s: %s)", spawnSeconds(env), ph.Reason, ph.Message)
		if runner.Spec.Refused {
			msg = "refusal " + msg + "; the refusal was not shown in the session"
		}
		logf.FromContext(ctx).Info("Runner spawn timed out", "pod", pod.Name)
		return r.conclude(ctx, runner, selfhostedv1alpha1.ReasonSpawnTimeout, msg, metrics.OutcomeSpawnTimeout, true)
	case selfhostedv1alpha1.RunnerRunning:
		// Reconcile observes the spawn once the status that records Running is stored.
		r.setReady(runner, metav1.ConditionTrue, ph.Reason, "")
		return ctrl.Result{}, nil
	default: // Succeeded; a failed pod went through fail above
		metrics.CountRunner(runner.Namespace, runner.Spec.EnvironmentRef.Name, metrics.OutcomeSucceeded)
		runner.Status.FinishedAt = ph.FinishedAt
		r.setReady(runner, metav1.ConditionFalse, ph.Reason, ph.Message)
		r.Recorder.Event(runner, corev1.EventTypeNormal, selfhostedv1alpha1.ReasonRunnerSucceeded, "runner finished: "+ph.Reason)
		return r.expire(ctx, runner)
	}
}

// reconcileTerminal deletes the pod of a terminal runner the controller
// stopped, which the pass that stopped it may have failed to delete, and
// expires the runner.
func (r *ClaudeRunnerReconciler) reconcileTerminal(ctx context.Context, runner *selfhostedv1alpha1.ClaudeRunner) (ctrl.Result, error) {
	stopped, err := r.stopped(ctx, runner)
	if err != nil {
		return ctrl.Result{}, err
	}
	if stopped {
		if _, err := r.deleteOwnPod(ctx, runner); err != nil {
			return ctrl.Result{}, err
		}
	}
	return r.expire(ctx, runner)
}

// stopped reports whether the controller stopped the terminal runner, so its
// pod is deleted rather than kept until the TTL. A pod read that fails is
// returned as err, and the caller deletes nothing.
func (r *ClaudeRunnerReconciler) stopped(ctx context.Context, runner *selfhostedv1alpha1.ClaudeRunner) (bool, error) {
	switch {
	case runner.Status.Reason == selfhostedv1alpha1.ReasonSpawnTimeout:
		return true, nil
	case runner.Status.Reason != selfhostedv1alpha1.ReasonUnauthorized || runner.Spec.Refused:
		// A refused runner's pod ended by itself and is kept until the TTL.
		return false, nil
	case runner.Spec.Standby:
		// A standby runner whose pod refused a session and then finished
		// keeps its pod, as a refused runner does.
		finished, err := r.podFinished(ctx, runner)
		return !finished, err
	}
	return true, nil
}

// podFor returns the runner's pod: the one recorded in its status, or a new
// one once the runner has passed the checks that come before a pod exists. A
// nil pod means the caller returns res and err: the runner is waiting, was
// failed, or the pass hit an error.
func (r *ClaudeRunnerReconciler) podFor(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment,
	runner *selfhostedv1alpha1.ClaudeRunner) (*corev1.Pod, ctrl.Result, error) {
	if runner.Status.PodName != "" {
		pod, err := r.existingPod(ctx, runner)
		if err == nil && pod == nil {
			// Never re-create: the pod carried a single-use work order.
			r.fail(runner, lostReason(runner.Status.Reason), fmt.Sprintf("runner pod %s disappeared before it finished", runner.Status.PodName))
		}
		return pod, ctrl.Result{}, err
	}
	if msg := ownerMismatch(runner, env); msg != "" {
		r.fail(runner, selfhostedv1alpha1.ReasonEnvironmentMismatch, msg)
		return nil, ctrl.Result{}, nil
	}
	// A refused runner is past the check: the hook refused its account, and
	// all its pod does is report that to the session. A standby runner has
	// no session or account yet: its pod runs the access check instead.
	checked := !runner.Spec.Refused && !runner.Spec.Standby
	if checked {
		if res, stopped, err := r.checkAccess(ctx, env, runner, runner.Spec.AccountID); stopped || err != nil {
			return nil, res, err
		}
	}
	if runner.Spec.Refused && r.hookImage() == "" {
		// Nothing to report the refusal with: the runner is refused all the same.
		res, err := r.conclude(ctx, runner, selfhostedv1alpha1.ReasonUnauthorized,
			"the access list refused this session's account; the refusal could not be shown in the session, because the operator has no image of its own configured (--hook-image)",
			metrics.OutcomeUnauthorized, false)
		return nil, res, err
	}
	if runner.Spec.Standby && env.Spec.Authorization != nil && r.hookImage() == "" {
		// Without the check a standby pod would serve whoever dispatches next.
		res, err := r.conclude(ctx, runner, selfhostedv1alpha1.ReasonUnauthorized,
			"this standby runner cannot check its session against the access list, because the operator has no image of its own configured (--hook-image)",
			metrics.OutcomeUnauthorized, false)
		return nil, res, err
	}
	if res, wait, err := r.awaitWorkOrder(ctx, env, runner); wait || err != nil {
		return nil, res, err
	}
	if checked {
		r.auditAccess(ctx, env, runner)
	}
	pod, err := r.createPod(ctx, env, runner)
	return pod, ctrl.Result{}, err
}

// concludePodLost ends a runner whose pod is being deleted before it
// finished as PodLost. The controller stores a runner as terminal before it
// deletes its pod, so a pass that reads such a runner from a cache that does
// not show that yet fails to store this outcome in conclude, and so counts
// and reports nothing. A pod that started keeps its start time. Its spawn is
// observed once the outcome is stored, by the test the normal path uses
// (Reconcile, once Running is stored): only while the pod still runs in this
// pass, and only when no earlier pass saw it running (wasRunning) and
// observed it then.
func (r *ClaudeRunnerReconciler) concludePodLost(ctx context.Context, runner *selfhostedv1alpha1.ClaudeRunner, pod *corev1.Pod,
	ph phaseResult, wasRunning bool) (ctrl.Result, error) {
	runner.Status.PodName = runner.Name
	if ph.StartedAt != nil {
		runner.Status.StartedAt = ph.StartedAt
	}
	var observeSpawn func()
	if ph.Phase == selfhostedv1alpha1.RunnerRunning && !wasRunning {
		observeSpawn = func() {
			metrics.ObserveSpawn(runner.Namespace, runner.Spec.EnvironmentRef.Name, spawnDuration(runner, pod, r.now()))
		}
	}
	return r.concludeThen(ctx, runner, selfhostedv1alpha1.ReasonPodLost,
		fmt.Sprintf("runner pod %s was deleted before it finished", pod.Name), metrics.OutcomeFailed, false, observeSpawn)
}

// conclude fails the runner with reason, counting outcome next to the
// failure, and deletes its pod when deletePod is set. Failed is stored before
// anything else and counted only once stored, so a lost update never counts
// it twice: every later pass sees a terminal runner. An outcome of
// metrics.OutcomeFailed counts the failure alone.
func (r *ClaudeRunnerReconciler) conclude(ctx context.Context, runner *selfhostedv1alpha1.ClaudeRunner, reason, msg, outcome string, deletePod bool) (ctrl.Result, error) {
	return r.concludeThen(ctx, runner, reason, msg, outcome, deletePod, nil)
}

// concludeThen is conclude that also calls stored, when it is not nil, once
// the outcome is stored and before it is counted, so a pass that loses the
// update does not call it either.
func (r *ClaudeRunnerReconciler) concludeThen(ctx context.Context, runner *selfhostedv1alpha1.ClaudeRunner, reason, msg, outcome string,
	deletePod bool, stored func()) (ctrl.Result, error) {
	r.markFailed(runner, reason, msg)
	if err := r.Status().Update(ctx, runner); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if stored != nil {
		stored()
	}
	metrics.CountRunner(runner.Namespace, runner.Spec.EnvironmentRef.Name, metrics.OutcomeFailed)
	if outcome != metrics.OutcomeFailed {
		metrics.CountRunner(runner.Namespace, runner.Spec.EnvironmentRef.Name, outcome)
	}
	r.Recorder.Event(runner, corev1.EventTypeWarning, reason, msg)
	if deletePod {
		if _, err := r.deleteOwnPod(ctx, runner); err != nil {
			return ctrl.Result{}, err
		}
	}
	return r.expire(ctx, runner)
}

// checkAccess enforces the environment's access list on account: the runner's
// own, or for a standby runner the one its pod's lock names. It runs before
// the pod is created and on every later pass of a runner whose pod is still
// alive, so an account taken off the list loses its running session. A refused
// runner is failed and its pod deleted; stopped is then true and the caller
// returns res. Audit mode refuses nobody (see auditAccess).
//
// Nothing here comes from the cache (see confirmRefusal). A list or an
// environment that cannot be read is an error and a retry, never a verdict.
func (r *ClaudeRunnerReconciler) checkAccess(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment,
	runner *selfhostedv1alpha1.ClaudeRunner, account string) (res ctrl.Result, stopped bool, err error) {
	d, refused, err := confirmRefusal(ctx, r.Reader, env, account)
	if err != nil {
		return ctrl.Result{}, true, err
	}
	if !refused {
		return ctrl.Result{}, false, nil
	}
	msg := d.Message
	if prewarmedBeforeList(runner) {
		// The list judged an empty account; the runner's own reason is that
		// nothing checks the session it would serve.
		msg = prewarmedBeforeListReason + "; it was stopped so that it serves no session unchecked"
		logf.FromContext(ctx).Info("Stopping a pre-warmed runner requested before the access list applied",
			"podExists", runner.Status.PodName != "")
	} else {
		logf.FromContext(ctx).Info("Access list refuses the runner",
			"accountID", redact.String(account), "podExists", runner.Status.PodName != "")
	}
	res, err = r.conclude(ctx, runner, selfhostedv1alpha1.ReasonUnauthorized, msg, metrics.OutcomeUnauthorized, true)
	return res, true, err
}

// auditAccess reports, in Audit mode, a runner the access list would refuse.
// It never holds a runner back: a list that cannot be read is logged and the
// runner starts. It runs once the work order is there, just before the pod is
// created, so a runner is reported once unless that pass is repeated.
func (r *ClaudeRunnerReconciler) auditAccess(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, runner *selfhostedv1alpha1.ClaudeRunner) {
	if env.Spec.Authorization == nil || authz.Enforced(env) {
		return
	}
	log := logf.FromContext(ctx).WithValues("accountID", redact.String(runner.Spec.AccountID))
	d, err := authz.Check(ctx, r.Reader, env, runner.Spec.AccountID)
	switch {
	case err != nil:
		log.Error(err, "Failed to read the access list, audit mode starts the runner")
	case !d.Allowed && prewarmedBeforeList(runner):
		log.Info("Enforce mode would stop the pre-warmed runner requested before the access list applied, audit mode starts it")
		r.Recorder.Event(runner, corev1.EventTypeWarning, selfhostedv1alpha1.ReasonUnauthorizedAudit, prewarmedBeforeListReason)
	case !d.Allowed:
		log.Info("Access list would refuse the runner, audit mode starts it")
		r.Recorder.Event(runner, corev1.EventTypeWarning, selfhostedv1alpha1.ReasonUnauthorizedAudit, d.Message)
	}
}

// lostReason is the failure reason for a runner whose pod is gone: a runner
// that already timed out keeps SpawnTimeout, any other reports PodLost.
// SpawnTimeout here covers runners persisted by a pre-upgrade manager as
// Pending with Reason SpawnTimeout, which the current code no longer writes.
func lostReason(current string) string {
	if current == selfhostedv1alpha1.ReasonSpawnTimeout {
		return selfhostedv1alpha1.ReasonSpawnTimeout
	}
	return selfhostedv1alpha1.ReasonPodLost
}

// spawnDuration is the time from runner creation to the pod starting, or to
// now when the pod reports no start time.
func spawnDuration(runner *selfhostedv1alpha1.ClaudeRunner, pod *corev1.Pod, now time.Time) time.Duration {
	if pod.Status.StartTime != nil {
		return pod.Status.StartTime.Sub(runner.CreationTimestamp.Time)
	}
	return now.Sub(runner.CreationTimestamp.Time)
}

// ownerMismatch returns why the runner may not start a pod from env, or "".
// The orchestrator identity can create ClaudeRunners naming any environment in
// its namespace; only a runner controlled by the on-demand environment it
// names gets a pod.
func ownerMismatch(runner *selfhostedv1alpha1.ClaudeRunner, env *selfhostedv1alpha1.ClaudeEnvironment) string {
	owner := metav1.GetControllerOf(runner)
	if owner == nil || owner.APIVersion != selfhostedv1alpha1.GroupVersion.String() || owner.Kind != "ClaudeEnvironment" || owner.Name != env.Name {
		return fmt.Sprintf("ClaudeRunner is not controlled by ClaudeEnvironment %q named in spec.environmentRef", env.Name)
	}
	if owner.UID != env.UID {
		return fmt.Sprintf("controller owner UID does not match ClaudeEnvironment %q", env.Name)
	}
	if env.Spec.OnDemand == nil {
		return fmt.Sprintf("ClaudeEnvironment %q is not in on-demand mode", env.Name)
	}
	return ""
}

// environment returns the ClaudeEnvironment the runner names. The cache answers
// first; a cached NotFound is confirmed with the API server, because the
// informer can lag behind an environment created moments before its runner and
// EnvironmentMissing is terminal.
func (r *ClaudeRunnerReconciler) environment(ctx context.Context, runner *selfhostedv1alpha1.ClaudeRunner) (*selfhostedv1alpha1.ClaudeEnvironment, error) {
	key := types.NamespacedName{Name: runner.Spec.EnvironmentRef.Name, Namespace: runner.Namespace}
	env := &selfhostedv1alpha1.ClaudeEnvironment{}
	err := r.Get(ctx, key, env)
	if apierrors.IsNotFound(err) {
		err = r.Reader.Get(ctx, key, env)
	}
	return env, err
}

// awaitWorkOrder confirms, before the pod exists, that the work-order Secret
// does. The hook creates it just before the ClaudeRunner, so an absent Secret is
// read uncached and waited for until the spawn deadline before the runner fails.
// wait is true when the caller must stop and return res.
func (r *ClaudeRunnerReconciler) awaitWorkOrder(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment,
	runner *selfhostedv1alpha1.ClaudeRunner) (res ctrl.Result, wait bool, err error) {
	name := runner.Spec.WorkOrderSecretRef.Name
	secret := &corev1.Secret{}
	err = r.Reader.Get(ctx, types.NamespacedName{Name: name, Namespace: runner.Namespace}, secret)
	if err == nil {
		if !workOrderBelongs(secret, env, runner) {
			r.fail(runner, selfhostedv1alpha1.ReasonWorkOrderMismatch,
				fmt.Sprintf("work-order Secret %q does not belong to environment %q", name, env.Name))
			return ctrl.Result{}, true, nil
		}
		return ctrl.Result{}, false, nil
	}
	if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, true, err
	}
	deadline := runner.CreationTimestamp.Add(time.Duration(spawnSeconds(env)) * time.Second)
	if r.now().After(deadline) {
		r.fail(runner, selfhostedv1alpha1.ReasonWorkOrderMissing,
			fmt.Sprintf("work-order Secret %q not found within %d seconds", name, spawnSeconds(env)))
		return ctrl.Result{}, true, nil
	}
	msg := fmt.Sprintf("waiting for work-order Secret %q", name)
	runner.Status.Phase, runner.Status.Reason, runner.Status.Message = selfhostedv1alpha1.RunnerPending, selfhostedv1alpha1.ReasonWorkOrderMissing, msg
	r.setReady(runner, metav1.ConditionFalse, selfhostedv1alpha1.ReasonWorkOrderMissing, msg)
	return ctrl.Result{RequeueAfter: workOrderPollWait}, true, nil
}

// workOrderBelongs reports whether secret is a work order the hook made for
// env: labelled with the environment and controlled by env or, after the
// hook's hand-off, by runner. The orchestrator identity can name any Secret in
// the namespace in spec.workOrderSecretRef; only these may be mounted. This
// boundary holds together with the orchestrator admission policy: without it,
// an orchestrator Role with Secret patch could relabel and re-own another
// Secret (see docs/hardening.md).
func workOrderBelongs(secret *corev1.Secret, env *selfhostedv1alpha1.ClaudeEnvironment, runner *selfhostedv1alpha1.ClaudeRunner) bool {
	if secret.Labels[selfhostedv1alpha1.LabelEnvironment] != runner.Spec.EnvironmentRef.Name {
		return false
	}
	owner := metav1.GetControllerOf(secret)
	if owner == nil || owner.APIVersion != selfhostedv1alpha1.GroupVersion.String() {
		return false
	}
	return (owner.Kind == "ClaudeEnvironment" && owner.UID == env.UID) || (owner.Kind == "ClaudeRunner" && owner.UID == runner.UID)
}

// hostConfigKeys reads the hostConfig ConfigMap so its keys can be mounted
// as plain files. The ClaudeEnvironment reconciler already reports a missing
// ConfigMap as Degraded; here it is an error that requeues the runner.
func (r *ClaudeRunnerReconciler) hostConfigKeys(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment) ([]string, error) {
	hc := env.Spec.Runner.HostConfig
	if hc == nil {
		return nil, nil
	}
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Name: hc.Name, Namespace: env.Namespace}, cm); err != nil {
		return nil, fmt.Errorf("host config ConfigMap %q: %w", hc.Name, err)
	}
	return builders.HostConfigKeys(env, []*corev1.ConfigMap{cm}), nil
}

// createPod creates the runner pod. It runs only while Status.PodName is
// empty, so a pod that later disappears is never started a second time.
// Pods are immutable, so an existing pod is used as is rather than re-applied,
// but only when the runner controls it: a pod someone else made under the
// runner's name fails the runner with PodMismatch and nil is returned.
func (r *ClaudeRunnerReconciler) createPod(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment,
	runner *selfhostedv1alpha1.ClaudeRunner) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	err := r.Get(ctx, client.ObjectKeyFromObject(runner), pod)
	if err == nil {
		return r.adopt(runner, pod), nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}
	kind := "runner"
	if runner.Spec.Refused {
		kind = "refusal"
		pod = r.refusalPod(ctx, env, runner)
	} else {
		hostConfigKeys, err := r.hostConfigKeys(ctx, env)
		if err != nil {
			return nil, err
		}
		pod = builders.OnDemandRunnerPod(env, runner, builders.ConfigHash(env, nil, nil), hostConfigKeys)
		// Keyed on the runner and the list, not on minIdle: a standby runner
		// the hook let through unchecked never gets a pod without the check.
		if runner.Spec.Standby && env.Spec.Authorization != nil {
			if err := r.withAccessCheck(&pod.ObjectMeta, &pod.Spec, env, r.hookImage()); err != nil {
				// A defect in the operator, not a setting: say so on the runner,
				// and retry with backoff rather than end it, since a replacement
				// would fail the same way. The builder's error holds no argument.
				err = fmt.Errorf("could not build the runner's pod: %w", err)
				r.Recorder.Event(runner, corev1.EventTypeWarning, selfhostedv1alpha1.ReasonPodBuildFailed, err.Error())
				return nil, err
			}
		}
	}
	if err := controllerutil.SetControllerReference(runner, pod, r.Scheme); err != nil {
		return nil, err
	}
	if err := r.Create(ctx, pod); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
		// A pod the cache had not seen yet: use it, it was counted when created.
		existing := &corev1.Pod{}
		key := client.ObjectKeyFromObject(pod)
		err = r.Get(ctx, key, existing)
		if apierrors.IsNotFound(err) {
			err = r.Reader.Get(ctx, key, existing)
		}
		if err != nil {
			return nil, err
		}
		return r.adopt(runner, existing), nil
	}
	logf.FromContext(ctx).Info("Created "+kind+" pod", "pod", pod.Name)
	metrics.CountRunner(runner.Namespace, runner.Spec.EnvironmentRef.Name, metrics.OutcomeCreated)
	r.Recorder.Event(runner, corev1.EventTypeNormal, "PodCreated", "created "+kind+" pod "+pod.Name)
	return pod, nil
}

// refusalPod builds the pod of a refused runner: it reports why the access
// list refused the account and never runs Claude. The reason is read from the
// list as it is now; when it cannot be read, or no longer refuses the account,
// the pod reports a general reason instead: only its wording depends on the
// list, the refusal was decided by the hook.
func (r *ClaudeRunnerReconciler) refusalPod(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment,
	runner *selfhostedv1alpha1.ClaudeRunner) *corev1.Pod {
	msg := refusalFallback
	if env.Spec.Authorization != nil {
		d, err := authz.Check(ctx, r.Reader, env, runner.Spec.AccountID)
		switch {
		case err != nil:
			logf.FromContext(ctx).Error(err, "Failed to read the access list for the refusal's wording, using a general reason")
		case !d.Allowed:
			msg = d.Message
		}
	}
	return builders.RefusalRunnerPod(env, runner, builders.ConfigHash(env, nil, nil), r.hookImage(), msg)
}

// adopt returns pod when runner controls it, and otherwise fails the runner
// and returns nil. The pod is never touched.
func (r *ClaudeRunnerReconciler) adopt(runner *selfhostedv1alpha1.ClaudeRunner, pod *corev1.Pod) *corev1.Pod {
	if metav1.IsControlledBy(pod, runner) {
		return pod
	}
	r.fail(runner, selfhostedv1alpha1.ReasonPodMismatch, fmt.Sprintf("pod %s is not controlled by this ClaudeRunner", pod.Name))
	return nil
}

// deleteOwnPod deletes the pod named after the runner when the runner
// controls it, and reports whether no such pod is left. It reads uncached, so
// a pod the cache has not seen yet is not missed, and the UID precondition
// spares a pod recreated under the name since. A pod the runner does not
// control counts as gone and is never touched.
func (r *ClaudeRunnerReconciler) deleteOwnPod(ctx context.Context, runner *selfhostedv1alpha1.ClaudeRunner) (bool, error) {
	pod := &corev1.Pod{}
	if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(runner), pod); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(pod, runner) {
		return true, nil
	}
	if pod.DeletionTimestamp.IsZero() {
		if err := r.Delete(ctx, pod, client.Preconditions{UID: &pod.UID}); client.IgnoreNotFound(err) != nil {
			return false, err
		}
	}
	return false, nil
}

// existingPod returns the pod recorded in Status.PodName, or nil when an
// uncached read confirms it is gone.
func (r *ClaudeRunnerReconciler) existingPod(ctx context.Context, runner *selfhostedv1alpha1.ClaudeRunner) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	key := types.NamespacedName{Name: runner.Status.PodName, Namespace: runner.Namespace}
	err := r.Get(ctx, key, pod)
	if apierrors.IsNotFound(err) {
		err = r.Reader.Get(ctx, key, pod)
	}
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return pod, nil
}

// expire deletes a terminal runner once its TTL has elapsed, or requeues for it.
func (r *ClaudeRunnerReconciler) expire(ctx context.Context, runner *selfhostedv1alpha1.ClaudeRunner) (ctrl.Result, error) {
	if runner.Status.FinishedAt == nil {
		now := metav1.NewTime(r.now())
		runner.Status.FinishedAt = &now
	}
	ttl := defaultRunnerTTL
	env := &selfhostedv1alpha1.ClaudeEnvironment{}
	if err := r.Get(ctx, types.NamespacedName{Name: runner.Spec.EnvironmentRef.Name, Namespace: runner.Namespace}, env); err == nil &&
		env.Spec.OnDemand != nil && env.Spec.OnDemand.RunnerTTLSecondsAfterFinished != nil {
		ttl = time.Duration(*env.Spec.OnDemand.RunnerTTLSecondsAfterFinished) * time.Second
	}
	remaining := runner.Status.FinishedAt.Add(ttl).Sub(r.now())
	if remaining > 0 {
		return ctrl.Result{RequeueAfter: remaining}, nil
	}
	logf.FromContext(ctx).Info("Deleting expired runner")
	return ctrl.Result{}, client.IgnoreNotFound(r.Delete(ctx, runner))
}

// finalize removes the runner's own pod and waits for it to be gone before
// releasing the finalizer.
func (r *ClaudeRunnerReconciler) finalize(ctx context.Context, runner *selfhostedv1alpha1.ClaudeRunner) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(runner, selfhostedv1alpha1.RunnerFinalizer) {
		return ctrl.Result{}, nil
	}
	gone, err := r.deleteOwnPod(ctx, runner)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !gone {
		return ctrl.Result{RequeueAfter: podDeletionPollWait}, nil
	}
	controllerutil.RemoveFinalizer(runner, selfhostedv1alpha1.RunnerFinalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.Update(ctx, runner))
}

// fail records the runner as Failed, counts it unless it already was, and
// emits a Warning event.
func (r *ClaudeRunnerReconciler) fail(runner *selfhostedv1alpha1.ClaudeRunner, reason, msg string) {
	if runner.Status.Phase != selfhostedv1alpha1.RunnerFailed {
		metrics.CountRunner(runner.Namespace, runner.Spec.EnvironmentRef.Name, metrics.OutcomeFailed)
	}
	r.markFailed(runner, reason, msg)
	r.Recorder.Event(runner, corev1.EventTypeWarning, reason, msg)
}

// markFailed records the runner as Failed without counting it or emitting an event.
func (r *ClaudeRunnerReconciler) markFailed(runner *selfhostedv1alpha1.ClaudeRunner, reason, msg string) {
	runner.Status.Phase, runner.Status.Reason, runner.Status.Message = selfhostedv1alpha1.RunnerFailed, reason, msg
	if runner.Status.FinishedAt == nil {
		now := metav1.NewTime(r.now())
		runner.Status.FinishedAt = &now
	}
	r.setReady(runner, metav1.ConditionFalse, reason, msg)
}

func (r *ClaudeRunnerReconciler) setReady(runner *selfhostedv1alpha1.ClaudeRunner, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&runner.Status.Conditions, metav1.Condition{Type: selfhostedv1alpha1.ConditionRunnerReady,
		Status: status, Reason: reason, Message: msg, ObservedGeneration: runner.Generation})
}

func spawnSeconds(env *selfhostedv1alpha1.ClaudeEnvironment) int32 {
	if env.Spec.OnDemand != nil && env.Spec.OnDemand.Orchestrator.ExpectedSpawnSeconds > 0 {
		return env.Spec.OnDemand.Orchestrator.ExpectedSpawnSeconds
	}
	return 120
}

// runnersUnderAccessList maps a ConfigMap to the live runners of every
// environment that uses it as its access list, so an edit to the list reaches
// running sessions at once.
func (r *ClaudeRunnerReconciler) runnersUnderAccessList(ctx context.Context, cm client.Object) []reconcile.Request {
	envs := &selfhostedv1alpha1.ClaudeEnvironmentList{}
	if err := r.List(ctx, envs, client.InNamespace(cm.GetNamespace())); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list environments for an access list change", "configMap", cm.GetName())
		return nil
	}
	var reqs []reconcile.Request
	for i := range envs.Items {
		a := envs.Items[i].Spec.Authorization
		if a != nil && a.AllowedAccountsFrom.ConfigMapKeyRef.Name == cm.GetName() {
			reqs = append(reqs, r.liveRunners(ctx, &envs.Items[i])...)
		}
	}
	return reqs
}

// liveRunners lists the runners that name env and have not finished. It goes
// by spec.environmentRef, which the controller acts on, and not by the
// environment label, which nothing enforces.
func (r *ClaudeRunnerReconciler) liveRunners(ctx context.Context, env client.Object) []reconcile.Request {
	runners := &selfhostedv1alpha1.ClaudeRunnerList{}
	if err := r.List(ctx, runners, client.InNamespace(env.GetNamespace())); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list runners for an access list change", "environment", env.GetName())
		return nil
	}
	var reqs []reconcile.Request
	for i := range runners.Items {
		if runners.Items[i].Spec.EnvironmentRef.Name == env.GetName() && !runners.Items[i].Status.Phase.IsTerminal() {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&runners.Items[i])})
		}
	}
	return reqs
}

// SetupWithManager sets up the controller with the Manager. Besides its own
// pods, a runner is reconciled when the access list of its environment
// changes: the ConfigMap that holds it, or spec.authorization itself; and when
// its pod's access check writes a lock.
func (r *ClaudeRunnerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&selfhostedv1alpha1.ClaudeRunner{}).
		Owns(&corev1.Pod{}).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.runnersUnderAccessList)).
		Watches(&selfhostedv1alpha1.ClaudeEnvironment{}, handler.EnqueueRequestsFromMapFunc(r.liveRunners),
			builder.WithPredicates(authorizationChanged())).
		Watches(&selfhostedv1alpha1.ClaudeRunnerLock{}, handler.EnqueueRequestsFromMapFunc(runnerOfLock)).
		Named("clauderunner").
		Complete(r)
}
