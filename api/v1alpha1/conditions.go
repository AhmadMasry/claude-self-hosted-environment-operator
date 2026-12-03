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

const (
	ConditionReady           = "Ready"
	ConditionSecretFound     = "SecretFound"
	ConditionFleetAvailable  = "FleetAvailable"
	ConditionProgressing     = "Progressing"
	ConditionDegraded        = "Degraded"
	ConditionSecretOnRunners = "SecretOnRunners"
	// ConditionAccessRestricted is present only while spec.authorization is
	// set: True in Enforce mode, False in Audit mode.
	ConditionAccessRestricted = "AccessRestricted"

	ReasonSecretMissing         = "SecretMissing"
	ReasonSecretKeyMissing      = "SecretKeyMissing"
	ReasonSecretFound           = "SecretFound"
	ReasonConfigMapMissing      = "ConfigMapMissing"
	ReasonGracePeriodTooShort   = "GracePeriodTooShort"
	ReasonRunnerFailedStart     = "RunnerFailedStart"
	ReasonWorkloadAvailable     = "WorkloadAvailable"
	ReasonWorkloadUnavailable   = "WorkloadUnavailable"
	ReasonWorkloadApplyFailed   = "WorkloadApplyFailed"
	ReasonReconciling           = "Reconciling"
	ReasonAsExpected            = "AsExpected"
	ReasonFixedModeSecretOnPods = "FixedModeSecretOnPods"
	ReasonAccessListEnforced    = "AccessListEnforced"
	ReasonAccessListAudited     = "AccessListAudited"
	ReasonAccessListMissing     = "AccessListMissing"
	ReasonAccessListInvalid     = "AccessListInvalid"
	// ReasonWorkloadDeleteFailed reports an object the environment no longer
	// needs that the operator could not delete; ReasonWorkloadApplyFailed
	// reports one it could not apply.
	ReasonWorkloadDeleteFailed = "WorkloadDeleteFailed"
	// ReasonEnvironmentKeyShared degrades an environment with an access list
	// whose environment key another environment in the namespace also uses.
	ReasonEnvironmentKeyShared = "EnvironmentKeyShared"
	// ReasonAccessCheckBypassed degrades an environment whose runner pods run
	// the access check while a command lifecycle hook or
	// SELF_HOSTED_RUNNER_EXEC_PATH asks the runner to start something else;
	// the runner ignores both once the check is its --exec-path.
	ReasonAccessCheckBypassed = "AccessCheckBypassed"
	// ReasonAccessCheckPending sets AccessRestricted False in Enforce mode
	// while some runner pods of a protected fleet do not run the check yet.
	ReasonAccessCheckPending = "AccessCheckPending"

	LabelEnvironment     = "claude.cloudeng.ps/environment"
	LabelRole            = "claude.cloudeng.ps/role"
	LabelPartOf          = "app.kubernetes.io/part-of"
	PartOfValue          = "claude-code-self-hosted-runner"
	RoleRunner           = "runner"
	RoleOrchestrator     = "orchestrator"
	AnnotationConfigHash = "claude.cloudeng.ps/config-hash"
	FieldOwner           = "claude-selfhosted-operator"

	ConditionRunnerReady = "Ready"

	ReasonPodPending                   = "PodPending"
	ReasonPodRunning                   = "PodRunning"
	ReasonPodSucceeded                 = "PodSucceeded"
	ReasonPodFailed                    = "PodFailed"
	ReasonSpawnTimeout                 = "SpawnTimeout"
	ReasonWorkOrderMissing             = "WorkOrderMissing"
	ReasonEnvironmentMissing           = "EnvironmentMissing"
	ReasonPodLost                      = "PodLost"
	ReasonEnvironmentMismatch          = "EnvironmentMismatch"
	ReasonWorkOrderMismatch            = "WorkOrderMismatch"
	ReasonPodMismatch                  = "PodMismatch"
	ReasonRunnerSucceeded              = "RunnerSucceeded"
	ReasonRunnerFailed                 = "RunnerFailed"
	ReasonOrchestratorUnavailable      = "OrchestratorUnavailable"
	ReasonOnDemandSecretOnOrchestrator = "OnDemandSecretOnOrchestrator"
	ReasonHookImageUnset               = "HookImageUnset"
	ReasonFleetAvailable               = "FleetAvailable"
	ReasonCreated                      = "Created"
	ReasonOrphanedWorkOrderDeleted     = "OrphanedWorkOrderDeleted"
	// ReasonUnauthorized fails a runner whose account the access list refuses.
	ReasonUnauthorized = "Unauthorized"
	// ReasonUnauthorizedAudit is the event on a runner the access list would
	// refuse, started because the mode is Audit.
	ReasonUnauthorizedAudit = "UnauthorizedAudit"
	// ReasonPodBuildFailed is the Warning event on a runner whose pod the
	// operator could not build: a defect in the operator, retried with backoff.
	ReasonPodBuildFailed = "PodBuildFailed"

	LabelOrderID = "claude.cloudeng.ps/order-id"
	// LabelRefusal marks the pod of a refused ClaudeRunner: it reports the
	// refusal to the session and never runs Claude.
	LabelRefusal = "claude.cloudeng.ps/refusal"
	// LabelAccessCheck marks a fixed-fleet or warm-pool runner pod that checks
	// each session against the access list before Claude starts.
	LabelAccessCheck = "claude.cloudeng.ps/access-check"
	// LabelAccessCheckValue is the value of LabelAccessCheck on such a pod.
	LabelAccessCheckValue = "true"
	// AnnotationRefusalMessage carries the reason a refusal pod reports.
	AnnotationRefusalMessage = "claude.cloudeng.ps/refusal-message"
	LabelSessionID           = "claude.cloudeng.ps/session-id"
	AnnotationTraceparent    = "claude.cloudeng.ps/traceparent"
	RunnerFinalizer          = "claude.cloudeng.ps/runner-pod"

	WorkOrderSecretKey    = "jwt"
	WorkOrderSecretSuffix = "-work-order"

	// Environment variables the operator sets on the orchestrator container for the hook.
	EnvHookEnvironment          = "CLAUDE_OPERATOR_ENVIRONMENT"
	EnvHookNamespace            = "CLAUDE_OPERATOR_NAMESPACE"
	EnvHookMaxConcurrentRunners = "CLAUDE_OPERATOR_MAX_CONCURRENT_RUNNERS"
	EnvHookTimeoutSeconds       = "CLAUDE_OPERATOR_HOOK_TIMEOUT_SECONDS"
)
