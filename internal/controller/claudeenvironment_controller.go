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
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/authz"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/metrics"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/telemetry"
)

const (
	requeueAfterUserFix = 30 * time.Second
	resyncPeriod        = 10 * time.Minute

	// defaultHookTimeoutSeconds is the CRD default of hookTimeoutSeconds.
	defaultHookTimeoutSeconds = 60

	indexSecretName     = "spec.environmentSecretRef.name"
	indexConfigMapNames = "spec.configMapNames"

	// maxReportedLines caps the line numbers an AccessListInvalid message lists.
	maxReportedLines = 10
	// maxReportedSharers caps the environments an EnvironmentKeyShared message names.
	maxReportedSharers = 5

	hookImageUnsetMessage = "operator has no hook image configured; set --hook-image or OPERATOR_IMAGE on the manager"
)

// ClaudeEnvironmentReconciler reconciles a ClaudeEnvironment object.
type ClaudeEnvironmentReconciler struct {
	client.Client
	// Reader is an uncached reader for deletion decisions a lagging informer
	// must not make.
	Reader   client.Reader
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// HookImage is the operator's own image, used by the init container that
	// installs the spawn-runner hook into orchestrator pods.
	HookImage string
	// APIServerEndpoints, when non-empty, are the API server addresses for the
	// orchestrator egress policy; the default/kubernetes Endpoints is then not
	// read, so namespaced RBAC suffices.
	APIServerEndpoints []netip.AddrPort
	// Clock is the time source; nil means time.Now.
	Clock Clock

	mu sync.RWMutex // guards HookImage and APIServerEndpoints after construction
}

func (r *ClaudeEnvironmentReconciler) now() time.Time { return tick(r.Clock) }

// SetHookImage replaces the hook image at runtime; tests use it.
func (r *ClaudeEnvironmentReconciler) SetHookImage(image string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.HookImage = image
}

func (r *ClaudeEnvironmentReconciler) hookImage() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.HookImage
}

// SetAPIServerEndpoints replaces the configured API server endpoints at
// runtime; tests use it.
func (r *ClaudeEnvironmentReconciler) SetAPIServerEndpoints(endpoints []netip.AddrPort) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.APIServerEndpoints = endpoints
}

func (r *ClaudeEnvironmentReconciler) apiServerEndpoints() []netip.AddrPort {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.APIServerEndpoints
}

// +kubebuilder:rbac:groups=claude.cloudeng.ps,resources=claudeenvironments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=claude.cloudeng.ps,resources=claudeenvironments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=claude.cloudeng.ps,resources=claudeenvironments/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=claude.cloudeng.ps,resources=clauderunners,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups="",resources=endpoints,verbs=get,resourceNames=kubernetes
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// The operator never creates a ClaudeRunnerLock; only the access check in a
// runner pod does. create and get are here only because the API server lets
// the operator grant them in the runner Role (builders.RunnerRole) only if it
// holds them itself.
// +kubebuilder:rbac:groups=claude.cloudeng.ps,resources=clauderunnerlocks,verbs=get;list;watch;create;delete

// Reconcile drives one ClaudeEnvironment towards its desired state.
func (r *ClaudeEnvironmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, span := telemetry.StartSpan(ctx, "claudeenvironment.reconcile",
		attribute.String("k8s.namespace.name", req.Namespace), attribute.String("environment", req.Name))
	defer span.End()
	env := &selfhostedv1alpha1.ClaudeEnvironment{}
	if err := r.Get(ctx, req.NamespacedName, env); err != nil {
		if apierrors.IsNotFound(err) {
			metrics.ForgetEnvironment(req.Namespace, req.Name)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if !env.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	before := env.Status.DeepCopy()
	pass := newStatusPass(env)
	res, err := r.reconcile(ctx, env, pass)
	pass.finish()

	if !meta.IsStatusConditionTrue(before.Conditions, selfhostedv1alpha1.ConditionFleetAvailable) &&
		meta.IsStatusConditionTrue(env.Status.Conditions, selfhostedv1alpha1.ConditionFleetAvailable) {
		pass.event(r.Recorder, env, corev1.EventTypeNormal, selfhostedv1alpha1.ReasonFleetAvailable, "runner fleet is available")
	}

	if !equality.Semantic.DeepEqual(before, &env.Status) {
		if uerr := r.Status().Update(ctx, env); uerr != nil {
			if apierrors.IsConflict(uerr) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, client.IgnoreNotFound(uerr)
		}
	}
	pass.emit()
	metrics.RecordEnvironment(env)
	return res, err
}

// reconcile runs the lock pass on every pass, whatever the rest of the pass
// does: stopping a removed account's session and replacing a fleet pod whose
// runner has exited must not wait for a Secret, a ConfigMap or a workload
// apply. Its error and the rest of the pass's are returned together.
func (r *ClaudeEnvironmentReconciler) reconcile(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass) (ctrl.Result, error) {
	accessErr := r.reportAccessList(ctx, env, pass)
	lockErr := r.reconcileLocks(ctx, env)
	if accessErr != nil {
		return ctrl.Result{}, errors.Join(accessErr, lockErr)
	}
	res, err := r.reconcileWorkload(ctx, env, pass)
	if err := errors.Join(lockErr, err); err != nil {
		return ctrl.Result{}, err
	}
	return res, nil
}

// reconcileWorkload is the pass after the access list and the locks: the
// Secret, the ConfigMaps, the mode's workload and the egress policies.
func (r *ClaudeEnvironmentReconciler) reconcileWorkload(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass) (ctrl.Result, error) {
	secret, ok, err := r.resolveSecret(ctx, env, pass)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !ok {
		return ctrl.Result{RequeueAfter: requeueAfterUserFix}, nil
	}
	configMaps, ok, err := r.resolveConfigMaps(ctx, env, pass)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !ok {
		return ctrl.Result{RequeueAfter: requeueAfterUserFix}, nil
	}
	if builders.RunsAccessCheck(env) {
		r.reportAccessCheckBypass(env, pass, configMaps)
	}

	env.Status.ComputedDrainBudgetSeconds = builders.DrainBudgetSeconds(env.Spec.Runner.Settings)
	if _, tooShort := builders.EffectiveGracePeriod(env); tooShort {
		msg := fmt.Sprintf("terminationGracePeriodSeconds %d is below the computed drain budget of %d seconds",
			*env.Spec.Runner.TerminationGracePeriodSeconds, env.Status.ComputedDrainBudgetSeconds)
		pass.degradeOnce(r.Recorder, env, selfhostedv1alpha1.ReasonGracePeriodTooShort, msg)
	}

	if env.Spec.OnDemand != nil {
		env.Status.Mode = "onDemand"
		env.Status.Fixed = nil
		res, err := r.reconcileOnDemand(ctx, env, pass, secret)
		return r.withNetworkPolicy(ctx, env, pass, res, err)
	}
	env.Status.Mode = "fixed"
	env.Status.OnDemand = nil
	res, err := r.reconcileFixed(ctx, env, pass, secret, configMaps)
	return r.withNetworkPolicy(ctx, env, pass, res, err)
}

// withNetworkPolicy reconciles the egress policy once the mode branch has
// succeeded, passing the branch's result through. A failure returns an empty
// result so the error alone drives the backoff requeue.
func (r *ClaudeEnvironmentReconciler) withNetworkPolicy(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass, res ctrl.Result, err error) (ctrl.Result, error) {
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.reconcileNetworkPolicy(ctx, env, pass); err != nil {
		return ctrl.Result{}, err
	}
	return res, nil
}

// reconcileNetworkPolicy applies or removes the egress policies. Apply,
// delete and endpoint-read failures mark the fleet unavailable. In on-demand mode the
// API server policy is applied before the default-deny policy, so a failure
// never leaves the orchestrator cut off from the API server. On a fixed fleet
// the default-deny policy comes first and the access check's policy after it.
func (r *ClaudeEnvironmentReconciler) reconcileNetworkPolicy(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass) error {
	np := env.Spec.Runner.NetworkPolicy
	egress := builders.EnvironmentNetworkPolicy(env)
	apiServer := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: builders.APIServerNetworkPolicyName(env), Namespace: env.Namespace}}
	check := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: builders.AccessCheckNetworkPolicyName(env), Namespace: env.Namespace}}
	if np == nil || !np.Enabled {
		if err := r.deleteIfOwned(ctx, env, &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: egress.Name, Namespace: egress.Namespace}}); err != nil {
			return r.deleteFailed(env, pass, "NetworkPolicy", err)
		}
		if err := r.deleteIfOwned(ctx, env, apiServer); err != nil {
			return r.deleteFailed(env, pass, "NetworkPolicy", err)
		}
		if err := r.deleteIfOwned(ctx, env, check); err != nil {
			return r.deleteFailed(env, pass, "NetworkPolicy", err)
		}
		return nil
	}
	// Only on-demand environments have an orchestrator that needs the API
	// server. A protected fleet's pods do, for the access check: they get the
	// rule of the orchestrator's policy, which is built only to be copied.
	// Default-deny comes first, so a failure to read the API server's
	// addresses never leaves the fleet without it: the check then cannot reach
	// the API server and fails closed until a later pass applies its policy.
	if env.Spec.OnDemand == nil {
		if err := r.apply(ctx, env, egress); err != nil {
			return r.applyFailed(env, pass, "NetworkPolicy", err)
		}
		keep, err := r.needsRunnerAccess(ctx, env)
		if err != nil {
			return r.applyFailed(env, pass, "NetworkPolicy", err)
		}
		if keep {
			obj, err := r.reachableAPIServerNetworkPolicy(ctx, env)
			if err != nil {
				return r.applyFailed(env, pass, "NetworkPolicy", err)
			}
			if err := r.apply(ctx, env, builders.AccessCheckNetworkPolicy(env, obj)); err != nil {
				return r.applyFailed(env, pass, "NetworkPolicy", err)
			}
		} else if err := r.deleteIfOwned(ctx, env, check); err != nil {
			return r.deleteFailed(env, pass, "NetworkPolicy", err)
		}
		if err := r.deleteIfOwned(ctx, env, apiServer); err != nil {
			return r.deleteFailed(env, pass, "NetworkPolicy", err)
		}
		return nil
	}
	obj, err := r.reachableAPIServerNetworkPolicy(ctx, env)
	if err != nil {
		return r.applyFailed(env, pass, "NetworkPolicy", err)
	}
	if err := r.apply(ctx, env, obj); err != nil {
		return r.applyFailed(env, pass, "NetworkPolicy", err)
	}
	// The pods that run the access check reach the API server too; a warm
	// pool's on-demand pods stay without the route.
	keep, err := r.needsRunnerAccess(ctx, env)
	if err != nil {
		return r.applyFailed(env, pass, "NetworkPolicy", err)
	}
	if keep {
		if err := r.apply(ctx, env, builders.AccessCheckNetworkPolicy(env, obj)); err != nil {
			return r.applyFailed(env, pass, "NetworkPolicy", err)
		}
	} else if err := r.deleteIfOwned(ctx, env, check); err != nil {
		return r.deleteFailed(env, pass, "NetworkPolicy", err)
	}
	if err := r.apply(ctx, env, egress); err != nil {
		return r.applyFailed(env, pass, "NetworkPolicy", err)
	}
	return nil
}

// apiServerNetworkPolicy builds the orchestrator's API server policy from the
// configured endpoints, or from default/kubernetes when none are configured.
func (r *ClaudeEnvironmentReconciler) apiServerNetworkPolicy(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment) (*networkingv1.NetworkPolicy, error) {
	if configured := r.apiServerEndpoints(); len(configured) > 0 {
		return builders.APIServerNetworkPolicyFromAddrPorts(env, configured), nil
	}
	endpoints := &corev1.Endpoints{} //nolint:staticcheck // the ruled design reads the single default/kubernetes object
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: metav1.NamespaceDefault, Name: "kubernetes"}, endpoints); err != nil {
		return nil, fmt.Errorf("read API server endpoints: %w", err)
	}
	return builders.APIServerNetworkPolicy(env, endpoints), nil
}

// reachableAPIServerNetworkPolicy is apiServerNetworkPolicy, refused when it
// would allow no address or port.
func (r *ClaudeEnvironmentReconciler) reachableAPIServerNetworkPolicy(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment) (*networkingv1.NetworkPolicy, error) {
	obj, err := r.apiServerNetworkPolicy(ctx, env)
	if err != nil {
		return nil, err
	}
	if len(obj.Spec.Egress[0].To) == 0 || len(obj.Spec.Egress[0].Ports) == 0 {
		return nil, fmt.Errorf("read API server endpoints: default/kubernetes lists no addresses or ports")
	}
	return obj, nil
}

func (r *ClaudeEnvironmentReconciler) resolveSecret(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass) (*corev1.Secret, bool, error) {
	ref := env.Spec.EnvironmentSecretRef
	secret := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: env.Namespace}, secret)
	switch {
	case apierrors.IsNotFound(err):
		msg := fmt.Sprintf("Secret %q not found", ref.Name)
		pass.set(selfhostedv1alpha1.ConditionSecretFound, metav1.ConditionFalse, selfhostedv1alpha1.ReasonSecretMissing, msg)
		r.Recorder.Event(env, corev1.EventTypeWarning, selfhostedv1alpha1.ReasonSecretMissing, msg)
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	if len(secret.Data[ref.Key]) == 0 {
		msg := fmt.Sprintf("Secret %q has no key %q", ref.Name, ref.Key)
		pass.set(selfhostedv1alpha1.ConditionSecretFound, metav1.ConditionFalse, selfhostedv1alpha1.ReasonSecretKeyMissing, msg)
		r.Recorder.Event(env, corev1.EventTypeWarning, selfhostedv1alpha1.ReasonSecretKeyMissing, msg)
		return nil, false, nil
	}
	pass.set(selfhostedv1alpha1.ConditionSecretFound, metav1.ConditionTrue, selfhostedv1alpha1.ReasonSecretFound, "")
	return secret, true, nil
}

// reportAccessList publishes whether the environment restricts who may use it,
// and degrades it when the access list is missing, holds lines that are not
// account IDs, or can be bypassed through another environment in the namespace
// that uses the same key. It only reports: the spawn-runner hook, the access
// check in the runner pods of a fixed fleet or a warm pool, the ClaudeRunner
// controller and reconcileLocks make the decisions, from an uncached read.
func (r *ClaudeEnvironmentReconciler) reportAccessList(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass) error {
	if env.Spec.Authorization == nil {
		meta.RemoveStatusCondition(&env.Status.Conditions, selfhostedv1alpha1.ConditionAccessRestricted)
		return nil
	}
	enforced := authz.Enforced(env)
	// A protected fleet is restricted only once every runner pod runs the
	// check. The pods are counted first, so no return path of the pass keeps
	// or stores True without the count.
	unchecked := 0
	if enforced && builders.RunsAccessCheck(env) && env.Spec.Fixed != nil {
		n, total, err := r.uncheckedRunnerPods(ctx, env)
		if err != nil {
			pass.set(selfhostedv1alpha1.ConditionAccessRestricted, metav1.ConditionFalse, selfhostedv1alpha1.ReasonAccessCheckPending,
				"the runner pods could not be counted, so some may not run the access check yet")
			return err
		}
		if n > 0 {
			pass.set(selfhostedv1alpha1.ConditionAccessRestricted, metav1.ConditionFalse, selfhostedv1alpha1.ReasonAccessCheckPending,
				fmt.Sprintf("%d of %d runner pods do not run the access check yet", n, total))
		}
		unchecked = n
	}
	list, err := authz.Load(ctx, r.Client, env)
	if err != nil {
		return err
	}
	sharers, err := r.environmentsSharingKey(ctx, env)
	if err != nil {
		return err
	}
	if len(sharers) > 0 {
		key := env.Spec.EnvironmentSecretRef
		pass.degradeOnce(r.Recorder, env, selfhostedv1alpha1.ReasonEnvironmentKeyShared, fmt.Sprintf(
			"Secret %q key %q is also the environment key of %s, which this access list does not restrict: sessions refused here can run there",
			key.Name, key.Key, sharerNames(sharers)))
	}
	ref := env.Spec.Authorization.AllowedAccountsFrom.ConfigMapKeyRef
	switch {
	case list.Missing != "" && enforced:
		pass.degradeOnce(r.Recorder, env, selfhostedv1alpha1.ReasonAccessListMissing, list.Missing+": every session is refused")
	case list.Missing != "":
		pass.degradeOnce(r.Recorder, env, selfhostedv1alpha1.ReasonAccessListMissing, list.Missing)
	case len(list.InvalidLines) > 0:
		pass.degradeOnce(r.Recorder, env, selfhostedv1alpha1.ReasonAccessListInvalid,
			fmt.Sprintf("ConfigMap %q key %q: %s", ref.Name, ref.Key, invalidLines(list.InvalidLines)))
	}
	noun := "accounts"
	if list.Len() == 1 {
		noun = "account"
	}
	msg := fmt.Sprintf("%d %s allowed by ConfigMap %q key %q", list.Len(), noun, ref.Name, ref.Key)
	// authorization.refusal has no effect on a fixed fleet, which has no
	// spawn hook.
	if enforced && env.Spec.Fixed == nil && env.Spec.Authorization.Refusal == selfhostedv1alpha1.RefusalInSession {
		msg += "; refusals are shown in the session"
	}
	switch {
	case builders.RunsAccessCheck(env) && r.hookImage() == "":
		// The check is installed from the operator's image (see reconcileFixed
		// and the ClaudeRunner controller's standby pods).
		msg += "; no new pod starts with the check until the operator's hook image is set"
	case builders.RunsAccessCheck(env) && env.Spec.Fixed != nil:
		msg += "; the check runs in the runner pods"
	case builders.RunsAccessCheck(env):
		msg += "; the check runs in standby runner pods"
	}
	switch {
	case enforced && unchecked > 0:
		// AccessCheckPending was set above.
	case enforced:
		pass.set(selfhostedv1alpha1.ConditionAccessRestricted, metav1.ConditionTrue, selfhostedv1alpha1.ReasonAccessListEnforced, msg)
	default:
		pass.set(selfhostedv1alpha1.ConditionAccessRestricted, metav1.ConditionFalse, selfhostedv1alpha1.ReasonAccessListAudited,
			msg+"; audit mode refuses nobody")
	}
	return nil
}

// environmentsSharingKey names the other ClaudeEnvironments in the namespace
// that register runners with the same environment key, meaning the same Secret
// and key, without being held to the same access list. Their runners serve the
// same Anthropic environment, so a session this list refuses stays in its queue
// and can run there. Only what the namespace shows is seen: a copy of the key
// in another Secret, namespace or cluster is not.
func (r *ClaudeEnvironmentReconciler) environmentsSharingKey(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment) ([]string, error) {
	list := &selfhostedv1alpha1.ClaudeEnvironmentList{}
	if err := r.List(ctx, list, client.InNamespace(env.Namespace),
		client.MatchingFields{indexSecretName: env.Spec.EnvironmentSecretRef.Name}); err != nil {
		return nil, err
	}
	var names []string
	for i := range list.Items {
		other := &list.Items[i]
		if other.Name == env.Name || !other.DeletionTimestamp.IsZero() ||
			other.Spec.EnvironmentSecretRef != env.Spec.EnvironmentSecretRef ||
			equality.Semantic.DeepEqual(other.Spec.Authorization, env.Spec.Authorization) {
			continue
		}
		names = append(names, other.Name)
	}
	slices.Sort(names)
	return names, nil
}

// sharerNames renders `ClaudeEnvironment "a"` or `ClaudeEnvironments "a", "b"`,
// naming at most maxReportedSharers.
func sharerNames(names []string) string {
	shown := names[:min(len(names), maxReportedSharers)]
	quoted := make([]string, 0, len(shown))
	for _, n := range shown {
		quoted = append(quoted, fmt.Sprintf("%q", n))
	}
	out := "ClaudeEnvironment " + quoted[0]
	if len(names) > 1 {
		out = "ClaudeEnvironments " + strings.Join(quoted, ", ")
	}
	if more := len(names) - len(shown); more > 0 {
		out += fmt.Sprintf(" and %d more", more)
	}
	return out
}

// protectedSiblings maps a ClaudeEnvironment to the other environments in its
// namespace that have an access list, so they check at once whether the changed
// environment shares their key.
func (r *ClaudeEnvironmentReconciler) protectedSiblings(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &selfhostedv1alpha1.ClaudeEnvironmentList{}
	if err := r.List(ctx, list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		if list.Items[i].Name != obj.GetName() && list.Items[i].Spec.Authorization != nil {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
	}
	return reqs
}

// invalidLines says which lines of an access list are ignored, naming at most
// maxReportedLines. The lines' text is never reported: a mistyped entry is
// often an email address.
func invalidLines(lines []int) string {
	if len(lines) == 1 {
		return fmt.Sprintf("line %d is not an account ID (user_...) and is ignored", lines[0])
	}
	shown := lines[:min(len(lines), maxReportedLines)]
	parts := make([]string, 0, len(shown))
	for _, n := range shown {
		parts = append(parts, fmt.Sprint(n))
	}
	out := "lines " + strings.Join(parts, ", ")
	if more := len(lines) - len(shown); more > 0 {
		out += fmt.Sprintf(" and %d more", more)
	}
	return out + " are not account IDs (user_...) and are ignored"
}

// runnerExecPathEnv is the runner's variable for --exec-path.
const runnerExecPathEnv = "SELF_HOSTED_RUNNER_EXEC_PATH"

// reportAccessCheckBypass degrades an environment whose runner pods run the
// access check while its lifecycle hooks hold a command hook or runner.env
// sets the runner's exec path. Both ask the runner to start something other
// than Claude; the runner ignores them once the check is its --exec-path, so
// the check still runs, but what was asked for does not.
func (r *ClaudeEnvironmentReconciler) reportAccessCheckBypass(env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass, configMaps []*corev1.ConfigMap) {
	const fix = "use runner.wrapperScript to run a program around Claude"
	if hooks := env.Spec.Runner.LifecycleHooks; hooks != nil {
		for _, cm := range configMaps {
			if cm.Name != hooks.Name {
				continue
			}
			_, inData := cm.Data["command"]
			_, inBinary := cm.BinaryData["command"]
			if inData || inBinary {
				pass.degradeOnce(r.Recorder, env, selfhostedv1alpha1.ReasonAccessCheckBypassed, fmt.Sprintf(
					"the command hook in lifecycle hooks ConfigMap %q is ignored: the runner starts the access check instead; %s", cm.Name, fix))
			}
		}
	}
	if slices.ContainsFunc(env.Spec.Runner.Env, func(e corev1.EnvVar) bool { return e.Name == runnerExecPathEnv }) {
		pass.degradeOnce(r.Recorder, env, selfhostedv1alpha1.ReasonAccessCheckBypassed,
			runnerExecPathEnv+" in runner.env is ignored: the runner starts the access check instead; "+fix)
	}
}

// configMapRefs lists the ConfigMaps a runner spec references, with the key a
// wrapper script must contain ("" when any content is fine).
func configMapRefs(r selfhostedv1alpha1.RunnerSpec) map[string]string {
	refs := map[string]string{}
	add := func(name, key string) {
		if existing, ok := refs[name]; ok && existing != "" {
			return
		}
		refs[name] = key
	}
	if r.LifecycleHooks != nil {
		add(r.LifecycleHooks.Name, "")
	}
	if r.WrapperScript != nil {
		add(r.WrapperScript.Name, r.WrapperScript.Key)
	}
	if r.HostConfig != nil {
		add(r.HostConfig.Name, "")
	}
	return refs
}

func (r *ClaudeEnvironmentReconciler) resolveConfigMaps(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass) ([]*corev1.ConfigMap, bool, error) {
	var out []*corev1.ConfigMap
	ok := true
	refs := configMapRefs(env.Spec.Runner)
	names := make([]string, 0, len(refs))
	for n := range refs {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, name := range names {
		requiredKey := refs[name]
		cm := &corev1.ConfigMap{}
		err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: env.Namespace}, cm)
		switch {
		case apierrors.IsNotFound(err):
			msg := fmt.Sprintf("ConfigMap %q not found", name)
			pass.degradeOnce(r.Recorder, env, selfhostedv1alpha1.ReasonConfigMapMissing, msg)
			ok = false
			continue
		case err != nil:
			return nil, false, err
		}
		if requiredKey != "" {
			if _, has := cm.Data[requiredKey]; !has {
				if _, hasBin := cm.BinaryData[requiredKey]; !hasBin {
					msg := fmt.Sprintf("ConfigMap %q has no key %q", name, requiredKey)
					pass.degradeOnce(r.Recorder, env, selfhostedv1alpha1.ReasonConfigMapMissing, msg)
					ok = false
					continue
				}
			}
		}
		out = append(out, cm)
	}
	return out, ok, nil
}

func (r *ClaudeEnvironmentReconciler) reconcileFixed(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass, secret *corev1.Secret, configMaps []*corev1.ConfigMap) (ctrl.Result, error) {
	hash := builders.ConfigHash(env, secret, configMaps)
	pass.set(selfhostedv1alpha1.ConditionSecretOnRunners, metav1.ConditionTrue, selfhostedv1alpha1.ReasonFixedModeSecretOnPods,
		"fixed mode mounts the environment secret on every runner pod; prefer onDemand for production")

	desired := int32(1)
	if env.Spec.Fixed.Replicas != nil {
		desired = *env.Spec.Fixed.Replicas
	}

	// A protected fleet without the check would serve everyone, so without the
	// operator's image to install it from, the fleet does not run at all.
	protected := builders.RunsAccessCheck(env)
	if protected && r.hookImage() == "" {
		name := builders.FixedWorkloadName(env)
		for _, workload := range []client.Object{
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace}},
			&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace}},
		} {
			if err := r.deleteIfOwned(ctx, env, workload); err != nil {
				return ctrl.Result{}, err
			}
		}
		env.Status.Fixed = nil
		// The runner RBAC still follows the environment, so nothing it no
		// longer needs waits for the image. It comes first, so that a failure
		// is what the condition shows and the image is otherwise.
		if err := r.reconcileRunnerRBAC(ctx, env, pass); err != nil {
			return ctrl.Result{}, err
		}
		msg := hookImageUnsetMessage + "; a fixed fleet with an access list does not run without it"
		pass.set(selfhostedv1alpha1.ConditionFleetAvailable, metav1.ConditionFalse, selfhostedv1alpha1.ReasonHookImageUnset, msg)
		pass.degradeOnce(r.Recorder, env, selfhostedv1alpha1.ReasonHookImageUnset, msg)
		return ctrl.Result{RequeueAfter: requeueAfterUserFix}, nil
	}
	if err := r.reconcileRunnerRBAC(ctx, env, pass); err != nil {
		env.Status.Fixed = nil
		return ctrl.Result{}, err
	}

	var available bool
	if env.Spec.Fixed.PersistentWorkspace != nil {
		sts := builders.FixedStatefulSet(env, hash, builders.HostConfigKeys(env, configMaps))
		want := sts.Spec.Template.Spec.ServiceAccountName
		err := r.apply(ctx, env, sts)
		if err == nil {
			err = r.clearLeftoverServiceAccount(ctx, sts, want, &sts.Spec.Template.Spec)
		}
		if err != nil {
			env.Status.Fixed = nil
			return ctrl.Result{}, r.applyFailed(env, pass, "StatefulSet", err)
		}
		if err := r.deleteIfOwned(ctx, env, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: sts.Name, Namespace: sts.Namespace}}); err != nil {
			return ctrl.Result{}, err
		}
		available = sts.Status.ObservedGeneration == sts.Generation && sts.Status.ReadyReplicas >= desired
		env.Status.Fixed = &selfhostedv1alpha1.FixedFleetStatus{Replicas: sts.Status.Replicas, ReadyReplicas: sts.Status.ReadyReplicas, UpdatedReplicas: sts.Status.UpdatedReplicas}
	} else {
		dep := builders.FixedDeployment(env, hash, builders.HostConfigKeys(env, configMaps))
		if protected {
			tpl := &dep.Spec.Template
			if err := builders.WithAccessCheck(&tpl.ObjectMeta, &tpl.Spec, env, r.hookImage()); err != nil {
				env.Status.Fixed = nil
				return ctrl.Result{}, r.applyFailed(env, pass, "Deployment", err)
			}
		}
		want := dep.Spec.Template.Spec.ServiceAccountName
		err := r.apply(ctx, env, dep)
		if err == nil {
			err = r.clearLeftoverServiceAccount(ctx, dep, want, &dep.Spec.Template.Spec)
		}
		if err != nil {
			env.Status.Fixed = nil
			return ctrl.Result{}, r.applyFailed(env, pass, "Deployment", err)
		}
		if err := r.deleteIfOwned(ctx, env, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: dep.Name, Namespace: dep.Namespace}}); err != nil {
			return ctrl.Result{}, err
		}
		available = deploymentAvailable(dep)
		env.Status.Fixed = &selfhostedv1alpha1.FixedFleetStatus{Replicas: dep.Status.Replicas, ReadyReplicas: dep.Status.ReadyReplicas, UpdatedReplicas: dep.Status.UpdatedReplicas}
	}

	if err := r.deleteOrchestratorObjects(ctx, env); err != nil {
		return ctrl.Result{}, err
	}

	if available {
		pass.set(selfhostedv1alpha1.ConditionFleetAvailable, metav1.ConditionTrue, selfhostedv1alpha1.ReasonWorkloadAvailable, "")
	} else {
		pass.set(selfhostedv1alpha1.ConditionFleetAvailable, metav1.ConditionFalse, selfhostedv1alpha1.ReasonWorkloadUnavailable, "runner workload is not yet available")
	}

	if err := r.checkRunnerPods(ctx, env, pass); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: resyncPeriod}, nil
}

// leftoverServiceAccountPatch removes both the pod template's
// serviceAccountName and its deprecated alias serviceAccount.
var leftoverServiceAccountPatch = []byte(`{"spec":{"template":{"spec":{"serviceAccountName":null,"serviceAccount":null}}}}`)

// clearLeftoverServiceAccount removes the ServiceAccount that a fleet
// workload's pod template still names after an apply whose template, want,
// names none. Earlier versions applied serviceAccountName without its
// deprecated alias serviceAccount, which the API server fills in and no apply
// owns. When the name was then removed from the environment, the alias stayed
// and the API server read it back as the name, so the pods kept running as
// that ServiceAccount. That state is told apart by its ownership: no field
// manager other than the operator's own owns either field. A name another
// manager set, kubectl or a GitOps tool, is left alone. obj holds the apply's
// response and spec the spec of its pod template.
func (r *ClaudeEnvironmentReconciler) clearLeftoverServiceAccount(ctx context.Context, obj client.Object, want string, spec *corev1.PodSpec) error {
	if want != "" || spec.ServiceAccountName == "" || templateServiceAccountOwned(obj.GetManagedFields()) {
		return nil
	}
	left := spec.ServiceAccountName
	if err := r.Patch(ctx, obj, client.RawPatch(types.MergePatchType, leftoverServiceAccountPatch),
		client.FieldOwner(selfhostedv1alpha1.FieldOwner)); err != nil {
		return fmt.Errorf("remove the ServiceAccount left in the pod template: %w", err)
	}
	logf.FromContext(ctx).Info("Removed a ServiceAccount the environment no longer names from the runner pod template",
		"workload", obj.GetName(), "serviceAccount", left)
	return nil
}

// templateServiceAccountOwned reports whether a field manager other than the
// operator's own owns the pod template's serviceAccountName or serviceAccount
// in a workload's managed fields. The operator's own entries do not count,
// whatever their operation: the apply that comes before this check names no
// ServiceAccount, so a field the operator's manager still owns is a leftover
// by definition. An entry of another manager that cannot be read counts as
// owning them, so nothing is removed on a guess.
func templateServiceAccountOwned(entries []metav1.ManagedFieldsEntry) bool {
	for _, e := range entries {
		if e.FieldsV1 == nil || e.Manager == selfhostedv1alpha1.FieldOwner {
			continue
		}
		var fields struct {
			Spec struct {
				Template struct {
					Spec map[string]json.RawMessage `json:"f:spec"`
				} `json:"f:template"`
			} `json:"f:spec"`
		}
		if err := json.Unmarshal(e.FieldsV1.GetRawBytes(), &fields); err != nil {
			return true
		}
		spec := fields.Spec.Template.Spec
		if _, ok := spec["f:serviceAccountName"]; ok {
			return true
		}
		if _, ok := spec["f:serviceAccount"]; ok {
			return true
		}
	}
	return false
}

// uncheckedRunnerPods counts the environment's fleet pods that are not being
// deleted, and those of them that do not run the access check with the
// environment's current settings: for instance the pods of a rollout still
// under way, which serve every account, or run the check in Audit mode or
// against another list. The pod of a ClaudeRunner is not a fleet pod.
func (r *ClaudeEnvironmentReconciler) uncheckedRunnerPods(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment) (unchecked, total int, err error) {
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(env.Namespace), client.MatchingLabels(builders.RunnerSelectorLabels(env))); err != nil {
		return 0, 0, err
	}
	for i := range pods.Items {
		if !pods.Items[i].DeletionTimestamp.IsZero() || controlledByRunner(&pods.Items[i]) {
			continue
		}
		total++
		if !builders.RunsCurrentAccessCheck(&pods.Items[i], env) {
			unchecked++
		}
	}
	return unchecked, total, nil
}

// controlledByRunner reports whether a ClaudeRunner controls pod. Such a pod
// carries the same runner labels as a fleet pod, for instance the standby pod
// a warm pool leaves when its environment becomes a fixed fleet, but it is
// that runner's pod: the ClaudeRunner controller handles it.
func controlledByRunner(pod *corev1.Pod) bool {
	owner := metav1.GetControllerOf(pod)
	return owner != nil && owner.Kind == "ClaudeRunner" &&
		schema.FromAPIVersionAndKind(owner.APIVersion, owner.Kind).Group == selfhostedv1alpha1.GroupVersion.Group
}

func (r *ClaudeEnvironmentReconciler) reconcileOnDemand(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass, secret *corev1.Secret) (ctrl.Result, error) {
	pass.set(selfhostedv1alpha1.ConditionSecretOnRunners, metav1.ConditionFalse, selfhostedv1alpha1.ReasonOnDemandSecretOnOrchestrator,
		"the environment secret is mounted only on the orchestrator; runners receive single-use work orders")

	name := builders.FixedWorkloadName(env)
	for _, stale := range []client.Object{
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace}},
		&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: env.Namespace}},
	} {
		if err := r.deleteIfOwned(ctx, env, stale); err != nil {
			return ctrl.Result{}, err
		}
	}

	if r.hookImage() == "" {
		env.Status.OnDemand = nil
		// The runner RBAC still follows the environment, so nothing it no
		// longer needs waits for the image. It comes first, so that a failure
		// is what the condition shows and the image is otherwise.
		if err := r.reconcileRunnerRBAC(ctx, env, pass); err != nil {
			return ctrl.Result{}, err
		}
		msg := hookImageUnsetMessage
		pass.set(selfhostedv1alpha1.ConditionFleetAvailable, metav1.ConditionFalse, selfhostedv1alpha1.ReasonHookImageUnset, msg)
		pass.degradeOnce(r.Recorder, env, selfhostedv1alpha1.ReasonHookImageUnset, msg)
		return ctrl.Result{RequeueAfter: requeueAfterUserFix}, nil
	}

	if err := r.applyOrchestratorRBAC(ctx, env, pass); err != nil {
		env.Status.OnDemand = nil
		return ctrl.Result{}, err
	}
	if err := r.reconcileRunnerRBAC(ctx, env, pass); err != nil {
		env.Status.OnDemand = nil
		return ctrl.Result{}, err
	}
	dep := builders.OrchestratorDeployment(env, builders.OrchestratorConfigHash(env, secret, r.hookImage()), r.hookImage())
	if err := r.apply(ctx, env, dep); err != nil {
		env.Status.OnDemand = nil
		return ctrl.Result{}, r.applyFailed(env, pass, "Deployment", err)
	}
	if err := r.reconcileOrchestratorPDB(ctx, env, pass); err != nil {
		env.Status.OnDemand = nil
		return ctrl.Result{}, err
	}

	if deploymentAvailable(dep) {
		pass.set(selfhostedv1alpha1.ConditionFleetAvailable, metav1.ConditionTrue, selfhostedv1alpha1.ReasonWorkloadAvailable, "")
	} else {
		pass.set(selfhostedv1alpha1.ConditionFleetAvailable, metav1.ConditionFalse, selfhostedv1alpha1.ReasonOrchestratorUnavailable, "orchestrator deployment is not yet available")
	}

	counts, err := r.countRunners(ctx, env)
	if err != nil {
		return ctrl.Result{}, err
	}
	counts.OrchestratorReadyReplicas = dep.Status.ReadyReplicas
	env.Status.OnDemand = &counts
	if err := r.sweepOrphanedWorkOrders(ctx, env); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: resyncPeriod}, nil
}

// sweepOrphanedWorkOrders deletes work-order Secrets that no ClaudeRunner
// references once the spawn deadline has passed, so a hook crash between its
// two creates cannot leave a live JWT behind. Only Secrets the hook made for
// this environment qualify: both operator labels, the work-order name suffix
// and the environment as controller owner. The environment key Secret is never
// deleted, whatever it is named or labelled.
func (r *ClaudeEnvironmentReconciler) sweepOrphanedWorkOrders(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment) error {
	secrets := &corev1.SecretList{}
	if err := r.List(ctx, secrets, client.InNamespace(env.Namespace),
		client.MatchingLabels{selfhostedv1alpha1.LabelEnvironment: env.Name}, client.HasLabels{selfhostedv1alpha1.LabelOrderID}); err != nil {
		return err
	}
	runners := &selfhostedv1alpha1.ClaudeRunnerList{}
	if err := r.List(ctx, runners, client.InNamespace(env.Namespace), client.MatchingLabels{selfhostedv1alpha1.LabelEnvironment: env.Name}); err != nil {
		return err
	}
	referenced := map[string]bool{}
	for i := range runners.Items {
		referenced[runners.Items[i].Spec.WorkOrderSecretRef.Name] = true
	}
	deadline := workOrderSweepAge(env)
	for i := range secrets.Items {
		s := &secrets.Items[i]
		if s.Name == env.Spec.EnvironmentSecretRef.Name || !strings.HasSuffix(s.Name, selfhostedv1alpha1.WorkOrderSecretSuffix) ||
			!metav1.IsControlledBy(s, env) || referenced[s.Name] {
			continue
		}
		if r.now().Sub(s.CreationTimestamp.Time) < deadline {
			continue
		}
		// The cached runner list can lag a redelivery that reused this Secret,
		// so confirm against the API server that no ClaudeRunner (named after
		// the order ID) exists before deleting.
		key := types.NamespacedName{Name: strings.TrimSuffix(s.Name, selfhostedv1alpha1.WorkOrderSecretSuffix), Namespace: s.Namespace}
		err := r.Reader.Get(ctx, key, &selfhostedv1alpha1.ClaudeRunner{})
		if err == nil {
			continue
		}
		if !apierrors.IsNotFound(err) {
			return err
		}
		// The preconditions keep a stale cached copy from deleting a Secret
		// that was recreated or handed to a ClaudeRunner since.
		if err := r.Delete(ctx, s, client.Preconditions{UID: &s.UID, ResourceVersion: &s.ResourceVersion}); err != nil {
			if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
				continue
			}
			return err
		}
		r.Recorder.Event(env, corev1.EventTypeNormal, selfhostedv1alpha1.ReasonOrphanedWorkOrderDeleted, "deleted unreferenced work-order Secret "+s.Name)
	}
	return nil
}

// workOrderSweepAge is how old an unreferenced work-order Secret must be
// before the sweep deletes it: the longer of the spawn deadline and the hook
// timeout, each with its default when unset, so a hook still inside its
// timeout never loses its Secret before it creates the ClaudeRunner.
func workOrderSweepAge(env *selfhostedv1alpha1.ClaudeEnvironment) time.Duration {
	hook := int32(defaultHookTimeoutSeconds)
	if t := env.Spec.OnDemand.Orchestrator.HookTimeoutSeconds; t > 0 {
		hook = t
	}
	return time.Duration(max(spawnSeconds(env), hook)) * time.Second
}

func (r *ClaudeEnvironmentReconciler) applyOrchestratorRBAC(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass) error {
	for _, obj := range []client.Object{
		builders.OrchestratorServiceAccount(env), builders.OrchestratorRole(env), builders.OrchestratorRoleBinding(env),
	} {
		if err := r.apply(ctx, env, obj); err != nil {
			return r.applyFailed(env, pass, obj.GetObjectKind().GroupVersionKind().Kind, err)
		}
	}
	return nil
}

// needsRunnerAccess reports whether the pods that run the access check need
// their ServiceAccount, Role, RoleBinding and NetworkPolicy: while the
// environment has an access list and either runs the check
// (builders.RunsAccessCheck) or still has a standby runner that has not
// ended. A standby runner's pod keeps the check when minIdle drops to 0, so
// its rights stay until it ends. The environment is reconciled when one of its
// runners changes phase or is deleted.
func (r *ClaudeEnvironmentReconciler) needsRunnerAccess(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment) (bool, error) {
	if env.Spec.Authorization == nil {
		return false, nil
	}
	if builders.RunsAccessCheck(env) {
		return true, nil
	}
	if env.Spec.OnDemand == nil {
		return false, nil
	}
	list := &selfhostedv1alpha1.ClaudeRunnerList{}
	if err := r.List(ctx, list, client.InNamespace(env.Namespace), client.MatchingLabels{selfhostedv1alpha1.LabelEnvironment: env.Name}); err != nil {
		return false, fmt.Errorf("list standby runners: %w", err)
	}
	for i := range list.Items {
		if list.Items[i].Spec.Standby && !list.Items[i].Status.Phase.IsTerminal() {
			return true, nil
		}
	}
	return false, nil
}

// reconcileRunnerRBAC gives the pods that run the access check their
// ServiceAccount, Role and RoleBinding while needsRunnerAccess holds, and
// otherwise removes the ones the environment owns. The ServiceAccount is the
// operator's only while the pod template names none of its own; one left from
// before is removed.
func (r *ClaudeEnvironmentReconciler) reconcileRunnerRBAC(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass) error {
	om := metav1.ObjectMeta{Name: builders.RunnerRBACName(env), Namespace: env.Namespace}
	keep, err := r.needsRunnerAccess(ctx, env)
	if err != nil {
		return err
	}
	if !keep {
		for _, o := range []struct {
			kind string
			obj  client.Object
		}{{"RoleBinding", &rbacv1.RoleBinding{ObjectMeta: om}}, {"Role", &rbacv1.Role{ObjectMeta: om}}, {"ServiceAccount", &corev1.ServiceAccount{ObjectMeta: om}}} {
			if err := r.deleteIfOwned(ctx, env, o.obj); err != nil {
				return r.deleteFailed(env, pass, o.kind, err)
			}
		}
		return nil
	}
	objs := []client.Object{builders.RunnerRole(env), builders.RunnerRoleBinding(env)}
	if sa := builders.RunnerServiceAccount(env); sa != nil {
		objs = append([]client.Object{sa}, objs...)
	} else if err := r.deleteIfOwned(ctx, env, &corev1.ServiceAccount{ObjectMeta: om}); err != nil {
		return r.deleteFailed(env, pass, "ServiceAccount", err)
	}
	for _, obj := range objs {
		if err := r.apply(ctx, env, obj); err != nil {
			return r.applyFailed(env, pass, obj.GetObjectKind().GroupVersionKind().Kind, err)
		}
	}
	return nil
}

// reconcileOrchestratorPDB keeps a PodDisruptionBudget on the orchestrator
// while it runs two or more replicas and removes it otherwise, so a single
// replica never carries a budget that would block every drain.
func (r *ClaudeEnvironmentReconciler) reconcileOrchestratorPDB(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass) error {
	if builders.OrchestratorNeedsPDB(env) {
		pdb := builders.OrchestratorPodDisruptionBudget(env)
		if err := r.apply(ctx, env, pdb); err != nil {
			return r.applyFailed(env, pass, "PodDisruptionBudget", err)
		}
		return nil
	}
	return r.deleteIfOwned(ctx, env, &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: builders.OrchestratorName(env), Namespace: env.Namespace}})
}

// deploymentAvailable reports whether the Deployment's current generation is Available.
func deploymentAvailable(dep *appsv1.Deployment) bool {
	for _, c := range dep.Status.Conditions {
		if c.Type == appsv1.DeploymentAvailable && c.Status == corev1.ConditionTrue {
			return dep.Status.ObservedGeneration == dep.Generation
		}
	}
	return false
}

func (r *ClaudeEnvironmentReconciler) countRunners(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment) (selfhostedv1alpha1.OnDemandStatus, error) {
	list := &selfhostedv1alpha1.ClaudeRunnerList{}
	if err := r.List(ctx, list, client.InNamespace(env.Namespace), client.MatchingLabels{selfhostedv1alpha1.LabelEnvironment: env.Name}); err != nil {
		return selfhostedv1alpha1.OnDemandStatus{}, err
	}
	var st selfhostedv1alpha1.OnDemandStatus
	for i := range list.Items {
		switch list.Items[i].Status.Phase {
		case selfhostedv1alpha1.RunnerRunning:
			st.RunningRunners++
		case "", selfhostedv1alpha1.RunnerPending:
			st.PendingRunners++
		}
	}
	return st, nil
}

// deleteOrchestratorObjects removes on-demand objects after a switch to fixed mode.
func (r *ClaudeEnvironmentReconciler) deleteOrchestratorObjects(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment) error {
	name := builders.OrchestratorName(env)
	om := metav1.ObjectMeta{Name: name, Namespace: env.Namespace}
	for _, obj := range []client.Object{
		&policyv1.PodDisruptionBudget{ObjectMeta: om}, &appsv1.Deployment{ObjectMeta: om}, &rbacv1.RoleBinding{ObjectMeta: om}, &rbacv1.Role{ObjectMeta: om}, &corev1.ServiceAccount{ObjectMeta: om},
	} {
		if err := r.deleteIfOwned(ctx, env, obj); err != nil {
			return err
		}
	}
	return nil
}

// applyFailed marks the fleet unavailable when the runner workload could not be
// applied, so a stale FleetAvailable=True never reports the new generation as
// Ready. The error is returned for a backoff requeue. The message carries the
// API error only: the workload objects reference the Secret by name and never
// hold its value.
func (r *ClaudeEnvironmentReconciler) applyFailed(env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass, kind string, err error) error {
	return r.workloadFailed(env, pass, selfhostedv1alpha1.ReasonWorkloadApplyFailed, "apply", kind, err)
}

// deleteFailed is applyFailed for an object of kind the environment no longer
// needs and could not delete, with its own reason.
func (r *ClaudeEnvironmentReconciler) deleteFailed(env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass, kind string, err error) error {
	return r.workloadFailed(env, pass, selfhostedv1alpha1.ReasonWorkloadDeleteFailed, "delete", kind, err)
}

// workloadFailed reports that the operator could not verb an object of kind,
// on the FleetAvailable condition and in a Warning event with reason, and
// returns err.
func (r *ClaudeEnvironmentReconciler) workloadFailed(env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass, reason, verb, kind string, err error) error {
	msg := fmt.Sprintf("could not %s %s: %s", verb, kind, err.Error())
	if apiReason := apierrors.ReasonForError(err); apiReason != metav1.StatusReasonUnknown {
		msg = fmt.Sprintf("could not %s %s (%s): %s", verb, kind, apiReason, err.Error())
	}
	pass.set(selfhostedv1alpha1.ConditionFleetAvailable, metav1.ConditionFalse, reason, msg)
	r.Recorder.Event(env, corev1.EventTypeWarning, reason, msg)
	return err
}

// checkRunnerPods flags a fleet whose runners exit right after starting.
func (r *ClaudeEnvironmentReconciler) checkRunnerPods(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, pass *statusPass) error {
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(env.Namespace), client.MatchingLabels(builders.RunnerSelectorLabels(env))); err != nil {
		return err
	}
	if failed, msg := detectFailedStart(pods.Items, r.now()); failed {
		pass.degradeOnce(r.Recorder, env, selfhostedv1alpha1.ReasonRunnerFailedStart, msg)
	}
	return nil
}

// apply server-side-applies obj with the environment as controller owner. The
// object is updated in place with the server's response, including status.
func (r *ClaudeEnvironmentReconciler) apply(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, obj client.Object) error {
	if err := controllerutil.SetControllerReference(env, obj, r.Scheme); err != nil {
		return err
	}
	kind := obj.GetObjectKind().GroupVersionKind().Kind
	existing := obj.DeepCopyObject().(client.Object)
	notFound := apierrors.IsNotFound(r.Get(ctx, client.ObjectKeyFromObject(obj), existing))
	//nolint:staticcheck // typed-object server-side apply; the replacement API needs generated apply configurations
	if err := r.Patch(ctx, obj, client.Apply, client.ForceOwnership, client.FieldOwner(selfhostedv1alpha1.FieldOwner)); err != nil {
		return err
	}
	if notFound {
		r.Recorder.Event(env, corev1.EventTypeNormal, selfhostedv1alpha1.ReasonCreated, fmt.Sprintf("created %s %s", kind, obj.GetName()))
	}
	return nil
}

// deleteIfOwned removes a stale workload left behind by a mode switch.
func (r *ClaudeEnvironmentReconciler) deleteIfOwned(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, obj client.Object) error {
	if err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(obj, env) {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, obj))
}

// CacheByObject restricts the manager's Pod informer to pods carrying an
// operator role label, and its ServiceAccount, Role, RoleBinding and NetworkPolicy informers
// to objects carrying the operator's part-of label, so these watches do not
// cache every such object in the cluster. Secrets and ConfigMaps stay
// unfiltered because users name them.
func CacheByObject() (map[client.Object]cache.ByObject, error) {
	role, err := labels.NewRequirement(selfhostedv1alpha1.LabelRole, selection.In,
		[]string{selfhostedv1alpha1.RoleRunner, selfhostedv1alpha1.RoleOrchestrator})
	if err != nil {
		return nil, err
	}
	partOf, err := labels.NewRequirement(selfhostedv1alpha1.LabelPartOf, selection.Equals, []string{selfhostedv1alpha1.PartOfValue})
	if err != nil {
		return nil, err
	}
	operatorOwned := cache.ByObject{Label: labels.NewSelector().Add(*partOf)}
	return map[client.Object]cache.ByObject{
		&corev1.Pod{}:                   {Label: labels.NewSelector().Add(*role)},
		&corev1.ServiceAccount{}:        operatorOwned,
		&rbacv1.Role{}:                  operatorOwned,
		&rbacv1.RoleBinding{}:           operatorOwned,
		&networkingv1.NetworkPolicy{}:   operatorOwned,
		&policyv1.PodDisruptionBudget{}: operatorOwned,
	}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ClaudeEnvironmentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	ctx := context.Background()
	if err := mgr.GetFieldIndexer().IndexField(ctx, &selfhostedv1alpha1.ClaudeEnvironment{}, indexSecretName, func(o client.Object) []string {
		return []string{o.(*selfhostedv1alpha1.ClaudeEnvironment).Spec.EnvironmentSecretRef.Name}
	}); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(ctx, &selfhostedv1alpha1.ClaudeEnvironment{}, indexConfigMapNames, func(o client.Object) []string {
		env := o.(*selfhostedv1alpha1.ClaudeEnvironment)
		refs := configMapRefs(env.Spec.Runner)
		names := make([]string, 0, len(refs)+1)
		for n := range refs {
			names = append(names, n)
		}
		// The access list is watched like the runner's ConfigMaps but is not
		// one of them: it never enters the pod or the config hash.
		if a := env.Spec.Authorization; a != nil && !slices.Contains(names, a.AllowedAccountsFrom.ConfigMapKeyRef.Name) {
			names = append(names, a.AllowedAccountsFrom.ConfigMapKeyRef.Name)
		}
		return names
	}); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&selfhostedv1alpha1.ClaudeEnvironment{}).
		Owns(&appsv1.Deployment{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&rbacv1.Role{}).
		Owns(&rbacv1.RoleBinding{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		Owns(&selfhostedv1alpha1.ClaudeRunner{}, builder.WithPredicates(runnerPhaseChanged())).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.environmentsReferencing(indexSecretName))).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.environmentsReferencing(indexConfigMapNames))).
		Watches(&selfhostedv1alpha1.ClaudeEnvironment{}, handler.EnqueueRequestsFromMapFunc(r.protectedSiblings),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
			name, ok := o.GetLabels()[selfhostedv1alpha1.LabelEnvironment]
			if !ok || o.GetLabels()[selfhostedv1alpha1.LabelRole] != selfhostedv1alpha1.RoleRunner {
				return nil
			}
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: name, Namespace: o.GetNamespace()}}}
		}), builder.WithPredicates(podStatusChanged())).
		Watches(&selfhostedv1alpha1.ClaudeRunnerLock{}, handler.EnqueueRequestsFromMapFunc(environmentOfLock)).
		Named("claudeenvironment").
		Complete(r)
}

func (r *ClaudeEnvironmentReconciler) environmentsReferencing(index string) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		list := &selfhostedv1alpha1.ClaudeEnvironmentList{}
		if err := r.List(ctx, list, client.InNamespace(obj.GetNamespace()), client.MatchingFields{index: obj.GetName()}); err != nil {
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(list.Items))
		for i := range list.Items {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
		return reqs
	}
}
