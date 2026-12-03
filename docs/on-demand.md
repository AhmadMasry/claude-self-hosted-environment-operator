# On-demand mode

In on-demand mode the operator runs no runner fleet. It runs an orchestrator that holds the environment
secret, and each incoming session spawns one runner pod with a single-use work order. See
[`examples/on-demand.yaml`](../examples/on-demand.yaml). Set `spec.onDemand` instead of `spec.fixed`.

## What the operator creates

For an environment named `<env>` it creates a ServiceAccount, Role, RoleBinding and Deployment, all named
`<env>-orchestrator`. The Role grants `get` on its own `claudeenvironments` object, `create, get` on `clauderunners`
(plus `list` only when the hook has to count runners: with `maxConcurrentRunners` above 0, or with
`authorization.refusal: InSession`), `create, patch, delete` on `secrets`, and, when
`spec.authorization` is set, `get` on the one ConfigMap that holds the [access list](authorization.md).
Because the manager can only grant what it holds, the manager itself needs `create, patch, delete` on Secrets.

Each work order becomes one ClaudeRunner and one pod, both named `<prefix>-<orderID>`, where the prefix
is `onDemand.runnerNamePrefix` or, when unset, the environment name: `platform-00000000-0000-5000-8000-000000000001`.
The pod name is also the runner's hostname and so its default `--client-label` in the claude.ai Activity tab
and the runner metrics. Names stay within the 63 characters a hostname allows: the prefix is cut to fit next
to the order ID, with no trailing dash or dot, and an order ID that leaves no room stands alone. The environment's
own name is at most 63 characters (see
[troubleshooting](../TROUBLESHOOTING.md#admission-and-validation-errors)). The work-order Secret is
`<orderID>-work-order` whatever the prefix. Change the prefix only while no order is in flight: a
work order redelivered after the change is not recognised under its old name, so a second runner starts and
fails on the already-used token while the first one continues.

Give each on-demand environment its own namespace. The orchestrator ServiceAccount can create, patch and
delete any Secret in its namespace, so anything else in that namespace, another environment's secret
included, is within its reach. The operator narrows what a ClaudeRunner can do with that reach: the API
requires `workOrderSecretRef.name` to be `<orderID>-work-order`, and the controller starts a pod only for a
ClaudeRunner controlled by the on-demand ClaudeEnvironment its `environmentRef` names (otherwise it fails
with `EnvironmentMismatch`). On Kubernetes 1.30 or later the [admission policy](#admission-policy) also
confines the orchestrator to its own environment's work orders.
The operator watches Secrets and ConfigMaps cluster-wide unless the manager runs with `--watch-namespaces`.
The condition `SecretOnRunners` is `False` with reason `OnDemandSecretOnOrchestrator`: the environment
secret is mounted on the orchestrator only; runner pods get just their work-order JWT.

## Hook image

An init container `install-hook` runs the operator image with `--install /hooks`, which copies the hook
binary (`/spawn-runner` in the operator image) into a shared volume the orchestrator mounts at
`/etc/claude/hooks`. The manager finds its own image through `--hook-image`, which defaults to the
`OPERATOR_IMAGE` environment variable. The kustomize manifests fill `OPERATOR_IMAGE` from the manager
container image (a `replacements` entry in `config/default/kustomization.yaml`). Without a hook image the
environment is `Degraded` with reason `HookImageUnset`.

The init container copies one binary and exits, so its resources are small by default: requests of 10m CPU
and 16Mi memory, limits of 50m and 32Mi. A namespace `LimitRange` whose minimums are above those values
rejects the orchestrator pod; set `spec.onDemand.orchestrator.hookInstaller.resources` to replace them
(the whole block replaces the defaults, so set both requests and limits when the LimitRange needs both).
The same resources apply to the `install-refusal` init container of refusal pods and to the
`install-access-check` init container of a protected warm pool's standby pods:

```yaml
spec:
  onDemand:
    orchestrator:
      hookInstaller:
        resources:
          requests: {cpu: 100m, memory: 64Mi}
          limits: {cpu: 200m, memory: 128Mi}
```

## Orchestrator probes

Readiness is an exec probe, `/etc/claude/hooks/spawn-runner --probe-connected http://127.0.0.1:<healthPort>/healthz`,
which exits 0 only when the response body has `"connected": true`, so a replica that has not reached
Claude receives no sessions. Liveness is an HTTP GET on `/healthz`.

## Orchestrator rollouts

The orchestrator Deployment rolls with `maxSurge: 1` and `maxUnavailable: 0`, and a new pod counts as
ready only after it has passed the connected probe for `minReadySeconds: 5`. An old replica is retired only
once its replacement is connected, so a rollout keeps the environment accepting sessions. Rollouts happen
when the orchestrator settings, the runner image, the environment Secret or the hook image change; the hook
image is the operator's own, so an operator upgrade rolls every orchestrator once.

With `orchestrator.replicas` at 2 or more, the operator also keeps a PodDisruptionBudget named
`<env>-orchestrator` with `minAvailable: 1`, so a node drain cannot evict every orchestrator at once. With
one replica there is no budget, because `minAvailable: 1` would block every drain of that node.

Runner pods are not part of the rollout: each is owned by its ClaudeRunner, carries a single-use work order
and is never re-created, so sessions in progress survive both an orchestrator rollout and an operator
upgrade. A work order that the orchestrator was still processing when its pod stopped is redelivered by
Anthropic; the hook recognises a redelivered order by its ClaudeRunner name and does not spawn twice.

## Access lists

`spec.authorization` names a ConfigMap of allowed Anthropic account IDs. With `orchestrator.minIdle: 0` every
session begins with a spawn request that names its creator: the hook refuses any other creator before
anything is created, and the ClaudeRunner controller stops a running session whose account is removed from
the list. With `authorization.refusal: InSession` a refused creator gets a short-lived refusal pod instead,
which fails the session with the reason so that the person's client stops and shows it. See
[access lists](authorization.md).

A warm pool (`minIdle` above 0) may have an access list too. A standby runner is started before any session
exists, so the hook cannot check it. The hook lets a request through without the list check, and marks the
ClaudeRunner it creates `spec.standby: true`, only when all of these hold:

- the environment has `onDemand.orchestrator.minIdle` above 0,
- `CLAUDE_RUNNER_SPAWN_REASON` is `prewarm`,
- the request has no session ID and no account ID.

The standby runner's pod then runs the
[access check](authorization.md#fixed-fleets-and-warm-pools-the-access-check), which decides on the session
the runner takes before Claude starts. An agent session also has no account ID, but it is not a pre-warm
request without a session, so it stays refused. Every other request is handled as with `minIdle: 0`: a
session that reaches the hook because no standby runner was idle is checked by the hook and gets an ordinary
pod without the check, and `authorization.refusal` applies to it. For the standby pods the operator also
creates a ServiceAccount, Role and RoleBinding named `<env>-runner`; see
[what these runner pods get](authorization.md#what-these-runner-pods-get).

## Hook contract

The orchestrator runs the hook once per work order. In order:

1. If the environment has an [access list](authorization.md) and the request is a warm pool's pre-warm
   request (see [access lists](#access-lists) above), skip the list check and mark the ClaudeRunner created
   in step 4 `spec.standby: true`. Otherwise, if the list does not allow the session creator's
   account ID, exit 2 with outcome `denied`. Nothing is created. In Audit mode the hook continues. With
   `authorization.refusal: InSession` the hook also continues, and the ClaudeRunner it creates in step 4 is
   marked `spec.refused: true`, when the spawn reason is `session_created`, `requeued`, `resumed` or
   `runner_lost` and fewer than five refusal runners of the environment are unfinished (a soft bound, like
   the cap in step 3). Any other reason is refused here: above all `runner_reported_failure`, Anthropic's
   retry after the refusal pod has reported, and `runner_lost` for a session that already had a refusal
   runner.
2. If the ClaudeRunner for the order (`<prefix>-<orderID>`, see above) exists, exit 0 with outcome `redelivered`.
3. If `maxConcurrentRunners` is reached, exit 1 with outcome `at_capacity`. The cap is soft: concurrent hook runs can briefly overshoot it. Refusal runners neither count towards the cap nor wait for it.
4. Create Secret `<orderID>-work-order` (key `jwt`), then the ClaudeRunner, and make the ClaudeRunner owner of the Secret.
5. If the runner create fails with a non-retryable error, delete the Secret.

The hook's owner references set `controller: true` and leave `blockOwnerDeletion` unset, because the
`OwnerReferencesPermissionEnforcement` admission plugin (on by default on OpenShift) would otherwise require
`update` on the owner's `finalizers` subresource, which the orchestrator Role does not grant.

Exit codes: `0` success or redelivered, `1` retryable (at capacity, a transient API or transport error, or an access list that could not be read), `2` non-retryable (the access list refused the creator, or the API rejected the request). The hook's
deadline is `onDemand.orchestrator.hookTimeoutSeconds` (minimum 15, default 60) minus 10 seconds, never below
5 seconds, so it finishes before the orchestrator kills it; the operator passes the timeout as
`CLAUDE_OPERATOR_HOOK_TIMEOUT_SECONDS`, and the hook assumes 60 when the variable is absent. The hook writes
one JSON line to stdout with `ts`, `orderID`, `sessionID`, `accountID`, `attempt`, `outcome`,
`authorization` (`allowed`, `denied` or `audit_denied`, only with an access list), `refusal` (`hook` or
`session`, for a refused creator), `spawnReason`, `exitCode`, `runner`, `warning`, `error`; token values
are redacted. From Anthropic's variables it reads the work order, the IDs, the client platform, the
repository URL, the account ID and `CLAUDE_RUNNER_SPAWN_REASON`. It reads `CLAUDE_OPERATOR_ENVIRONMENT`,
`CLAUDE_OPERATOR_NAMESPACE`, `CLAUDE_OPERATOR_MAX_CONCURRENT_RUNNERS` and
`CLAUDE_OPERATOR_HOOK_TIMEOUT_SECONDS`; do not set these names in `onDemand.orchestrator.env`, which would
override them. It never reads
`CLAUDE_RUNNER_ACCOUNT_EMAIL`, so no account email is stored in the cluster.

## ClaudeRunner lifecycle

ClaudeRunners are created by the hook, never by users. Phases: `Pending`, `Running`, `Succeeded`, `Failed`.

| Reason | Meaning |
|---|---|
| `PodPending` / `PodRunning` | Pod created, or running |
| `PodSucceeded` / `PodFailed` | Pod finished |
| `SpawnTimeout` | Pod not Running within `onDemand.orchestrator.expectedSpawnSeconds` of creation; the pod is deleted |
| `WorkOrderMissing` | The work-order Secret was not found before the pod was created; the runner stays `Pending` with this reason and fails with it once `expectedSpawnSeconds` have passed |
| `PodLost` | The runner pod disappeared (evicted or deleted) before it finished; it is never re-created, because its work order is single-use |
| `EnvironmentMissing` | The ClaudeEnvironment no longer exists |
| `EnvironmentMismatch` | The ClaudeRunner is not controlled by the on-demand ClaudeEnvironment its `environmentRef` names; no pod is created |
| `Unauthorized` | The environment's [access list](authorization.md) does not allow the runner's account. No pod is created; a pod that was running is deleted. A refusal runner (`spec.refused: true`) ends with this reason once its pod has finished; the message says so when the pod failed before it could report. A standby runner (`spec.standby: true`) ends with it when its pod's access check refused a session (once the pod has finished), when the account in its pod's lock is taken off the list (the pod is deleted), or, in Enforce mode, when its pod does not run the check because it started before the list applied (the pod is deleted) |

The JWT is mounted at `/etc/claude/environment-secret`, the same volume path as in fixed mode. The
finalizer `claude.cloudeng.ps/runner-pod` makes deletion remove the pod first.
`runnerTTLSecondsAfterFinished` (default 300) deletes a finished ClaudeRunner after that many seconds.

    kubectl get crun -A     # columns: Phase, Session, Pod, Age; -o wide adds Account and Reason

## Orphaned work orders

If the hook stops between creating the work-order Secret and the ClaudeRunner, the Secret would hold a live
JWT that nothing uses. On every on-demand reconcile the operator deletes a Secret that carries the
environment and order-id labels, ends in `-work-order`, is controlled by the ClaudeEnvironment, is older than
`expectedSpawnSeconds`, and has no ClaudeRunner for its order (checked against the API server). The
environment key Secret is never deleted. Each deletion emits a Normal `OrphanedWorkOrderDeleted` event.

## Admission policy

Two ValidatingAdmissionPolicy objects, `orchestrator-secrets` and `orchestrator-runners` (`config/admission`,
Kubernetes 1.30+), apply to a request when the user is `system:serviceaccount:<ns>:<env>-orchestrator` and
the authorizer allows that user to `get` `claudeenvironments/<env>` in that namespace, which the operator's
orchestrator Role grants. For such an identity:

- Secrets (CREATE, UPDATE, DELETE): the name must end in `-work-order` and the label
  `claude.cloudeng.ps/environment` must equal `<env>`, on the new object for CREATE and UPDATE and on
  the old object for UPDATE and DELETE. Each orchestrator can only touch its own environment's work orders.
- ClaudeRunners (CREATE): the controller owner must be the ClaudeEnvironment `<env>`
  (`claude.cloudeng.ps/v1alpha1`), `spec.environmentRef.name` must be `<env>`, and
  `spec.workOrderSecretRef.name` must be the runner's name plus `-work-order`.

On older clusters remove `../admission` from `config/default/kustomization.yaml`, or install the chart with
`admissionPolicy.enabled=false`. See [hardening](hardening.md#admission-policy) for the denial messages.

## Egress policy

With `spec.runner.networkPolicy.enabled: true` the operator adds `<env>-egress` (DNS plus TCP 443 to
`egressCIDRs` for every pod of the environment) and, in on-demand mode, `<env>-egress-apiserver`, which lets
the orchestrator reach the API server addresses listed in the `default/kubernetes` Endpoints. See
[hardening](hardening.md#networkpolicy).

## Environment status

Conditions: `FleetAvailable` has reasons `WorkloadAvailable`, `OrchestratorUnavailable`, `HookImageUnset`,
`WorkloadApplyFailed` and `WorkloadDeleteFailed`. Status fields: `onDemand.orchestratorReadyReplicas`, `pendingRunners`,
`runningRunners`.

## Metrics

| Metric | Labels |
|---|---|
| `claude_operator_environment_runners` | `namespace`, `environment`, `phase` (`pending`, `running`) |
| `claude_operator_runner_spawn_duration_seconds` (histogram) | `namespace`, `environment` |
| `claude_operator_runners_total` | `namespace`, `environment`, `outcome` (`created`, `succeeded`, `failed`, `spawn_timeout`, `unauthorized`) |

The fixed-mode series (`claude_operator_environment_ready`, `claude_operator_fixed_fleet_replicas`,
`claude_operator_drain_budget_seconds`) are unchanged. See [metrics](metrics.md) for types, alert rules and
the PodMonitor.

## Tracing

Optional OTLP tracing. The manager takes `--tracing-endpoint` (default `OTEL_EXPORTER_OTLP_ENDPOINT`) and
`--tracing-sample-ratio` (default 0.1). The hook reads `OTEL_EXPORTER_OTLP_ENDPOINT` from the orchestrator
container environment, which you set through `onDemand.orchestrator.env`, and samples every spawn. The
trace continues into the ClaudeRunner reconcile through the `claude.cloudeng.ps/traceparent`
annotation on the ClaudeRunner.
