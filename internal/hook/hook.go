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

package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/authz"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
)

// Exit codes from the product's spawn-runner hook contract.
const (
	ExitSubmitted    = 0
	ExitRetryable    = 1
	ExitNonRetryable = 2
)

// Authorization values of Result: how the environment's access list judged the
// session creator.
const (
	AuthorizationAllowed = "allowed"
	AuthorizationDenied  = "denied"
	// AuthorizationAuditDenied is an account the list does not allow, let
	// through because the environment's mode is Audit.
	AuthorizationAuditDenied = "audit_denied"
)

// Result is the hook's outcome.
type Result struct {
	ExitCode int
	Outcome  string // submitted | redelivered | at_capacity | denied | error
	// Authorization is allowed, denied or audit_denied; empty when the
	// environment has no access list or it could not be read.
	Authorization string
	// Refused says the runner submitted or found is a refusal runner: its pod
	// reports the refusal to the session and never runs Claude.
	Refused bool
	// Standby says the runner submitted or found is a standby runner of a
	// protected warm pool: its pod runs the access check.
	Standby    bool
	RunnerName string
	Warning    string // non-fatal follow-up problems, e.g. the owner hand-off patch failed
	Err        error
}

// NewScheme has the core and operator types the hook touches.
func NewScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = selfhostedv1alpha1.AddToScheme(s)
	return s
}

// maxRefusalRunners bounds the refusal runners of one environment that have
// not finished. They are outside maxConcurrentRunners, so refusals never take
// one of its slots from an allowed session; beyond the bound a refusal falls
// back to the hook.
const maxRefusalRunners = 5

// refusalSpawnReasons are the spawn requests a refusal runner answers when the
// environment delivers refusals in the session: the ones a person's action
// caused, and the loss of a runner, which is how a session ends when its
// account is taken off the list. Every other reason is refused in the hook,
// above all runner_reported_failure, Anthropic's own retry after a refusal
// runner has reported: answering that with a pod would loop.
var refusalSpawnReasons = map[string]bool{
	"session_created":     true,
	"requeued":            true,
	"resumed":             true,
	spawnReasonRunnerLost: true,
}

const spawnReasonRunnerLost = "runner_lost"

// refusesInSession reports whether a refused request gets a refusal runner
// instead of a refusal in the hook.
func refusesInSession(env *selfhostedv1alpha1.ClaudeEnvironment, spawnReason string) bool {
	a := env.Spec.Authorization
	return a != nil && a.Refusal == selfhostedv1alpha1.RefusalInSession && refusalSpawnReasons[spawnReason]
}

// isStandbyRequest reports whether a request is a warm pool's pre-warm
// request: no session and no account yet, so nothing the list can judge. Its
// runner's pod runs the access check instead. An agent session also has no
// account, and is not one.
func isStandbyRequest(env *selfhostedv1alpha1.ClaudeEnvironment, in Input) bool {
	return env.Spec.OnDemand != nil && env.Spec.OnDemand.Orchestrator.MinIdle > 0 &&
		in.SpawnReason == "prewarm" && in.SessionID == "" && in.SessionUUID == "" && in.AccountID == ""
}

// Run checks the session creator against the environment's access list, when
// it has one, and then performs the spawn. A refused creator ends the run
// before anything is created: the exit code tells Anthropic not to retry, and
// the message is shown with the failed session. When the environment delivers
// refusals in the session, a refused creator gets a refusal runner instead,
// whose pod reports the reason to the session and never runs Claude. A list
// that cannot be read refuses nobody for good: in Enforce mode the run ends
// retryable, in Audit mode it goes on with a warning. A warm pool's pre-warm
// request skips the list and gets a standby runner, whose pod runs the access
// check when its session arrives.
func Run(ctx context.Context, c client.Client, in Input, jwt []byte, traceparent string) Result {
	env := &selfhostedv1alpha1.ClaudeEnvironment{}
	if err := c.Get(ctx, types.NamespacedName{Name: in.Environment, Namespace: in.Namespace}, env); err != nil {
		return failure(fmt.Errorf("get ClaudeEnvironment %s/%s: %w", in.Namespace, in.Environment, err))
	}
	authorization, warning, refusal := "", "", ""
	if env.Spec.Authorization != nil {
		if isStandbyRequest(env, in) {
			return spawn(ctx, c, in, env, jwt, traceparent, "", true)
		}
		enforced := authz.Enforced(env)
		d, err := authz.Check(ctx, c, env, in.AccountID)
		switch {
		case err != nil && enforced:
			// Not a verdict: nothing is spawned and Anthropic asks again, also
			// for a rejection such as Forbidden, which the orchestrator Role
			// returns until it has caught up with a change of the list's name.
			return Result{ExitCode: ExitRetryable, Outcome: "error", Err: fmt.Errorf("read the access list: %w", err)}
		case err != nil:
			warning = "could not read the access list: " + err.Error()
		case d.Allowed:
			authorization = AuthorizationAllowed
		case enforced && refusesInSession(env, in.SpawnReason):
			authorization, refusal = AuthorizationDenied, d.Message
		case enforced:
			return denied(d.Message)
		default:
			authorization = AuthorizationAuditDenied
		}
	}
	res := spawn(ctx, c, in, env, jwt, traceparent, refusal, false)
	if res.Authorization == "" {
		res.Authorization = authorization
	}
	if warning != "" && res.Warning != "" {
		warning += "; " + res.Warning
	}
	if warning != "" {
		res.Warning = warning
	}
	return res
}

// denied is the refusal in the hook: nothing is created and Anthropic does not retry.
func denied(message string) Result {
	return Result{ExitCode: ExitNonRetryable, Outcome: "denied", Authorization: AuthorizationDenied, Err: errors.New(message)}
}

// spawn performs the single idempotent spawn: create the work-order Secret,
// then the ClaudeRunner named builders.RunnerName(env, orderID), then hand the
// Secret to the ClaudeRunner for garbage collection. A non-empty refusal makes
// it a refusal runner, when one of the environment's refusal slots is free;
// otherwise the request is refused here with that message. standby marks the
// runner as a standby runner of a protected warm pool.
func spawn(ctx context.Context, c client.Client, in Input, env *selfhostedv1alpha1.ClaudeEnvironment, jwt []byte, traceparent, refusal string, standby bool) Result {
	refused := refusal != ""
	name := builders.RunnerName(env, in.OrderID)
	existing := &selfhostedv1alpha1.ClaudeRunner{}
	switch err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: in.Namespace}, existing); {
	case err == nil:
		res := Result{ExitCode: ExitSubmitted, Outcome: "redelivered", RunnerName: name, Refused: existing.Spec.Refused, Standby: existing.Spec.Standby}
		res.Warning = handOffSecret(ctx, c, existing, builders.WorkOrderSecretName(in.OrderID))
		return res
	case !apierrors.IsNotFound(err):
		return failure(fmt.Errorf("get ClaudeRunner %s/%s: %w", in.Namespace, name, err))
	}

	switch {
	case refused:
		// The verdict stands whatever happens here; only its delivery changes.
		if why := refusalRunnerUnavailable(ctx, c, in); why != "" {
			res := denied(refusal)
			res.Warning = "refused in the hook, " + why
			return res
		}
	case in.MaxConcurrentRunners > 0:
		active, err := countActiveRunners(ctx, c, in.Namespace, in.Environment)
		if err != nil {
			return failure(fmt.Errorf("list ClaudeRunners: %w", err))
		}
		if active >= in.MaxConcurrentRunners {
			return Result{ExitCode: ExitRetryable, Outcome: "at_capacity",
				Err: fmt.Errorf("%d runners active, cap is %d", active, in.MaxConcurrentRunners)}
		}
	}

	envRef := controllerRef(env, "ClaudeEnvironment")
	labels := map[string]string{
		selfhostedv1alpha1.LabelEnvironment: in.Environment,
		selfhostedv1alpha1.LabelOrderID:     selfhostedv1alpha1.LabelValue(in.OrderID),
	}
	if in.SessionID != "" {
		labels[selfhostedv1alpha1.LabelSessionID] = selfhostedv1alpha1.LabelValue(in.SessionID)
	}

	secretName := builders.WorkOrderSecretName(in.OrderID)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: in.Namespace, Labels: maps.Clone(labels), OwnerReferences: []metav1.OwnerReference{*envRef}},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{selfhostedv1alpha1.WorkOrderSecretKey: jwt},
	}
	if err := c.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
		return failure(fmt.Errorf("create work-order Secret: %w", err))
	}

	runner := &selfhostedv1alpha1.ClaudeRunner{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: in.Namespace, Labels: maps.Clone(labels), OwnerReferences: []metav1.OwnerReference{*envRef}},
		Spec: selfhostedv1alpha1.ClaudeRunnerSpec{
			EnvironmentRef:     selfhostedv1alpha1.LocalObjectRef{Name: in.Environment},
			OrderID:            in.OrderID,
			SessionID:          in.SessionID,
			SessionUUID:        in.SessionUUID,
			Attempt:            in.Attempt,
			ClientPlatform:     in.ClientPlatform,
			PrimaryRepoURL:     in.PrimaryRepoURL,
			AccountID:          in.AccountID,
			Refused:            refused,
			Standby:            standby,
			WorkOrderSecretRef: selfhostedv1alpha1.LocalObjectRef{Name: secretName},
		},
	}
	if traceparent != "" {
		runner.Annotations = map[string]string{selfhostedv1alpha1.AnnotationTraceparent: traceparent}
	}
	if err := c.Create(ctx, runner); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return Result{ExitCode: ExitSubmitted, Outcome: "redelivered", RunnerName: name, Refused: refused, Standby: standby}
		}
		res := failure(fmt.Errorf("create ClaudeRunner: %w", err))
		if res.ExitCode == ExitNonRetryable {
			// Do not leave a live work order behind; a retryable failure keeps it for the retry.
			if delErr := c.Delete(ctx, secret); delErr != nil && !apierrors.IsNotFound(delErr) {
				res.Err = fmt.Errorf("%w; delete work-order Secret: %w", res.Err, delErr)
			}
		}
		return res
	}

	// Hand the Secret to the ClaudeRunner so it is collected with it. Best
	// effort: the environment owner reference already guarantees collection.
	return Result{ExitCode: ExitSubmitted, Outcome: "submitted", RunnerName: name, Refused: refused, Standby: standby,
		Warning: handOffSecret(ctx, c, runner, secretName)}
}

// handOffSecret makes the runner the Secret's controller owner with a raw
// merge patch, so the hook never needs read access to Secrets. It is
// idempotent. It returns a warning, never an error: a Secret that is already
// gone or a failed patch is not fatal.
func handOffSecret(ctx context.Context, c client.Client, runner *selfhostedv1alpha1.ClaudeRunner, secretName string) string {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: runner.Namespace}}
	ref := controllerRef(runner, "ClaudeRunner")
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{"ownerReferences": []metav1.OwnerReference{*ref}}})
	if err != nil {
		return "could not build the owner hand-off patch: " + err.Error()
	}
	if err := c.Patch(ctx, secret, client.RawPatch(types.MergePatchType, body)); err != nil && !apierrors.IsNotFound(err) {
		return "could not hand the work-order Secret to the ClaudeRunner: " + err.Error()
	}
	return ""
}

// controllerRef is a controller owner reference without blockOwnerDeletion.
// Setting blockOwnerDeletion requires update on the owner's finalizers
// subresource under OwnerReferencesPermissionEnforcement (on by default on
// OpenShift), which the orchestrator Role does not grant; background garbage
// collection does not need it.
func controllerRef(owner metav1.Object, kind string) *metav1.OwnerReference {
	ref := metav1.NewControllerRef(owner, selfhostedv1alpha1.GroupVersion.WithKind(kind))
	ref.BlockOwnerDeletion = nil
	return ref
}

// refusalRunnerUnavailable says why this refused request gets no refusal
// runner, or "" when it gets one. The environment's refusal runners that have
// not finished are bounded by maxRefusalRunners; the bound is soft, since
// concurrent hook runs each count before they create. And a runner_lost
// request is answered once for a session: when the session already had a
// refusal runner, that is the runner that was lost, and answering its loss
// with another would repeat for as long as they keep getting lost.
func refusalRunnerUnavailable(ctx context.Context, c client.Client, in Input) string {
	list := &selfhostedv1alpha1.ClaudeRunnerList{}
	if err := c.List(ctx, list, client.InNamespace(in.Namespace), client.MatchingLabels{selfhostedv1alpha1.LabelEnvironment: in.Environment}); err != nil {
		return "could not count refusal runners: " + err.Error()
	}
	active := 0
	for i := range list.Items {
		r := &list.Items[i]
		if !r.Spec.Refused {
			continue
		}
		if in.SpawnReason == spawnReasonRunnerLost && in.SessionID != "" && r.Spec.SessionID == in.SessionID {
			return "the session's refusal runner was lost"
		}
		if !r.Status.Phase.IsTerminal() {
			active++
		}
	}
	if active >= maxRefusalRunners {
		return fmt.Sprintf("%d refusal runners are active", active)
	}
	return ""
}

// countActiveRunners counts the environment's runners that have not finished,
// leaving out refusal runners, which have a bound of their own.
func countActiveRunners(ctx context.Context, c client.Client, namespace, environment string) (int, error) {
	list := &selfhostedv1alpha1.ClaudeRunnerList{}
	if err := c.List(ctx, list, client.InNamespace(namespace), client.MatchingLabels{selfhostedv1alpha1.LabelEnvironment: environment}); err != nil {
		return 0, err
	}
	n := 0
	for i := range list.Items {
		if !list.Items[i].Spec.Refused && !list.Items[i].Status.Phase.IsTerminal() {
			n++
		}
	}
	return n, nil
}

func failure(err error) Result {
	return Result{ExitCode: Classify(err), Outcome: "error", Err: err}
}

// Classify maps an error onto the hook exit-code contract. Transport and
// server-side failures are retryable; everything the API rejected outright
// is not.
func Classify(err error) int {
	if err == nil {
		return ExitSubmitted
	}
	switch {
	case apierrors.IsTimeout(err), apierrors.IsServerTimeout(err), apierrors.IsTooManyRequests(err),
		apierrors.IsInternalError(err), apierrors.IsServiceUnavailable(err), apierrors.IsUnexpectedServerError(err):
		return ExitRetryable
	}
	if _, ok := errors.AsType[*apierrors.StatusError](err); !ok {
		return ExitRetryable // transport, DNS, context deadline: not an API verdict
	}
	return ExitNonRetryable
}
