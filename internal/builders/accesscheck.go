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

package builders

import (
	"encoding/json"
	"errors"
	"path"
	"slices"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/authz"
)

const (
	// AccessCheckMountPath is where the runner container finds the access
	// check its install-access-check init container wrote. It is read-only.
	AccessCheckMountPath = "/etc/claude/access-check"
	// AccessCheckInstallDir is the same volume as the init container sees it.
	AccessCheckInstallDir = "/access-check"
	// AccessCheckName, under AccessCheckMountPath, is the runner's
	// --exec-path: it is started in place of Claude and checks the session.
	AccessCheckName = "check"
	// AccessCheckSettingsName, under AccessCheckMountPath, holds the
	// AccessCheckSettings as JSON.
	AccessCheckSettingsName = "settings.json"
	// AccessCheckIdentityPath is the projected volume that tells the check
	// which pod it runs in and how to reach the API server.
	AccessCheckIdentityPath = "/etc/claude/identity"

	AccessCheckInitContainerName = "install-access-check"
)

// Files of the projected volume at AccessCheckIdentityPath.
const (
	IdentityTokenFile     = "token"
	IdentityCAFile        = "ca.crt"
	IdentityPodNameFile   = "pod-name"
	IdentityPodUIDFile    = "pod-uid"
	IdentityNamespaceFile = "namespace"
)

// AccessCheckSettings is what the access check needs to know about its
// environment. The installer writes it to AccessCheckSettingsName.
type AccessCheckSettings struct {
	// Environment is the ClaudeEnvironment's name.
	Environment string `json:"environment"`
	// ConfigMapName and ConfigMapKey locate the access list in the pod's
	// namespace. The name is never shown to the person.
	ConfigMapName string `json:"configMapName"`
	ConfigMapKey  string `json:"configMapKey"`
	// Audit starts every session and only records the verdict.
	Audit bool `json:"audit,omitempty"`
	// NextProgram is what the check hands over to. Empty means
	// $CLAUDE_RUNNER_CLAUDE_BIN.
	NextProgram string `json:"nextProgram,omitempty"`
	// APIServer is https://host:port, filled in by the installer.
	APIServer string `json:"apiServer,omitempty"`
}

const (
	volAccessCheck = "claude-operator-access-check"
	volIdentity    = "claude-operator-identity"

	// identityTokenSeconds is the life of the projected token; the kubelet
	// rotates it well before then.
	identityTokenSeconds = int64(600)
	// The readiness probe of a protected fleet's runner. The operator replaces
	// such a pod once its restarted runner is ready, so the probe starts one
	// second after the runner and runs every two seconds; fifteen failures
	// keep the time a failing runner takes to be reported not ready at about
	// 30 seconds, as with the default probe's three failures ten seconds apart.
	fleetReadinessDelaySeconds     = int32(1)
	fleetReadinessPeriodSeconds    = int32(2)
	fleetReadinessFailureThreshold = int32(15)
	// clusterCAConfigMap is published in every namespace by the API server.
	clusterCAConfigMap = "kube-root-ca.crt"
	clusterCAKey       = "ca.crt"

	labelTrue         = selfhostedv1alpha1.LabelAccessCheckValue
	rbacVerbCreate    = "create"
	kindRole          = "Role"
	kindSA            = "ServiceAccount"
	kindNetworkPolicy = "NetworkPolicy"
)

// RunsAccessCheck reports whether the environment's runner pods run the access
// check: those of a protected fixed fleet, and the standby runners of a
// protected warm pool (onDemand with minIdle above 0). On-demand runners
// without a warm pool are checked by the spawn hook instead.
func RunsAccessCheck(env *selfhostedv1alpha1.ClaudeEnvironment) bool {
	if env.Spec.Authorization == nil {
		return false
	}
	return env.Spec.Fixed != nil || (env.Spec.OnDemand != nil && env.Spec.OnDemand.Orchestrator.MinIdle > 0)
}

// accessCheckSettings renders the settings the installer writes for the check.
// The string is part of a fleet's pod template, so it changes only with the
// mode, the list's ConfigMap name and key, or the wrapper.
func accessCheckSettings(env *selfhostedv1alpha1.ClaudeEnvironment) string {
	ref := env.Spec.Authorization.AllowedAccountsFrom.ConfigMapKeyRef
	s := AccessCheckSettings{
		Environment:   env.Name,
		ConfigMapName: ref.Name,
		ConfigMapKey:  ref.Key,
		Audit:         !authz.Enforced(env),
	}
	if w := env.Spec.Runner.WrapperScript; w != nil {
		s.NextProgram = path.Join(WrapperMountPath, w.Key)
	}
	b, _ := json.Marshal(s) // strings and a bool: it cannot fail
	return string(b)
}

// accessCheckInstallerArgs are the arguments of the install-access-check init
// container, which carry the check's settings.
func accessCheckInstallerArgs(env *selfhostedv1alpha1.ClaudeEnvironment) []string {
	return []string{"--install-access-check", AccessCheckInstallDir, accessCheckSettings(env)}
}

// RunsCurrentAccessCheck reports whether pod runs the access check with the
// environment's current settings: it carries the access-check label and its
// install-access-check init container installs what WithAccessCheck would
// install now. A pod built for another mode, list ConfigMap or key, such as
// one of a rollout still under way, does not.
func RunsCurrentAccessCheck(pod *corev1.Pod, env *selfhostedv1alpha1.ClaudeEnvironment) bool {
	if env.Spec.Authorization == nil || pod.Labels[selfhostedv1alpha1.LabelAccessCheck] != labelTrue {
		return false
	}
	want := accessCheckInstallerArgs(env)
	for _, c := range pod.Spec.InitContainers {
		if c.Name == AccessCheckInitContainerName {
			return slices.Equal(c.Args, want)
		}
	}
	return false
}

// RunsAccessCheckInAuditMode reports whether pod's install-access-check init
// container installs the check in Audit mode, which starts every session. A
// pod without that container, or whose settings do not parse, does not.
func RunsAccessCheckInAuditMode(pod *corev1.Pod) bool {
	for _, c := range pod.Spec.InitContainers {
		if c.Name != AccessCheckInitContainerName || len(c.Args) == 0 {
			continue
		}
		var s AccessCheckSettings
		if err := json.Unmarshal([]byte(c.Args[len(c.Args)-1]), &s); err != nil {
			return false
		}
		return s.Audit
	}
	return false
}

// identityVolume projects what the check needs to prove which pod it runs
// in: a token bound to the pod, the cluster CA, and the pod's name, UID and
// namespace.
func identityVolume() corev1.Volume {
	field := func(file, fieldPath string) corev1.DownwardAPIVolumeFile {
		return corev1.DownwardAPIVolumeFile{Path: file, FieldRef: &corev1.ObjectFieldSelector{FieldPath: fieldPath}}
	}
	return corev1.Volume{Name: volIdentity, VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		DefaultMode: new(int32(0o444)),
		Sources: []corev1.VolumeProjection{
			{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: IdentityTokenFile, ExpirationSeconds: new(identityTokenSeconds)}},
			{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: clusterCAConfigMap},
				Items: []corev1.KeyToPath{{Key: clusterCAKey, Path: IdentityCAFile}}}},
			{DownwardAPI: &corev1.DownwardAPIProjection{Items: []corev1.DownwardAPIVolumeFile{
				field(IdentityPodNameFile, "metadata.name"),
				field(IdentityPodUIDFile, "metadata.uid"),
				field(IdentityNamespaceFile, "metadata.namespace"),
			}}},
		},
	}}}
}

// WithAccessCheck changes a runner pod built by RunnerPodTemplate or
// OnDemandRunnerPod into one whose runner starts the access check in place of
// Claude. An install-access-check init container, first among the init
// containers, writes the check and its settings to a volume that the runner
// container mounts read-only, so session code cannot change the settings for
// the next session on the pod. The check's --exec-path takes the place of the
// wrapper's, before the environment's extraArgs, and the wrapper becomes the
// program the check hands over to. The pod runs as the runner ServiceAccount
// and gets a projected identity; automountServiceAccountToken is left as the
// environment sets it. On a fixed fleet the runner's readiness probe starts
// after one second and runs every two, so a pod the operator replaces once
// its restarted runner is ready goes sooner. The environment must have
// spec.authorization.
//
// It returns an error when the runner's arguments do not end the way
// RunnerArgs builds them; meta and spec are then partly changed and must not
// be used. The error does not include the arguments, which may hold a secret.
func WithAccessCheck(meta *metav1.ObjectMeta, spec *corev1.PodSpec, env *selfhostedv1alpha1.ClaudeEnvironment, hookImage string) error {
	meta.Labels[selfhostedv1alpha1.LabelAccessCheck] = labelTrue
	spec.ServiceAccountName = RunnerServiceAccountName(env)
	spec.DeprecatedServiceAccount = spec.ServiceAccountName // see RunnerPodTemplate
	spec.Volumes = append(spec.Volumes,
		corev1.Volume{Name: volAccessCheck, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		identityVolume())

	// The installer comes from the operator's image, which a pool's
	// orchestrator pulls with its own pull secrets: the runner pod gets those
	// too. A fixed fleet has no orchestrator and sets its own resources.
	var resources corev1.ResourceRequirements
	if env.Spec.Fixed != nil {
		resources = hookInstallerResources(env.Spec.Fixed.AccessCheckInstaller)
	} else {
		resources = orchestratorInstaller(env, spec)
	}
	spec.InitContainers = append([]corev1.Container{{
		Name:            AccessCheckInitContainerName,
		Image:           hookImage,
		Command:         []string{HookBinaryPath},
		Args:            accessCheckInstallerArgs(env),
		VolumeMounts:    []corev1.VolumeMount{{Name: volAccessCheck, MountPath: AccessCheckInstallDir}},
		Resources:       resources,
		SecurityContext: restrictedContainerSecurityContext(),
	}}, spec.InitContainers...)

	for i := range spec.Containers {
		c := &spec.Containers[i]
		if c.Name != RunnerContainerName {
			continue
		}
		if env.Spec.Fixed != nil {
			c.ReadinessProbe.InitialDelaySeconds = fleetReadinessDelaySeconds
			c.ReadinessProbe.PeriodSeconds = fleetReadinessPeriodSeconds
			c.ReadinessProbe.FailureThreshold = fleetReadinessFailureThreshold
		}
		c.VolumeMounts = append(c.VolumeMounts,
			corev1.VolumeMount{Name: volAccessCheck, MountPath: AccessCheckMountPath, ReadOnly: true},
			corev1.VolumeMount{Name: volIdentity, MountPath: AccessCheckIdentityPath, ReadOnly: true})
		// RunnerArgs ends with the wrapper's --exec-path, when there is a
		// wrapper, and then the extraArgs: take both off, put the check's
		// --exec-path in their place and the extraArgs back after it.
		tail := slices.Clone(env.Spec.Runner.ExtraArgs)
		if w := env.Spec.Runner.WrapperScript; w != nil {
			tail = append([]string{"--exec-path", path.Join(WrapperMountPath, w.Key)}, tail...)
		}
		if len(c.Args) < len(tail) || !slices.Equal(c.Args[len(c.Args)-len(tail):], tail) {
			// A runner whose wrapper's --exec-path survived next to the
			// check's might start the wrapper instead of the check.
			return errors.New("builders: the runner's arguments do not end with the wrapper's --exec-path and the extraArgs")
		}
		args := slices.Clone(c.Args[:len(c.Args)-len(tail)])
		args = append(args, "--exec-path", path.Join(AccessCheckMountPath, AccessCheckName))
		c.Args = append(args, env.Spec.Runner.ExtraArgs...)
	}
	return nil
}

// RunnerRBACName names the Role and RoleBinding of the pods that run the
// check, and the ServiceAccount the operator creates for them.
func RunnerRBACName(env *selfhostedv1alpha1.ClaudeEnvironment) string {
	return env.Name + "-runner"
}

// defaultServiceAccount is the ServiceAccount every namespace has.
const defaultServiceAccount = "default"

// RunnerServiceAccountName is the ServiceAccount of the pods that run the
// check: the pod template's, or else the one the operator creates. A pod
// template that names "default" counts as naming none, because every pod in
// the namespace that sets no ServiceAccount runs as default, and none of them
// may get the right to read the list or write a lock.
func RunnerServiceAccountName(env *selfhostedv1alpha1.ClaudeEnvironment) string {
	if sa, ok := namedServiceAccount(env); ok {
		return sa
	}
	return RunnerRBACName(env)
}

// namedServiceAccount returns the ServiceAccount the pod template names, and
// whether it names one other than default.
func namedServiceAccount(env *selfhostedv1alpha1.ClaudeEnvironment) (string, bool) {
	sa := env.Spec.Runner.PodTemplate.ServiceAccountName
	return sa, sa != "" && sa != defaultServiceAccount
}

func runnerRBACMeta(env *selfhostedv1alpha1.ClaudeEnvironment) metav1.ObjectMeta {
	labels := RunnerSelectorLabels(env)
	labels[selfhostedv1alpha1.LabelPartOf] = selfhostedv1alpha1.PartOfValue
	return metav1.ObjectMeta{Name: RunnerRBACName(env), Namespace: env.Namespace, Labels: labels}
}

// RunnerServiceAccount is the ServiceAccount the operator creates for the pods
// that run the check, or nil when the pod template names its own (other than
// default; see RunnerServiceAccountName). It mounts no token by itself: the
// operator's pods set automountServiceAccountToken and get the check's token
// from a projected volume, and any other pod that names it gets none unless it
// asks.
func RunnerServiceAccount(env *selfhostedv1alpha1.ClaudeEnvironment) *corev1.ServiceAccount {
	if _, ok := namedServiceAccount(env); ok {
		return nil
	}
	return &corev1.ServiceAccount{
		TypeMeta:                     metav1.TypeMeta{APIVersion: "v1", Kind: kindSA},
		ObjectMeta:                   runnerRBACMeta(env),
		AutomountServiceAccountToken: new(false),
	}
}

// RunnerRole grants exactly what the check does: read the one ConfigMap that
// holds the access list, and create and re-read the pod's lock. Session code
// can read the pod's token, so there is nothing more: no list, watch, update,
// patch or delete, and nothing on pods or secrets. The environment must have
// spec.authorization.
func RunnerRole(env *selfhostedv1alpha1.ClaudeEnvironment) *rbacv1.Role {
	return &rbacv1.Role{
		TypeMeta:   metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: kindRole},
		ObjectMeta: runnerRBACMeta(env),
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"},
				ResourceNames: []string{env.Spec.Authorization.AllowedAccountsFrom.ConfigMapKeyRef.Name}},
			{APIGroups: []string{selfhostedv1alpha1.GroupVersion.Group}, Resources: []string{"clauderunnerlocks"}, Verbs: []string{rbacVerbCreate, "get"}},
		},
	}
}

// RunnerRoleBinding binds RunnerRole to RunnerServiceAccountName.
func RunnerRoleBinding(env *selfhostedv1alpha1.ClaudeEnvironment) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "RoleBinding"},
		ObjectMeta: runnerRBACMeta(env),
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kindRole, Name: RunnerRBACName(env)},
		Subjects:   []rbacv1.Subject{{Kind: kindSA, Name: RunnerServiceAccountName(env), Namespace: env.Namespace}},
	}
}

// AccessCheckNetworkPolicyName names the API server egress policy of the pods
// that run the check.
func AccessCheckNetworkPolicyName(env *selfhostedv1alpha1.ClaudeEnvironment) string {
	return APIServerNetworkPolicyName(env) + "-check"
}

// AccessCheckNetworkPolicy copies the egress rule of the environment's API
// server policy onto the pods that run the check. It is a policy of its own
// because one policy has one pod selector, and a warm pool's on-demand pods
// must stay without the route.
func AccessCheckNetworkPolicy(env *selfhostedv1alpha1.ClaudeEnvironment, apiServer *networkingv1.NetworkPolicy) *networkingv1.NetworkPolicy {
	selector := RunnerSelectorLabels(env)
	selector[selfhostedv1alpha1.LabelAccessCheck] = labelTrue
	labels := map[string]string{selfhostedv1alpha1.LabelEnvironment: env.Name, selfhostedv1alpha1.LabelPartOf: selfhostedv1alpha1.PartOfValue}
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: networkingv1.SchemeGroupVersion.String(), Kind: kindNetworkPolicy},
		ObjectMeta: metav1.ObjectMeta{Name: AccessCheckNetworkPolicyName(env), Namespace: env.Namespace, Labels: labels},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: selector},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      apiServer.DeepCopy().Spec.Egress,
		},
	}
}
