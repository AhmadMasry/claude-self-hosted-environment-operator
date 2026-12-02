# Troubleshooting

Start with the environment's conditions and events, then the runners':

    kubectl -n <ns> describe cenv <env>          # conditions, Warning events
    kubectl -n <ns> get crun                     # on-demand: Phase, Session, Pod, Age (-o wide: Account, Reason)
    kubectl -n <ns> describe crun <env>-<orderID> # status.reason, status.message, events
    kubectl -n claude-selfhosted-operator-system logs deploy/claude-selfhosted-operator-controller-manager -c manager

Condition and event messages never contain the environment key, a JWT or an email; text taken from a
pod's termination message is redacted and truncated.

## Environment conditions

| Symptom | Cause | Fix |
| :- | :- | :- |
| `SecretFound=False`, reason `SecretMissing`, message `Secret "<name>" not found` | `spec.environmentSecretRef.name` names no Secret in the environment's namespace | Create the Secret in the same namespace (see the quickstart). The operator retries every 30 s and on any Secret change |
| `SecretFound=False`, reason `SecretKeyMissing`, message `Secret "<name>" has no key "<key>"` | The Secret exists but the key (default `environment-secret`) is missing or empty | Recreate it with `--from-file=environment-secret=./environment-secret`, or set `environmentSecretRef.key` |
| `Degraded=True`, message part `ConfigMapMissing: ConfigMap "<name>" not found` or `ConfigMap "<name>" has no key "<key>"` | `lifecycleHooks`, `wrapperScript` or `hostConfig` references a ConfigMap (or wrapper key) that does not exist | Create the ConfigMap or fix the reference. The `Degraded` message lists every active reason as `<Reason>: <message>` joined by `; ` |
| `Degraded=True`, `GracePeriodTooShort: terminationGracePeriodSeconds <n> is below the computed drain budget of <m> seconds` | `runner.terminationGracePeriodSeconds` is shorter than the drain path the settings need (`status.computedDrainBudgetSeconds`) | Raise it to at least the budget, or leave it unset so the operator uses the budget |
| `FleetAvailable=False`, reason `WorkloadApplyFailed`, message `could not apply <Kind> (<reason>): <error>` (the `(<reason>)` part is omitted when the error is not an API error) | The API server rejected a workload object or egress NetworkPolicy, or the operator could not read the `default/kubernetes` Endpoints for an on-demand environment's `<env>-egress-apiserver` policy (it reads them only when `--apiserver-endpoints` is empty). Common: a change to an immutable StatefulSet field (`fixed.persistentWorkspace.volumeClaimTemplate`); an `egressCIDRs` entry stored before CEL checked octet and prefix ranges, which the NetworkPolicy validation rejects with `could not apply NetworkPolicy (Invalid): ... spec.egress[1].to[<i>].ipBlock.cidr ...`; missing RBAC after a hand-edited ClusterRole. An Endpoints failure reads `could not apply NetworkPolicy (<reason>): read API server endpoints: <error>`. A message that begins `could not apply Deployment: builders:` means the operator could not build the fleet's pod, not that the API server refused it: that is an operator defect, report it with the message. In on-demand mode `<env>-egress` is applied only after `<env>-egress-apiserver`, so a failure never creates the default-deny policy without the orchestrator's API server allowance | Read the `<reason>`. For a StatefulSet template change, delete the StatefulSet with `--cascade=orphan` and let the operator recreate it, or revert the change. Fix the CIDR in `spec.runner.networkPolicy.egressCIDRs`. Reapply the installer or chart for RBAC |
| `FleetAvailable=False`, reason `WorkloadDeleteFailed`, message `could not delete <Kind> (<reason>): <error>` | The operator could not delete an object the environment no longer needs: an egress NetworkPolicy (for example after `spec.runner.networkPolicy.enabled` was turned off), or the runner ServiceAccount, Role or RoleBinding (for example after `spec.authorization` was removed). Up to 0.6.0 a failed NetworkPolicy delete was reported with reason `WorkloadApplyFailed` and the message `could not apply NetworkPolicy` | Read the `<reason>`. `Forbidden` usually means missing RBAC after a hand-edited ClusterRole: reapply the installer or chart. The operator retries, and the condition clears once the delete succeeds |
| `FleetAvailable=False`, reason `WorkloadUnavailable` | The fixed-fleet Deployment or StatefulSet is not yet available: pods pending, crashing or failing readiness | `kubectl -n <ns> get pods -l claude.cloudeng.ps/environment=<env>` and describe the pods |
| `Degraded=True`, `RunnerFailedStart: pod <pod> restarted <n> times with runs under 1m0s; last run: <line>` | A runner exits non-zero within a minute of starting, at least 3 times, most recently within 10 minutes (the product's definition of a failed start). `<line>` is the last `[runner:fatal]` or `error:` line of the termination message, redacted; or `no termination message; run kubectl logs --previous on the pod` | `kubectl -n <ns> logs <pod> -c runner --previous`. Typical: a revoked or wrong environment key, a `settings.lockToAccount` value that is not the account ID or email of a member of the environment's organization (`lock_to_account_id must be a user_<id> or an email address`), an unwritable `baseDir`, a wrapper script that exits |
| `FleetAvailable=False`, reason `HookImageUnset` (also in `Degraded`), message `operator has no hook image configured; set --hook-image or OPERATOR_IMAGE on the manager` | On-demand mode needs the operator image for the hook init container | The installer and chart set it; for a custom deployment pass `--hook-image=<operator image>` |
| `FleetAvailable=False`, reason `HookImageUnset` (also in `Degraded`), message `operator has no hook image configured; set --hook-image or OPERATOR_IMAGE on the manager; a fixed fleet with an access list does not run without it` | A fixed fleet with an access list installs the access check from the operator image. Without it the fleet is not started, and an existing runner Deployment is deleted: a fleet without the check would serve everyone | As above. Runner pods must be able to pull the operator image; set `podTemplate.imagePullSecrets` if it needs a pull secret |
| `AccessRestricted=False`, reason `AccessCheckPending`, message `<n> of <total> runner pods do not run the access check yet` | A fixed fleet with an access list in Enforce mode is rolling out pods that run the access check (in Audit mode the reason stays `AccessListAudited`). The pods without it serve every account until they are replaced | Wait for the rollout. If it does not finish, look at the new pods (`kubectl -n <ns> get pods -l claude.cloudeng.ps/environment=<env>`): an `install-access-check` init container that cannot pull the operator image, or a `LimitRange` whose minimums are above its default resources (requests 10m and 16Mi, limits 50m and 32Mi): set `fixed.accessCheckInstaller.resources` |
| `AccessRestricted=False`, reason `AccessCheckPending`, message `the runner pods could not be counted, so some may not run the access check yet` | The operator could not list the fleet's pods on this pass | Transient; it is retried. If it persists, read the manager log |
| `Degraded=True`, `AccessCheckBypassed: the command hook in lifecycle hooks ConfigMap "<name>" is ignored: ...` or `AccessCheckBypassed: SELF_HOSTED_RUNNER_EXEC_PATH in runner.env is ignored: ...` | The runner pods run the access check as their `--exec-path`, and the runner ignores a `command` hook and that variable once the flag is set. The check still runs; what was asked for does not | Move the program into `runner.wrapperScript`, which the check hands over to, and remove the `command` key or the variable |
| `FleetAvailable=False`, reason `OrchestratorUnavailable`, message `orchestrator deployment is not yet available` | The orchestrator pod is not Ready. Its readiness probe runs `/etc/claude/hooks/spawn-runner --probe-connected http://127.0.0.1:<healthPort>/healthz` and passes only when the body has `"connected": true`. Causes: the environment key is wrong or revoked; egress to `api.anthropic.com` is blocked (a NetworkPolicy without its CIDRs, a proxy that is not configured); the `install-hook` init container failed (image pull) | `kubectl -n <ns> logs deploy/<env>-orchestrator -c orchestrator` (look for authentication or connection errors); `kubectl -n <ns> logs deploy/<env>-orchestrator -c install-hook`; `kubectl -n <ns> port-forward deploy/<env>-orchestrator 8080` and `curl localhost:8080/healthz` to read `connected`. With `spec.runner.networkPolicy.enabled`, check that `<env>-egress` lists the right CIDRs and that `<env>-egress-apiserver` exists |
| `Degraded=True`, `AccessListMissing: ConfigMap "<name>" not found` or `ConfigMap "<name>" has no key "<key>"`, in Enforce mode followed by `: every session is refused` | `spec.authorization` names a ConfigMap or key that does not exist. In Enforce mode nobody can start a session and running sessions are stopped | Create the ConfigMap with the key, one account ID per line (see [access lists](docs/authorization.md)) |
| `Degraded=True`, `AccessListInvalid: ConfigMap "<name>" key "<key>": lines <n>, <m> are not account IDs (user_...) and are ignored` | Those lines of the access list are not account IDs: an email address, a typo, two IDs on one line. They are ignored; the other lines still apply. The text of the lines is never shown | Fix or remove the lines. Only `user_...` IDs are accepted; `#` starts a comment |
| `Degraded=True`, `EnvironmentKeyShared: Secret "<name>" key "<key>" is also the environment key of ClaudeEnvironment "<other>", which this access list does not restrict: sessions refused here can run there` | Another ClaudeEnvironment in the namespace registers runners with the same environment key and has no access list, a different one, or Audit mode. Both serve one Anthropic environment, so a session this list refuses stays queued and the other environment's runners can run it | Give the protected environment an environment key of its own (a separate environment in claude.ai and a separate Secret), or delete the other ClaudeEnvironment. The operator only sees environments in the same namespace that name the same Secret |
| `AccessRestricted=False`, reason `AccessListAudited` | `spec.authorization.mode` is `Audit`: the list is reported against but nobody is refused | Set `mode: Enforce` once the `UnauthorizedAudit` events name nobody who should have access |
| `SecretOnRunners=True`, reason `FixedModeSecretOnPods` | Expected in fixed mode: every runner pod mounts the environment key | Use on-demand mode to keep the key off runner pods (see [hardening](docs/hardening.md)) |
| The environment has no status at all | The manager does not watch its namespace (`--watch-namespaces`), or the manager is not running | See [watch-namespaces](#--watch-namespaces-mistakes) |

## On-demand runners (ClaudeRunner `status.reason`)

| Reason | Meaning | Fix |
| :- | :- | :- |
| `SpawnTimeout`, message `pod did not start within <n> seconds (<reason>: <message>)` | The pod was not Running within `onDemand.orchestrator.expectedSpawnSeconds`; the operator deleted it. The inner reason is the container's waiting reason (for example `ErrImagePull`, `ImagePullBackOff`) or the scheduling reason (`Unschedulable`), else `PodPending` | Fix scheduling or the image; raise `expectedSpawnSeconds` if pulls are slow (`hookTimeoutSeconds + 5` must stay below it) |
| `WorkOrderMissing` | The work-order Secret `<orderID>-work-order` was not found. The runner waits as `Pending` and fails with this reason once `expectedSpawnSeconds` have passed | Usually the hook died between its creates, or something deleted the Secret. Check the orchestrator log line for that `orderID` |
| `PodLost`, message `runner pod <pod> was deleted before it finished` or `runner pod <pod> disappeared before it finished` | The pod was deleted (`kubectl delete pod`, an eviction, a node drain) while its runner was still running, or it disappeared before the operator saw it end. The first message is set as soon as the pod is marked for deletion, even when the runner then hands the session back and exits 0; a refusal runner's pod is the exception, and its runner ends `Unauthorized` once the operator sees the pod finished. A pod that is gone before the operator sees it end gives the second message, a refusal runner's included, as in 0.6.0. The pod is never re-created, because its work order is single-use | The session is re-offered by Anthropic. Look for node pressure, a drain or a manual delete |
| `EnvironmentMismatch` | No pod is created. Messages: `ClaudeRunner is not controlled by ClaudeEnvironment "<env>" named in spec.environmentRef`, `controller owner UID does not match ClaudeEnvironment "<env>"` (the environment was deleted and recreated), `ClaudeEnvironment "<env>" is not in on-demand mode` | ClaudeRunners are created by the hook only. Delete stray ones; after recreating an environment, old runners fail this way and are cleaned up by their TTL |
| `WorkOrderMismatch`, message `work-order Secret "<name>" does not belong to environment "<env>"` | No pod is created. The Secret named in `spec.workOrderSecretRef` lacks the `claude.cloudeng.ps/environment=<env>` label, or is controlled by another environment or ClaudeRunner (or by nothing). It also happens when an order is redelivered after its earlier runner was TTL-deleted but before that runner's Secret was garbage-collected | Nothing to do for a redelivery: the order is re-offered and the Secret disappears with its old owner. Otherwise find what created or relabelled the Secret; the operator's hook never does |
| `PodMismatch`, message `pod <pod> is not controlled by this ClaudeRunner` | A pod with the runner's name already exists and is not controlled by this ClaudeRunner (for example left from a deleted runner of the same name, or created by hand). The operator never deletes it | Inspect and delete the pod yourself if it is stray; the runner stays failed and expires after its TTL |
| `EnvironmentMissing`, message `ClaudeEnvironment "<env>" not found` | The environment was deleted | None; the runner expires after `runnerTTLSecondsAfterFinished` |
| `Unauthorized`, message `account user_... is not on this self-hosted environment's access list; ...`, `this session has no user account ID, ...` or `this self-hosted environment's access list is unavailable, ...` | The environment's access list (`spec.authorization`) does not allow the runner's account, or the list is missing. No pod is created, and a pod that was running is deleted: this is how a session ends when its account is taken off the list. With `authorization.refusal: InSession` the runner is a refusal runner (`spec.refused: true`): its pod, labelled `claude.cloudeng.ps/refusal=true`, ran for a few seconds to fail the session with this message and never started Claude. A message ending in `the refusal pod failed (...), so the session may not show this` means the pod did not get that far, for example `init container install-refusal exited with code 137 (OOMKilled)`: raise `onDemand.orchestrator.hookInstaller.resources`. On a warm pool with an access list, a standby runner (`spec.standby: true`) ends this way with `the access check refused session <id> (account <id>) on this self-hosted environment; the runner reported the refusal to the session` when its pod's check refused a session, with the list's message when the account in its pod's lock was taken off the list, with `this standby runner's pod does not run the access check, because it started before the access list applied; ...` in Enforce mode, and with `this standby runner's pod runs the access check in Audit mode, because it started before the environment enforced its access list; ...` when the environment was switched from Audit to Enforce and the pod had recorded no session. A runner that was pre-warmed before the environment got its access list (no session, `spec.standby` unset) ends in Enforce mode with `this pre-warmed runner was requested before the access list applied, so its pod does not run the access check; ...` | Add the account ID to the ConfigMap if the person should have access (`kubectl -n <ns> get crun -o wide` shows it). See [access lists](docs/authorization.md) |
| `PodFailed`, message `exit code <n> (<reason>): <line>`, `pod failed: <reason>` or `pod phase Unknown: node unreachable` | The runner process exited non-zero (the line is the last `[runner:fatal]` or `error:` line, redacted), the pod failed, or its node became unreachable | `kubectl -n <ns> logs <pod> -c runner` while the pod still exists (until the TTL, default 300 s) |

The hook writes one JSON line per run to the orchestrator's output with `orderID`, `sessionID`,
`accountID`, `attempt`, `outcome` (`submitted`, `redelivered`, `at_capacity`, `denied`, `error`),
`authorization`, `exitCode` and `error`. Exit code `1` is retryable (at capacity, transient API errors); `2`
is non-retryable (the access list refused the creator, or the API rejected the request) and counts towards
the product's circuit breaker. A session that fails at once with `account user_... is not on this
self-hosted environment's access list` in the environment's Activity tab was refused by the hook: outcome
`denied`, `"refusal":"hook"`, no ClaudeRunner. The person's own client keeps waiting in that case; set
`authorization.refusal: InSession` to make it stop and show the reason. With that setting a refusal reads
`"outcome":"submitted","authorization":"denied","refusal":"session"`, and the hook still refuses by itself
(`"refusal":"hook"`) when the request is one of Anthropic's automatic retries (`"spawnReason":"runner_reported_failure"`
after the refusal pod has reported, `"no_runner_registered"` when it never started), carries no reason, or
arrives while five refusal runners are unfinished; the `warning` field says which. An `error` with exit code `1` that mentions `read the access list` means the hook
could not read the access list and refused nobody for good: Anthropic sends the request again. With
`forbidden` in it, the orchestrator Role has not caught up with a change of `spec.authorization` yet, which
takes a moment; if it persists, check that the environment reconciles (`kubectl describe cenv`).

## Access check (fixed fleets and warm pools)

On a fixed fleet or a warm pool with an access list, the runner pod's
[access check](docs/authorization.md#fixed-fleets-and-warm-pools-the-access-check) decides before Claude
starts, and the person sees its line under the failed session. `Access denied: ...` is a verdict of the list;
the lines below are not, and each means the session was not started (in Audit mode the second one starts it):

| Line the person sees | Meaning | What to look at |
| :- | :- | :- |
| `Access check failed: this session's identity could not be verified on this self-hosted environment` | `claude self-hosted-runner decode-token` rejected the session's token (signature or expiry, or Anthropic's key endpoint could not be reached), or a claim is not what the check requires (`iss` is `ccr`, `ccr:role` is `session_worker`, `act.sub` starts with `user:` or with `agent:` with no account ID, `ccr:account_id` is a `user_...` ID equal to `act.sub` without `user:`), or the token repeats one of those claims. It also happens when `$CLAUDE_RUNNER_CLAUDE_BIN` is a bare name, such as `claude`, that is not found in the runner image's `PATH`, so the check could not run the verifier at all | Egress from the runner pods to `api.anthropic.com` (the NetworkPolicy's `egressCIDRs`, a proxy); the runner image's Claude Code version. If `$CLAUDE_RUNNER_CLAUDE_BIN` is a bare name, the runner image's `PATH`, not egress: it must contain the directory that holds that name. The runner container log has a line `access-check session=- account=- result=identity_failed` |
| `Access check failed: this self-hosted environment could not check its access list just now; try again` | The check could not read the list or read or write the pod's lock: the API server could not be reached or refused the request | With `runner.networkPolicy.enabled`, that `<env>-egress-apiserver-check` exists and lists the API server's addresses; that the Role and RoleBinding `<env>-runner` exist and are bound to the pods' ServiceAccount (`kubectl -n <ns> get pod <pod> -o jsonpath='{.spec.serviceAccountName}'`). The log line is `result=check_failed`. It also happens once after the access list is removed from a warm pool, on a standby pod that still carries the check |
| `Access check failed: this runner is being replaced; the session is retried on another runner` | The pod's lock records a refusal, or was written by an earlier runner in the pod than the one that took this session (on a fixed fleet, the kubelet restarted the runner in the same pod after its session; the check compares the runner's start that the lock records, `runnerStartTicks`, with its own, or, when either lacks it, the runner's start time with the lock's `checkedAt`), or names another account when the check could not tell which runner wrote it: the check waited 60 seconds for the pod to be replaced and it was still there. When the kubelet restarted the runner after the lock was written, also within the same second, the operator deletes the pod once that runner's readiness probe has passed (one second after it starts, then every two seconds), so the operator was not running or could not delete the pod in that time | Whether the operator is running and reconciles the environment (`kubectl describe cenv`, the manager log, which names a pod it could not delete): replacing the pod is its job, and a pod it replaces in time shows the person no failure. The log line is `result=being_replaced` |
| `Access check failed: this runner is busy with another person's session; your session is retried on another runner` | The session reached a runner that is still serving another account's session: the pod's lock names that account, and with `runner.capacity` above 1 the runner's free slots take only that account's sessions. Claude was not started, in Enforce and Audit mode alike, and Anthropic retries the session on another runner | The account in the pod's lock (`kubectl get crlock`), the environment's `runner.capacity` and `fixed.replicas`: more replicas, or a capacity of 1, leave fewer sessions to reach a busy runner. The log line is `result=runner_busy` |
| `Access check failed: this self-hosted environment could not start Claude after the access check` | The check passed but could not start the next program: `runner.wrapperScript`, or `$CLAUDE_RUNNER_CLAUDE_BIN` | That the wrapper's ConfigMap key exists and is executable, and the runner image. After the check's `result=allowed` or `result=audit` line, the log has a second line for the session, `result=start_failed error="<the operating system's error>"` |

The check writes one line per decision to the runner container's log:

    kubectl -n <ns> logs <pod> -c runner | grep access-check
    kubectl -n <ns> get crlock            # Pod, Account, Refused, Age: one lock per pod that ran a check

## Events

| Event | Meaning |
| :- | :- |
| Normal `OrphanedWorkOrderDeleted`, `deleted unreferenced work-order Secret <name>` | The sweep removed a work-order Secret older than `expectedSpawnSeconds` with no ClaudeRunner, left by a hook that stopped between its two creates. An occasional one is harmless; a steady stream means the hook keeps dying (orchestrator restarts, a too-low `hookTimeoutSeconds`) |
| Normal `Created`, `created <Kind> <name>` | The operator created a workload or orchestrator object |
| Normal `FleetAvailable` | `FleetAvailable` turned `True` |
| Warning `SecretMissing`, `SecretKeyMissing`, `WorkloadApplyFailed`, `WorkloadDeleteFailed` | As the conditions above |
| Warning `ConfigMapMissing`, `GracePeriodTooShort`, `RunnerFailedStart`, `HookImageUnset`, `AccessListMissing`, `AccessListInvalid`, `EnvironmentKeyShared`, `AccessCheckBypassed` | Emitted once when the degradation starts, not on every reconcile |
| On a ClaudeRunner: Warning `Unauthorized`; Warning `UnauthorizedAudit` | The access list refused or stopped the runner; in Audit mode, it would have. The message carries the account ID |
| On a ClaudeEnvironment (fixed fleet): Warning `Unauthorized`, `deleted runner pod <pod>, which served session <id>: <reason>`, `replaced runner pod <pod>, which served session <id>: <reason>` or `replaced runner pod <pod>: the access check refused session <id> (account <id>) on this self-hosted environment; ...` | The operator deleted a fleet pod whose account was taken off the list, or replaced one whose runner had exited after a refused session or a session of an account the list now refuses. Counted once in `claude_operator_runners_total{outcome="unauthorized"}` |
| On a ClaudeEnvironment (fixed fleet): Warning `UnauthorizedAudit`, `runner pod <pod> served session <id>, which the access list would have refused; audit mode let it run: <reason>` | Audit mode, reported when the pod is replaced |
| On a ClaudeRunner: Normal `PodCreated`, `RunnerSucceeded`; Warning `PodBuildFailed`; Warning with the failure reason | Runner lifecycle |
| On a ClaudeRunner: Warning `PodBuildFailed`, `could not build the runner's pod: <error>` | The operator could not build the runner's pod. The runner stays `Pending` and the operator retries with backoff; the manager's log has the same error. No setting causes it: it is a defect in the operator, to report with the event's message |

## Admission and validation errors

| Error | Cause |
| :- | :- |
| `ValidatingAdmissionPolicy '...orchestrator-secrets' ... denied request: an orchestrator ServiceAccount may only manage its own environment's Secrets named *-work-order` | An `<env>-orchestrator` identity wrote a Secret that is not its own work order (wrong name, label `claude.cloudeng.ps/environment` not equal to `<env>`, or a `type` other than `Opaque`). The operator's hook never does; investigate anything else using that ServiceAccount |
| `... orchestrator-runners ... denied request: an orchestrator may only create ClaudeRunners owned by its own ClaudeEnvironment that reference their own work order` | Same, for ClaudeRunners |
| `ValidatingAdmissionPolicy '...runner-locks' ... denied request: a runner pod may only create its own lock: named after the pod's UID, with spec.podName the pod's name, the pod as the only owner and no finalizers` | Something created a ClaudeRunnerLock that is not the creating pod's own, that carries finalizers, or with a token not bound to a pod. The access check never does; investigate anything else using the runner ServiceAccount |
| `no matches for kind "ValidatingAdmissionPolicy"` during install | Kubernetes older than 1.30. Install with `admissionPolicy.enabled=false`, or remove `../admission` from the kustomization |
| `runner.image must carry a tag or digest and must not use :latest` | Use `<image>:<tag>` (not `latest`) or `<image>@sha256:<64 hex>` |
| `baseDir must not be /etc/claude, /home/runner or /tmp`, `volumeMounts must not target /etc/claude, /home/runner or /tmp` | These paths belong to the operator's mounts |
| `env may not set operator-owned variables` | `runner.env` names `SELF_HOSTED_RUNNER_HOST_CONFIG_DIR`, `SELF_HOSTED_RUNNER_CLIENT_LABEL` or `SELF_HOSTED_RUNNER_ENVIRONMENT_SECRET`. Use `runner.hostConfig`, `settings.clientLabel` and `environmentSecretRef` |
| `orchestrator.env may not set operator-owned variables` | `onDemand.orchestrator.env` names a `CLAUDE_OPERATOR_*` variable, which the operator sets for the hook. Use `onDemand.maxConcurrentRunners` and `onDemand.orchestrator.hookTimeoutSeconds` instead |
| `extraArgs may not set operator-owned flags` | Use the matching spec field instead |
| `egressCIDRs must be IPv4 CIDRs` | One entry is not `a.b.c.d/n` with every octet 0 to 255 and `n` 0 to 32 |
| `spec.onDemand.orchestrator.env: Too many: 65: must have at most 64 items` | `onDemand.orchestrator.env` is capped at 64 entries, like `runner.env`. Move bulk configuration into the image or a mounted file |
| `hookTimeoutSeconds + 5 must be below expectedSpawnSeconds`; `spec.onDemand.orchestrator.hookTimeoutSeconds` below 15 | The first mirrors the orchestrator's own startup check (the timeout plus its 5-second kill grace must stay below the spawn lease); the hook needs at least 15 s, because its deadline is the timeout minus 10 s |
| `authorization cannot be combined with --lock-to-account (runner.settings.lockToAccount, runner.extraArgs or SELF_HOSTED_RUNNER_LOCK_TO_ACCOUNT in runner.env): a pre-locked runner serves one account, so the list could act on that account only` | An environment with an access list also pre-locks its runners, in any mode. Remove one of the two: `lockToAccount` without a list for one person, a list for several (see [access lists](docs/authorization.md#limits)). An environment stored before the rule keeps running and is refused at its next `spec` edit (see [upgrade](docs/upgrade.md#notes-for-the-access-lists-on-fleets-and-pools-release)) |
| `authorization cannot be combined with fixed.persistentWorkspace` | A persistent workspace requires `lockToAccount`, which an access list excludes. Remove one of the two |
| `exactly one of spec.fixed or spec.onDemand must be set`, `onDemand requires runner.capacity == 1`, `useAnthropicGitProxy requires runner.capacity == 1`, `fixed.persistentWorkspace requires runner.settings.lockToAccount` | Spec shape rules |
| `metadata.name must be at most 63 characters: ...`, `metadata.name must be at most 45 characters with fixed.persistentWorkspace: ...` | Every object the operator creates carries the environment's name in the label `claude.cloudeng.ps/environment`, which Kubernetes limits to 63 characters. With a persistent workspace, Kubernetes also labels each pod of the StatefulSet `<env>-runner` with `<env>-runner-<revision hash>`, and the hash has up to 10 characters. Choose a shorter name: a name cannot be changed, so create the environment again under the new name and delete the old one |
| `exactly one volume source must be set` | A `podTemplate.volumes` entry sets none or several sources |
| `unknown field "spec.runner.podTemplate.hostNetwork"` (or `hostPID`, `privileged`, ...) | Fields that would break Restricted Pod Security are not part of the API |

## Pod Security violations

`pods "<name>" is forbidden: violates PodSecurity "restricted:latest": ...` appears as a `FailedCreate`
event on the ReplicaSet (fixed fleet, orchestrator) or in the manager log for an on-demand runner pod.
The operator's pods are Restricted-compliant, so the cause is something that changes them after the
operator: a mutating webhook or sidecar injector (service mesh, security agents) adding privileged fields.
Exclude the namespace from the injector, or label the pods out of it. A container that fails with
`container has runAsNonRoot and image will run as root` is the runner image: build it with a non-root
`USER` (see `examples/runner-image`).

## `--watch-namespaces` mistakes

- An environment in a namespace not in the list is never reconciled: no status, no events, no pods.
  Add the namespace (Helm `watchNamespaces`, comma-separated) and restart the manager.
- The manager log shows `unable to get: <ns>/<name> because of unknown namespace for the cache` when it is
  asked about an object outside the list.
- The Secret and ConfigMaps an environment references must live in the environment's own namespace.
- With the chart's `rbac.namespaced=true` the manager gets a Role in the release namespace and in each
  namespace listed in `watchNamespaces`; an empty list means the release namespace only. An environment
  elsewhere is both unwatched and unauthorised, so add its namespace to the list. A namespaced Role cannot grant `get`
  on the `default/kubernetes` Endpoints, so in this mode `networkPolicy.apiServerEndpoints` is required
  whenever an on-demand environment, or a fixed fleet or warm pool with an access list, sets
  `spec.runner.networkPolicy.enabled`. Without it those environments report `FleetAvailable=False`, reason `WorkloadApplyFailed`, message
  `could not apply NetworkPolicy (Forbidden): read API server endpoints: ...`. Set the value to the
  `ip:port` pairs from `kubectl get endpoints kubernetes -n default` (for example
  `--set 'networkPolicy.apiServerEndpoints={172.18.0.2:6443}'`); the chart passes it as the manager flag
  `--apiserver-endpoints`, and the operator then builds `<env>-egress-apiserver` from it without reading
  Endpoints. Update it if the API server addresses change.

## More detail: log level and tracing

- Manager log level: `--log-level=debug` (`debug`, `info`, `error`) and `--log-format=text` for readable
  output (default `json`). With kustomize, add the flags to the manager container args; with Helm,
  `--set 'manager.args={--leader-elect,--log-level=debug}'`.
- Runner and orchestrator log level: `runner.settings.logLevel` and `onDemand.orchestrator.logLevel`
  (`info` or `debug`). This is the level of the `claude self-hosted-runner` process, not of the Claude Code
  session it runs: `debug` adds `[DEBUG] [runner:api]` and `[runner:session]` lines (polling, session
  claim, token issue, spawn, release) to the pod's log, which is what to read when a session never starts,
  is requeued or is released unexpectedly.
- Claude Code's own log: each session's child writes a separate debug log under the session's config
  directory, `<baseDir>/_sessions/<session>.claude-config/claude-code-debug.txt`; when a session fails,
  the runner prints that path in its log and shows the tail in claude.ai/code. Its level is set through the
  session's environment, not through `logLevel`: add `CLAUDE_CODE_DEBUG_LOG_LEVEL` (`verbose`, `debug`,
  `info`, `warn`, `error`; default `debug`) to `runner.env`. `runner.settings.removeSessionState` deletes
  the file at session end, so leave it off while debugging. To record the prompts a session receives, see
  [session audit](docs/customization.md#session-audit-prompts-on-the-pods-stdout).
- Tracing: set an OTLP gRPC endpoint with `--tracing-endpoint` (Helm `tracing.endpoint`; defaults to
  `OTEL_EXPORTER_OTLP_ENDPOINT`) and `--tracing-sample-ratio` (Helm `tracing.sampleRatio`, default 0.1). For
  the hook, set `OTEL_EXPORTER_OTLP_ENDPOINT` through `onDemand.orchestrator.env`; it samples every spawn,
  and the trace continues into the ClaudeRunner reconcile through the
  `claude.cloudeng.ps/traceparent` annotation until the runner reaches a terminal phase.
