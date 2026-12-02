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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// SecretKeyRef names a Secret and key in the same namespace.
type SecretKeyRef struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// +kubebuilder:default="environment-secret"
	// +optional
	Key string `json:"key,omitempty"`
}

// ConfigMapRef names a ConfigMap in the same namespace.
type ConfigMapRef struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// ConfigMapKeyRef names a ConfigMap and a key within it. The rules are the
// ones Kubernetes applies to a ConfigMap's name and keys, so that a reference
// no ConfigMap could satisfy is refused when it is written.
type ConfigMapKeyRef struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$')",message="name must be a ConfigMap name: lower-case letters, digits, '-' and '.', each part between dots starting and ending with a letter or digit"
	Name string `json:"name"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.matches('^[-._a-zA-Z0-9]+$') && self != '.' && !self.startsWith('..')",message="key must be a ConfigMap key: letters, digits, '-', '_' and '.'; it must not be '.' and must not start with '..'"
	Key string `json:"key"`
}

// RunnerSettings maps onto `claude self-hosted-runner` flags.
type RunnerSettings struct {
	// +optional
	ConfigureGit bool `json:"configureGit,omitempty"`
	// +kubebuilder:validation:Enum=warn;enforce;off
	// +kubebuilder:default=warn
	// +optional
	ConfineRepoSettings string `json:"confineRepoSettings,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=86400
	// +optional
	DrainWaitSeconds int32 `json:"drainWaitSeconds,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10080
	// +optional
	DeferShutdownMaxMinutes int32 `json:"deferShutdownMaxMinutes,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=604800
	// +optional
	DrainGraceSeconds int32 `json:"drainGraceSeconds,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10080
	// +optional
	KillSessionAfterMinutes int32 `json:"killSessionAfterMinutes,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10080
	// +optional
	ReleaseIdleSessionMinutes int32 `json:"releaseIdleSessionMinutes,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10080
	// +kubebuilder:default=15
	// +optional
	StartupTimeoutMinutes *int32 `json:"startupTimeoutMinutes,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=5
	// +optional
	SessionStopGraceSeconds *int32 `json:"sessionStopGraceSeconds,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=60
	// +optional
	PostSessionHookTimeoutSeconds *int32 `json:"postSessionHookTimeoutSeconds,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10080
	// +optional
	ExitIfUnusedMinutes int32 `json:"exitIfUnusedMinutes,omitempty"`
	// +optional
	RemoveSessionState bool `json:"removeSessionState,omitempty"`
	// +optional
	PushOutcomeOnRelease bool `json:"pushOutcomeOnRelease,omitempty"`
	// +optional
	UseAnthropicGitProxy bool `json:"useAnthropicGitProxy,omitempty"`
	// +optional
	GitHostRewrites []string `json:"gitHostRewrites,omitempty"`
	// +optional
	GitSSHRewrites []string `json:"gitSSHRewrites,omitempty"`
	// +optional
	LockToAccount string `json:"lockToAccount,omitempty"`
	// +optional
	ClientLabel string `json:"clientLabel,omitempty"`
	// +kubebuilder:validation:Enum=info;debug
	// +kubebuilder:default=info
	// +optional
	LogLevel string `json:"logLevel,omitempty"`
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=8080
	// +optional
	HealthPort *int32 `json:"healthPort,omitempty"`
	// +kubebuilder:default=true
	// +optional
	TrustWorkspace *bool `json:"trustWorkspace,omitempty"`
}

// RunnerSpec describes the runner image and process.
// +kubebuilder:validation:XValidation:rule="!(self.baseDir in ['/etc/claude','/home/runner','/tmp']) && !self.baseDir.startsWith('/etc/claude/')",message="baseDir must not be /etc/claude, /home/runner or /tmp"
// +kubebuilder:validation:XValidation:rule="!has(self.podTemplate) || !has(self.podTemplate.volumeMounts) || !self.podTemplate.volumeMounts.exists(m, m.mountPath in ['/etc/claude','/home/runner','/tmp'] || m.mountPath.startsWith('/etc/claude/') || m.mountPath.startsWith('/home/runner/') || m.mountPath.startsWith('/tmp/'))",message="volumeMounts must not target /etc/claude, /home/runner or /tmp"
// +kubebuilder:validation:XValidation:rule="!has(self.env) || !self.env.exists(e, e.name in ['SELF_HOSTED_RUNNER_HOST_CONFIG_DIR','SELF_HOSTED_RUNNER_CLIENT_LABEL','SELF_HOSTED_RUNNER_ENVIRONMENT_SECRET'])",message="env may not set operator-owned variables"
type RunnerSpec struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule="self.contains('@sha256:') ? size(self.substring(self.indexOf('@sha256:') + 8)) == 64 : (self.lastIndexOf(':') > self.lastIndexOf('/') && !self.endsWith(':') && !self.endsWith(':latest'))",message="runner.image must carry a tag or digest and must not use :latest"
	Image string `json:"image"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	Capacity int32 `json:"capacity,omitempty"`
	// +kubebuilder:default="/workspace"
	// +optional
	BaseDir string `json:"baseDir,omitempty"`
	// +kubebuilder:default={}
	// +optional
	Settings RunnerSettings `json:"settings,omitempty"`
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:XValidation:rule="!self.exists(a, ['--environment-secret-file','--pool-secret-file','--capacity','--base-dir','--health-port','--hooks-dir','--exec-path'].exists(f, a == f || a.startsWith(f + '=')))",message="extraArgs may not set operator-owned flags"
	// +optional
	ExtraArgs []string `json:"extraArgs,omitempty"`
	// +kubebuilder:validation:MaxItems=64
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`
	// +optional
	LifecycleHooks *ConfigMapRef `json:"lifecycleHooks,omitempty"`
	// +optional
	WrapperScript *ConfigMapKeyRef `json:"wrapperScript,omitempty"`
	// +optional
	HostConfig *ConfigMapRef `json:"hostConfig,omitempty"`
	// +kubebuilder:default={}
	// +optional
	PodTemplate PodTemplate `json:"podTemplate,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +optional
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`
	// +optional
	NetworkPolicy *NetworkPolicySpec `json:"networkPolicy,omitempty"`
}

// NetworkPolicySpec configures the optional egress policy.
type NetworkPolicySpec struct {
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=18
	// +kubebuilder:validation:XValidation:rule="self.all(c, c.matches('^((25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])\\\\.){3}(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])/([0-9]|[12][0-9]|3[0-2])$'))",message="egressCIDRs must be IPv4 CIDRs"
	// +optional
	EgressCIDRs []string `json:"egressCIDRs,omitempty"`
	// AdditionalEgress is appended to the environment's egress policy as
	// given, for destinations egressCIDRs cannot express: in-cluster services
	// selected by pod or namespace, or ports other than 443. An ipBlock that
	// covers the cloud metadata endpoint gets it excluded, as egressCIDRs do.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	AdditionalEgress []networkingv1.NetworkPolicyEgressRule `json:"additionalEgress,omitempty"`
}

// FixedFleetSpec runs a static set of runners.
type FixedFleetSpec struct {
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`
	// +optional
	PersistentWorkspace *PersistentWorkspaceSpec `json:"persistentWorkspace,omitempty"`
	// AccessCheckInstaller configures the install-access-check init container
	// that a fleet with spec.authorization gets in every runner pod. Without
	// spec.authorization the fleet's pods have no such container and the field
	// has no effect. Setting or changing it changes the pod template, so the
	// fleet's pods are replaced as for any other change to it.
	// +optional
	AccessCheckInstaller *HookInstallerSpec `json:"accessCheckInstaller,omitempty"`
}

// PersistentWorkspaceSpec switches the fleet to a StatefulSet with a PVC per runner.
type PersistentWorkspaceSpec struct {
	VolumeClaimTemplate corev1.PersistentVolumeClaimSpec `json:"volumeClaimTemplate"`
}

// OrchestratorSpec configures `claude self-hosted-runner orchestrator`.
// +kubebuilder:validation:XValidation:rule="!has(self.hookTimeoutSeconds) || !has(self.expectedSpawnSeconds) || self.hookTimeoutSeconds + 5 < self.expectedSpawnSeconds",message="hookTimeoutSeconds + 5 must be below expectedSpawnSeconds"
// +kubebuilder:validation:XValidation:rule="!has(self.env) || !self.env.exists(e, e.name.startsWith('CLAUDE_OPERATOR_'))",message="orchestrator.env may not set operator-owned variables"
type OrchestratorSpec struct {
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=2
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`
	// +optional
	Image string `json:"image,omitempty"`
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=3600
	// +kubebuilder:default=120
	// +optional
	ExpectedSpawnSeconds int32 `json:"expectedSpawnSeconds,omitempty"`
	// +kubebuilder:validation:Minimum=15
	// +kubebuilder:default=60
	// +optional
	HookTimeoutSeconds int32 `json:"hookTimeoutSeconds,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=4
	// +optional
	HookConcurrency int32 `json:"hookConcurrency,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	MinIdle int32 `json:"minIdle,omitempty"`
	// +kubebuilder:validation:Enum=info;debug
	// +kubebuilder:default=info
	// +optional
	LogLevel string `json:"logLevel,omitempty"`
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=8080
	// +optional
	HealthPort *int32 `json:"healthPort,omitempty"`
	// +kubebuilder:validation:MaxItems=64
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`
	// +kubebuilder:default={}
	// +optional
	PodTemplate PodTemplate `json:"podTemplate,omitempty"`
	// HookInstaller configures the install-hook init container the operator
	// adds to the orchestrator pod. Its resources also apply to the
	// install-refusal init container of a refusal pod and to the
	// install-access-check init container of a warm pool's standby runner
	// pods. A fixed fleet sets its install-access-check through
	// fixed.accessCheckInstaller.
	// +optional
	HookInstaller *HookInstallerSpec `json:"hookInstaller,omitempty"`
}

// HookInstallerSpec configures an init container that copies a binary from
// the operator image and exits. Under onDemand.orchestrator.hookInstaller it
// governs the orchestrator pod's install-hook, a refusal pod's
// install-refusal and a warm pool's standby runners' install-access-check;
// under fixed.accessCheckInstaller it governs a fixed fleet's
// install-access-check.
type HookInstallerSpec struct {
	// Resources replaces the operator's defaults (requests 10m CPU and 16Mi
	// memory, limits 50m and 32Mi), for example to satisfy a namespace
	// LimitRange whose minimums are above them.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`
}

// OnDemandSpec spawns one runner per session (implemented in Plan 2).
type OnDemandSpec struct {
	// +kubebuilder:default={}
	// +optional
	Orchestrator OrchestratorSpec `json:"orchestrator,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=300
	// +optional
	RunnerTTLSecondsAfterFinished *int32 `json:"runnerTTLSecondsAfterFinished,omitempty"`
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxConcurrentRunners int32 `json:"maxConcurrentRunners,omitempty"`
	// RunnerNamePrefix names each ClaudeRunner and its pod <prefix>-<orderID>.
	// Empty means the ClaudeEnvironment name. The prefix is cut so the name
	// stays within the 63 characters a pod hostname allows.
	// +kubebuilder:validation:MaxLength=26
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	RunnerNamePrefix string `json:"runnerNamePrefix,omitempty"`
}

// AuthorizationMode says what happens to a session whose creator is not on the
// environment's access list.
// +kubebuilder:validation:Enum=Enforce;Audit
type AuthorizationMode string

const (
	// AuthorizationEnforce refuses the session, and stops it when it is running.
	AuthorizationEnforce AuthorizationMode = "Enforce"
	// AuthorizationAudit lets the session run and reports it.
	AuthorizationAudit AuthorizationMode = "Audit"
)

// AuthorizationRefusal says how a refused session is turned away.
// +kubebuilder:validation:Enum=AtSpawn;InSession
type AuthorizationRefusal string

const (
	// RefusalAtSpawn refuses in the spawn-runner hook. Nothing is created in
	// the cluster. Anthropic marks the session Failed and shows the reason in
	// the environment's Activity tab; the person's own client keeps waiting.
	RefusalAtSpawn AuthorizationRefusal = "AtSpawn"
	// RefusalInSession starts a short-lived pod that never runs Claude: it
	// reports the reason to the session and exits, so the person's client
	// stops and shows it. Anthropic's automatic retry is refused at the hook.
	RefusalInSession AuthorizationRefusal = "InSession"
)

// AccountListSource says where the allowed account IDs are kept.
type AccountListSource struct {
	// ConfigMapKeyRef names a ConfigMap key in the environment's namespace that
	// holds one Anthropic account ID (user_...) per line. Blank lines and text
	// after a # are ignored. Email addresses are not accepted. A missing
	// ConfigMap or key allows nobody.
	ConfigMapKeyRef ConfigMapKeyRef `json:"configMapKeyRef"`
}

// AuthorizationSpec restricts which session creators an environment serves, in
// every mode. Anthropic lets every member of the organization dispatch to every
// environment; this is the operator's own check of the session creator's
// account ID. On demand, the spawn-runner hook checks the account ID Anthropic
// sends with each spawn request; on a fixed fleet and on the standby runners
// of a warm pool, an access check in the runner pod checks the session's
// identity before Claude starts.
type AuthorizationSpec struct {
	// Mode is Enforce or Audit. Enforce refuses a session whose creator is not
	// on the list and stops a running session once its creator is removed from
	// it. Audit refuses nobody and reports the sessions Enforce would refuse.
	// +kubebuilder:default=Enforce
	// +optional
	Mode AuthorizationMode `json:"mode,omitempty"`
	// Refusal says how a session is turned away in Enforce mode. AtSpawn, the
	// default, refuses in the spawn-runner hook: nothing is created, and the
	// person's client keeps waiting while the reason is in the environment's
	// Activity tab. InSession makes the person's client stop and show the
	// reason: the operator starts a short-lived pod that never runs Claude and
	// fails the session with the reason. It costs one such pod for each new
	// session or message from an account that is not on the list, about five
	// at a time for an environment (a soft bound); beyond that, and for
	// Anthropic's automatic retries, the hook refuses as with AtSpawn. Refusal
	// has no effect on a fixed fleet, whose access check always reports the
	// reason in the session; on a warm pool it applies to sessions that reach
	// the hook, not to those a standby runner takes.
	// +kubebuilder:default=AtSpawn
	// +optional
	Refusal AuthorizationRefusal `json:"refusal,omitempty"`
	// AllowedAccountsFrom names the list of account IDs allowed to use the
	// environment.
	AllowedAccountsFrom AccountListSource `json:"allowedAccountsFrom"`
}

// ClaudeEnvironmentSpec defines the desired state of ClaudeEnvironment.
// +kubebuilder:validation:XValidation:rule="has(self.fixed) != has(self.onDemand)",message="exactly one of spec.fixed or spec.onDemand must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.onDemand) || self.runner.capacity == 1",message="onDemand requires runner.capacity == 1"
// +kubebuilder:validation:XValidation:rule="!has(self.runner.settings.useAnthropicGitProxy) || !self.runner.settings.useAnthropicGitProxy || self.runner.capacity == 1",message="useAnthropicGitProxy requires runner.capacity == 1"
// +kubebuilder:validation:XValidation:rule="!has(self.fixed) || !has(self.fixed.persistentWorkspace) || (has(self.runner.settings.lockToAccount) && size(self.runner.settings.lockToAccount) > 0)",message="fixed.persistentWorkspace requires runner.settings.lockToAccount"
// +kubebuilder:validation:XValidation:rule="!has(self.authorization) || !has(self.fixed) || !has(self.fixed.persistentWorkspace)",message="authorization cannot be combined with fixed.persistentWorkspace"
// +kubebuilder:validation:XValidation:rule="!has(self.authorization) || ((!has(self.runner.settings.lockToAccount) || size(self.runner.settings.lockToAccount) == 0) && (!has(self.runner.extraArgs) || !self.runner.extraArgs.exists(a, a == '--lock-to-account' || a.startsWith('--lock-to-account='))) && (!has(self.runner.env) || !self.runner.env.exists(e, e.name == 'SELF_HOSTED_RUNNER_LOCK_TO_ACCOUNT')))",message="authorization cannot be combined with --lock-to-account (runner.settings.lockToAccount, runner.extraArgs or SELF_HOSTED_RUNNER_LOCK_TO_ACCOUNT in runner.env): a pre-locked runner serves one account, so the list could act on that account only"
type ClaudeEnvironmentSpec struct {
	EnvironmentSecretRef SecretKeyRef `json:"environmentSecretRef"`
	Runner               RunnerSpec   `json:"runner"`
	// +optional
	Fixed *FixedFleetSpec `json:"fixed,omitempty"`
	// +optional
	OnDemand *OnDemandSpec `json:"onDemand,omitempty"`
	// Authorization restricts who may run sessions on this environment. Unset
	// means every member of the Anthropic organization may. It applies in every
	// mode; on a fixed fleet or a warm pool, an access check runs in the runner
	// pods before Claude starts.
	// +optional
	Authorization *AuthorizationSpec `json:"authorization,omitempty"`
}

type FixedFleetStatus struct {
	Replicas        int32 `json:"replicas"`
	ReadyReplicas   int32 `json:"readyReplicas"`
	UpdatedReplicas int32 `json:"updatedReplicas"`
}

type OnDemandStatus struct {
	OrchestratorReadyReplicas int32 `json:"orchestratorReadyReplicas"`
	PendingRunners            int32 `json:"pendingRunners"`
	RunningRunners            int32 `json:"runningRunners"`
}

// ClaudeEnvironmentStatus defines the observed state of ClaudeEnvironment.
type ClaudeEnvironmentStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// +kubebuilder:validation:Enum=fixed;onDemand
	// +optional
	Mode string `json:"mode,omitempty"`
	// +optional
	ComputedDrainBudgetSeconds int64 `json:"computedDrainBudgetSeconds,omitempty"`
	// +optional
	Fixed *FixedFleetStatus `json:"fixed,omitempty"`
	// +optional
	OnDemand *OnDemandStatus `json:"onDemand,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=cenv
// +kubebuilder:printcolumn:name="Mode",type=string,JSONPath=`.status.mode`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Replicas",type=integer,JSONPath=`.status.fixed.readyReplicas`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ClaudeEnvironment is the Schema for the claudeenvironments API. Its name is
// at most 63 characters, the longest label value, because every object the
// operator creates carries it in the label claude.cloudeng.ps/environment; with
// fixed.persistentWorkspace it is at most 45, because Kubernetes labels each
// pod of the StatefulSet <name>-runner with <name>-runner-<revision hash>, and
// the hash has up to 10 characters. With fixed.persistentWorkspace it has no
// dot either, because Kubernetes refuses a dot in a StatefulSet's name: its
// pods take their host names from it.
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63",message="metadata.name must be at most 63 characters: the operator labels every object it creates with claude.cloudeng.ps/environment=<name>, and a label value is at most 63 characters"
// +kubebuilder:validation:XValidation:rule="!has(self.spec) || !has(self.spec.fixed) || !has(self.spec.fixed.persistentWorkspace) || size(self.metadata.name) <= 45",message="metadata.name must be at most 45 characters with fixed.persistentWorkspace: the operator names the StatefulSet <name>-runner, and Kubernetes labels its pods with <name>-runner-<revision hash of up to 10 characters>, which must fit in 63 characters"
// +kubebuilder:validation:XValidation:rule="!has(self.spec) || !has(self.spec.fixed) || !has(self.spec.fixed.persistentWorkspace) || !self.metadata.name.contains('.')",message="metadata.name must not contain a dot with fixed.persistentWorkspace: the operator names the StatefulSet <name>-runner, and Kubernetes refuses a dot in a StatefulSet's name because its pods take their host names from it"
type ClaudeEnvironment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +required
	Spec   ClaudeEnvironmentSpec   `json:"spec"`
	Status ClaudeEnvironmentStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ClaudeEnvironmentList contains a list of ClaudeEnvironment.
type ClaudeEnvironmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClaudeEnvironment `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ClaudeEnvironment{}, &ClaudeEnvironmentList{})
		return nil
	})
}
