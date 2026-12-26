# Changelog

All notable changes to this project are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [Unreleased]

## [0.7.2] - 2026-12-26

### Changed

- Dependencies: Ginkgo 2.40.4 and Gomega 1.47.5; the release workflow's `action-gh-release` 3.1.1; helm-docs
  1.16.1; the indirect `github.com/go-openapi/swag` modules 0.31.0, `prometheus/common` 0.75.0, grpc-gateway
  2.35.0, `cenkalti/backoff` 7.1.3, `golang.org/x/exp` and `google.golang.org/genproto` modules refreshed;
  the reply-sink build image digest refreshed. `k8s.io/*` stays at 0.37.4: no controller-runtime release
  supports Kubernetes 0.38 yet. No behaviour change.

## [0.7.1] - 2026-12-12

### Changed

- Dependencies: `k8s.io/*` 0.37.4, OpenTelemetry 1.48.0, Ginkgo 2.36.0 and Gomega 1.45.0; golangci-lint
  2.16.0; Helm 4.3.3 in the test and release workflows; the indirect `golang.org/x/*`, gRPC 1.86.0,
  `google.golang.org/genproto` and `github.com/go-openapi` modules refreshed; the reply-sink build image
  digest refreshed. `golang.org/x/exp` moves again: its newest revision requires a tagged
  `golang.org/x/tools`. No behaviour change.

## [0.7.0] - 2026-12-03

### Added

- `spec.fixed.accessCheckInstaller.resources` sets the resources of the `install-access-check` init container
  on a fixed fleet with an access list, in place of the defaults (requests 10m CPU and 16Mi memory, limits
  50m and 32Mi), so a namespace `LimitRange` with higher minimums no longer rejects every fleet pod. A fleet
  that does not set it keeps its pod template; setting or changing it replaces the fleet's pods.
- A ClaudeRunner whose pod the operator cannot build gets a Warning event `PodBuildFailed`, `could not build
  the runner's pod: <error>`, instead of staying `Pending` with nothing on it that says why; no setting causes
  it, it is a defect in the operator to report.
- A ClaudeRunnerLock records the runner that wrote it in a new optional field, `spec.runnerStartTicks`: the
  start of the runner container's first process, in clock ticks since the node booted. The access check
  compares it with its own runner's to tell whether the runner that took a session is the one that wrote
  the pod's lock. A lock without the field is judged by the times, as before: the check writes one when it
  cannot read the value, and the API server stores every lock without it until its lock CRD is updated
  (see [upgrade](docs/upgrade.md)).

### Changed

- On a fixed fleet with an access list, the runner container's readiness probe starts one second after the
  runner and runs every two seconds (`initialDelaySeconds: 1`, `periodSeconds: 2`), instead of after five
  and every ten. The operator replaces such a pod once its restarted runner is ready, so the pod goes, and a
  session waiting for it starts, sooner. `failureThreshold: 15` keeps a failing runner reported not ready
  after about 30 seconds, as before. The fleet gets the probe when it next rolls: a fleet with an access
  list rolls whenever an upgrade changes the operator image. Other pods, an unprotected fleet's included,
  keep their probes and do not roll.
- The API server rejects a ClaudeEnvironment whose name is longer than 63 characters, or longer than 45 with
  `fixed.persistentWorkspace`, with `metadata.name must be at most 63 characters: ...` or `metadata.name must
  be at most 45 characters with fixed.persistentWorkspace: ...`. Such a name was accepted before, and then the
  objects named or labelled after it failed one by one with errors that did not name the cause: past 63
  characters every object, because each carries the name in the label `claude.cloudeng.ps/environment`; past
  45 with a persistent workspace the StatefulSet's pods, whenever their revision label
  `<name>-runner-<hash>`, whose hash has up to 10 characters, came out longer than the 63 characters
  Kubernetes allows. With `fixed.persistentWorkspace` it also rejects a name that contains a dot, with
  `metadata.name must not contain a dot with fixed.persistentWorkspace: ...`: Kubernetes refuses a dot in
  the name of the StatefulSet `<name>-runner`, so such an environment was accepted and then never got its
  StatefulSet, with `FleetAvailable` `False`, reason `WorkloadApplyFailed`.

  The rules also apply to an environment that already exists with such a name, from the moment the CRD is
  upgraded: a name longer than 63 characters in any mode, or, with a persistent workspace, longer than 45 or
  with a dot. An environment with a dot in its name and a persistent workspace never had its StatefulSet. An
  environment named over 63 characters could not create its objects; one with a persistent workspace and a
  name of 46 to 54 characters could create its pods only while its StatefulSet's revision hash happened
  to be short, which gets rarer with every extra character; with 55 characters or more it never could,
  whatever the hash. The operator keeps applying its objects, but its
  status and conditions stop updating, and with them the events the operator sends when a status changes;
  events it sends directly, such as a failed apply, still appear. The manager logs the rule's message on
  every retry, and no edit to it is accepted. The remedy is to delete it and create it
  again under a shorter name, or one without a dot. With a persistent workspace the volume claims are named
  after the old name
  (`workspace-<name>-runner-<n>`): the StatefulSet leaves them in place, and their data does not follow to
  the new environment's claims by itself. See [upgrade](docs/upgrade.md#when-the-crd-schema-gets-stricter)
  for a command that lists such environments before upgrading.
- The API server rejects a ClaudeEnvironment without `spec` with `spec: Required value`; it was accepted
  before, and the operator then reported a missing Secret. Such an environment never worked; one stored
  before the upgrade keeps getting its status updates and can be deleted, but any edit that does not add
  `spec`, such as a label or an annotation, is refused.
- The API server rejects a ClaudeEnvironment whose `spec.authorization.allowedAccountsFrom.configMapKeyRef`
  or `spec.runner.wrapperScript` has a `name` that cannot be a ConfigMap's name (lower-case letters, digits,
  `-` and `.`, each part between dots starting and ending with a letter or digit) or a `key` that cannot be
  a key in a ConfigMap (letters, digits, `-`, `_` and `.`, not `.` and not starting with `..`), with `name
  must be a ConfigMap name: ...` or `key must be a ConfigMap key: ...`, and a name or key over 253
  characters with the API server's `Too long` message. Such a reference never worked: the access list showed
  `AccessListMissing`, the wrapper script's runner pods could not start. On Kubernetes 1.30 to 1.32 an
  environment stored with one that breaks the character rules stops getting status updates until the
  reference is corrected; see
  [upgrade](docs/upgrade.md#when-the-crd-schema-gets-stricter).
- A failed delete of an object an environment no longer needs (an egress NetworkPolicy) is reported with
  the new reason `WorkloadDeleteFailed` instead of `WorkloadApplyFailed`, on `FleetAvailable` and the Warning
  event, and its message says `could not delete NetworkPolicy` instead of `could not apply NetworkPolicy`;
  alerts keyed on `WorkloadApplyFailed` no longer see it. `WorkloadApplyFailed` means a failed apply.
- `make lint` also lints the kind suite (`test/e2e`) and the chart contract test (`test/chart`), which build
  only with the `e2e` and `chart` tags and were skipped before.

### Fixed

- An on-demand runner whose environment name is cut to fit 63 characters next to the order ID was named
  `<cut name>.-<orderID>` when the cut landed just after a dot, which is not a valid object name, so its
  ClaudeRunner and pod could not be created. The cut now drops trailing dots as well as dashes.
- On a fixed fleet with an access list, a session that waited in the queue while a pod was being replaced
  failed once with `Access check failed: this runner is being replaced; the session is retried on another
  runner`, or lost its runner, and then waited five minutes or more for Anthropic's retry. The operator
  deleted the pod as soon as its runner had exited, and the stop signal reached the runner the kubelet had
  just restarted before that runner could act on it, so the runner stayed registered and took the session.
  The operator now deletes the pod once the restarted runner's readiness probe has passed: the runner hands
  such a session back, and another runner starts it with no failure shown. Against a real environment, with
  the faster readiness probe described in the entry on it under Changed, three sessions queued behind a
  one-pod fleet were all served with no failure, each starting 10 to 12 seconds after the previous person's
  runner had exited.
- A session that reached a runner busy with another account's session (a pod that runs the access check,
  with `runner.capacity` above 1) waited 60 seconds and then failed with `this runner is being replaced`,
  which it was not. It now fails at once with `Access check failed: this runner is busy with another
  person's session; your session is retried on another runner`, in Enforce and Audit mode alike, and the
  runner container's log says `result=runner_busy`. Anthropic retries the session on another runner.
- A warm pool switched from `Audit` to `Enforce` now stops each standby runner whose pod runs the access
  check in Audit mode and has no lock, as `Failed` with reason `Unauthorized`. Audit mode can start a
  session whose lock could not be written, and that session kept running under `Enforce` for an account
  nobody had checked against the list. An idle pod stopped this way is replaced by a new pre-warmed one.
- A runner that a warm pool pre-warmed before its environment got an access list is stopped in Enforce
  mode with a message that names the reason: `this pre-warmed runner was requested before the access list
  applied, so its pod does not run the access check; it was stopped so that it serves no session
  unchecked`. It was stopped before too, but with the message of a session without a user account ID.
  The Audit-mode event for such a runner carries the same reason.
- An environment switched from `onDemand` to a protected fixed fleet while runner pods of its
  ClaudeRunners were still running treated those pods as fleet pods. The environment controller could
  delete a finished standby pod before the ClaudeRunner controller had recorded the runner's outcome,
  reported a refusal on the environment that the ClaudeRunner controller also reported, and counted the
  pods in `AccessCheckPending`. A pod a ClaudeRunner controls is now left to the ClaudeRunner controller.
- A ClaudeRunner whose pod is deleted while its runner is still running (`kubectl delete pod`, an
  eviction, a node drain) now ends `Failed` with reason `PodLost` and the message `runner pod <pod> was
  deleted before it finished`, as soon as the pod is marked for deletion. It ended `Succeeded`, because
  the runner hands the session back on SIGTERM and exits 0. A runner that had finished before the
  deletion was requested keeps its own outcome. A pod that had started gives the runner its
  `status.startedAt`, and its spawn duration once the operator sees it running, also when it first sees it
  running as it is deleted.
  A refusal runner (`authorization.refusal: InSession`) whose pod is deleted still ends `Unauthorized` once
  the operator sees its pod finished, and counts as `unauthorized`, as before; a refusal pod that is gone
  before the operator sees it finished still ends the runner `PodLost`, as in 0.6.0.
- Removing `runner.podTemplate.serviceAccountName` from a fixed fleet without an access list left the pods
  running as the removed ServiceAccount: the API server copies the name into the deprecated field
  `serviceAccount`, which the operator's apply did not own, and read it back as the name. The operator now
  applies both fields with the same value, so removing the name clears both, and on its next pass it
  clears a ServiceAccount that earlier versions left in a fleet's pod template this way.
- The access check read a token's claims without regard to case and kept the last of two equal keys, so
  `ISS` counted as `iss` and a repeated `iss` was decided by its last value. It now reads `iss`,
  `ccr:role`, `ccr:account_id`, `ccr:session_id`, `act` and `act.sub` by their exact names, ignores a key
  in another case like any unknown key, and refuses a token that repeats one of them, as an identity that
  could not be verified.
- A runner image that set `CLAUDE_RUNNER_CLAUDE_BIN` to a bare name, such as `claude`, had the session's
  token verified and then failed every session with `could not start Claude after the access check`: the
  verifier was looked up in `PATH`, the hand-over to Claude was not. The access check now looks the name up
  in `PATH` once and uses that file for both; a name it cannot find fails the session as an identity that
  could not be verified, before anything is started.
- When the access check let a session start but Claude, or the environment's wrapper script, could not be
  started, the person saw `could not start Claude after the access check` while the runner container's log
  said only `result=allowed`. The check now writes a second line for the session, `result=start_failed`
  with the operating system's error text (for example `error="no such file or directory"`).
- On a fixed fleet with an access list, one runner lock that could not be handled (a pod whose delete
  failed, or whose cached copy was out of date, or a lock that could not be removed) put off every later
  lock of the environment to the retried pass, including the pod of a person just taken off the list. The
  operator now handles the other locks on the same pass and retries the failed ones. A list or an
  environment that cannot be read still ends the pass at once.
- A standby runner that refused a session and finished keeps its pod until its TTL; a pod read that failed
  for a moment made the operator take the runner for one it had stopped and delete that pod early. A read
  that fails for any reason other than "not found" is now retried, and nothing is deleted on that pass.
- When the operator could not delete the runner ServiceAccount, Role or RoleBinding of an environment that
  no longer needs them, it retried without saying why. It now sets `FleetAvailable` to `False` with reason
  `WorkloadDeleteFailed` and the message `could not delete <Kind>`, and emits a Warning event, as it does
  for a failed apply.
- An operator without its hook image (`--hook-image`) left an environment's runner ServiceAccount, Role and
  RoleBinding as they were until the image was set, so the ones of an access list removed in the meantime
  stayed. They now follow the environment on every pass. The `AccessRestricted` message of a protected
  fixed fleet or warm pool no longer says that the check runs in the runner pods while no new pod can be
  given it; it ends with `no new pod starts with the check until the operator's hook image is set`.
- On a fixed fleet with an access list, a runner the kubelet restarted within the second in which the
  pod's lock was written was taken for the runner that wrote the lock, by the access check and by the
  operator alike. The pod was not replaced and went on serving: a session of the lock's account started in
  it, and a session of another account failed with `this runner is busy with another person's session`.
  The comparison also rested on the node's clock and boot time, so a clock step could move a runner's start
  across the lock's second. Now the lock records the runner's start in clock ticks since the node booted,
  and the check compares it with its own runner's; that comparison does not depend on the clock (within
  one boot of the node two runners never share the value), while the operator still decides from the
  container's times on the node's clock. The operator also counts a running runner as gone when its
  previous run ended at or after the lock was written. So a session that reaches such a runner is held, and
  the operator replaces the pod once the restarted runner is ready; when the node's clock was set back since
  the lock was written, which the operator cannot see, the check answers by the times, as before.
- `claude_operator_runner_spawn_duration_seconds` could count one on-demand runner twice, when the operator's
  write of its `Running` status failed and was retried; a runner now gives at most one sample, taken once
  the operator has stored the status of the pass that first saw its pod running.

### Security

- The ServiceAccount `<env>-runner` that the operator creates for the pods that run the access check sets
  `automountServiceAccountToken: false`, so another pod that names it gets no token mounted unless that pod
  asks for one. The operator's own pods are unchanged: they set the field themselves and get the check's
  token from their projected volume.

### Docs

- The access check on fixed fleets and warm pools was run against a real Anthropic environment on
  2026-12-02; `docs/authorization.md` records what was seen. The run found the problem described under Fixed,
  a session queued while a fleet pod was being replaced that failed once or lost its runner, which this
  release fixes.
- The fixed-fleet cases were run again on 2026-12-03 with this release's operator and two accounts of one
  organization: the account that was not on the list was refused at each of Anthropic's attempts, and its
  next session started once the account was on the list. `docs/authorization.md` records what was seen.
- The `runner-locks` admission policy and the installation of the CRDs were run once against the API servers
  of Kubernetes 1.30 to 1.36 (envtest).
- New limit in `docs/authorization.md`: keep `shareProcessNamespace` off on pods that run the access check.
- `docs/authorization.md` says how long stopping a session can take: the deleted pod has its whole
  termination grace period, and `runner.settings.drainWaitSeconds` and `deferShutdownMaxMinutes` lengthen
  it, so a removed person's session can go on for up to that long.

## [0.6.0] - 2026-12-02

The access check on fixed fleets and warm pools is tested on envtest and on kind with a stand-in runner. It
has not been run against a real Anthropic environment yet.

### Validation change that affects on-demand environments

- An access list together with `--lock-to-account` is rejected, in every mode, on-demand included. The
  rule covers `runner.settings.lockToAccount`, `--lock-to-account` in `runner.extraArgs` and
  `SELF_HOSTED_RUNNER_LOCK_TO_ACCOUNT` in `runner.env`, with the message `authorization cannot be combined
  with --lock-to-account (...)`. A pre-locked runner serves one account, so the list could act on that
  account only. An environment stored with both keeps running and is refused at its next `spec` edit
  (validation ratcheting, Kubernetes 1.30 and later). Remove one of the two before upgrading; see
  [docs/upgrade.md](docs/upgrade.md#notes-for-the-access-lists-on-fleets-and-pools-release).

### Added

- Access lists on fixed fleets and warm pools. `spec.authorization` is no longer limited to on-demand
  environments with `onDemand.orchestrator.minIdle` at 0. On a fixed fleet, and in the standby runner pods
  of a warm pool, an access check runs in the runner pod in place of Claude: it verifies the session's token
  with `claude self-hosted-runner decode-token` and its claims, reads the list from the API server, records
  the pod's account in a lock, and then hands over to Claude (through `runner.wrapperScript` when set) or
  fails the session with the `Access denied: ...` line, which the person's client shows. When an account is
  taken off the list, the operator deletes the fleet pod, or ends the standby runner as `Failed` with reason
  `Unauthorized`, and the next runner refuses the session. A fleet pod is replaced after its runner has
  exited, so it serves one account. Weaker than on-demand mode: a pod has cloned the repository before a
  refusal, Anthropic's retries cannot be cut off, and these pods hold a Kubernetes API token. See
  [docs/authorization.md](docs/authorization.md#the-three-modes).
- New kind `ClaudeRunnerLock` (short name `crlock`, columns Pod, Account, Refused, Age): one per runner pod
  that runs the access check, named after the pod's UID, written by the pod, immutable.
- ValidatingAdmissionPolicy `runner-locks`: a ServiceAccount may create a lock only for the pod its token is
  bound to. Requires Kubernetes 1.30 (ValidatingAdmissionPolicy v1); tested on 1.37 (envtest and kind).
  Follows `admissionPolicy.enabled`.
- For the pods that run the check: init container `install-access-check`, a projected token bound to the
  pod, the ServiceAccount, Role and RoleBinding `<env>-runner` (`get` on the list's ConfigMap by name,
  `create` and `get` on `clauderunnerlocks`), and the NetworkPolicy `<env>-egress-apiserver-check` with
  `runner.networkPolicy.enabled`. The namespace's `default` ServiceAccount is never used for them, so pull
  secrets attached to it no longer apply there.
- `AccessRestricted` reason `AccessCheckPending` while a fixed fleet has pods without the check; `Degraded`
  reason `AccessCheckBypassed` for a `command` lifecycle hook or `SELF_HOSTED_RUNNER_EXEC_PATH` in
  `runner.env`, which the runner ignores once the check is its `--exec-path`; Warning events `Unauthorized`
  and `UnauthorizedAudit` on the ClaudeEnvironment for fleet pods; `claude_operator_runners_total{outcome="unauthorized"}`
  also counts fleet pods deleted for a refusal or a removed account.
- `authorization` cannot be combined with `fixed.persistentWorkspace`.

### Changed

- `ClaudeRunner.spec.standby`, a new optional field, set by the hook for a pre-warm request of a warm pool
  with an access list. The hook lets such a request through without the list check; its pod runs the access
  check.
- A fixed fleet with an access list is not started without the operator's image (`--hook-image`): the
  environment is `Degraded` with `HookImageUnset` and an existing runner Deployment is deleted.
- Dependencies: Ginkgo 2.35.0 and helm-docs 1.15.1; indirect `google.golang.org/genproto` modules refreshed
  and indirect `github.com/go-openapi/swag` modules 0.29.3; the reply-sink build image digest refreshed.

### Fixed

- The init containers that install the operator's binary (`install-hook`, `install-refusal` and the new
  `install-access-check`) could be OOMKilled under their default 32Mi memory limit when the node's disk was
  busy. The kubelet retried the installer of an orchestrator pod and of a fixed fleet pod (restart policy
  Always), while a standby or refusal pod whose installer was killed was lost. The copy is now written in chunks
  and synced to disk; the defaults are unchanged. The defect is present in earlier versions too.

## [0.5.0] - 2026-11-30

### Added

- `spec.authorization.refusal: InSession` makes a refused person's client stop and show the reason. With the
  default, `AtSpawn`, the hook refuses and nothing is created, but Anthropic reports that only in the
  environment's Activity tab and the person's client keeps waiting. With `InSession` the operator answers a
  refused account with a short-lived refusal pod: the environment's runner pod with the operator's binary
  as the checkout hook and the wrapper. The runner picks the session up, the checkout step refuses before
  any clone, and the session fails with `Access denied: ...`. Claude and the environment's wrapper script,
  lifecycle hooks and host config never run in it. Anthropic's automatic retry is refused in the hook, about
  five refusal runners can be unfinished at a time for an environment (a soft bound), and they are outside
  `maxConcurrentRunners`.
  See [docs/authorization.md](docs/authorization.md#what-a-refused-session-looks-like).
- `ClaudeRunner.spec.refused` marks a refusal runner; its pod carries the label
  `claude.cloudeng.ps/refusal=true`.
- The hook's log line carries `spawnReason` and, for a refused creator, `refusal` (`hook` or `session`).
- A runner whose pod failed in an init container says which one and how (`pod failed: init container
  <name> exited with code <n> (<reason>)`) instead of an empty `pod failed:`.

### Changed

- The orchestrator Role also gets `list` on ClaudeRunners with `authorization.refusal: InSession`, to count
  refusal runners.
- Dependencies: the release workflow's `action-gh-release` 3.0.5; indirect `google.golang.org/genproto`
  modules refreshed. `golang.org/x/exp` stays where it is: its newest revision would move
  `golang.org/x/tools` from a tagged release to an untagged commit.

## [0.4.1] - 2026-11-27

### Added

- A ClaudeEnvironment with an access list is `Degraded` with reason `EnvironmentKeyShared` when another
  ClaudeEnvironment in its namespace uses the same environment key Secret without being held to the same
  list. Both serve one Anthropic environment, so a session the list refuses stays queued and the other
  environment's runners can run it. A key copied to another Secret, namespace or cluster is not detected.

### Changed

- Docs state up front that access lists are a feature of on-demand mode, that a protected environment needs
  an environment key of its own, and what `runner.settings.lockToAccount` does on a fixed fleet.

## [0.4.0] - 2026-11-27

### Added

- Access lists for on-demand environments (`spec.authorization`). Anthropic lets every member of an
  organization dispatch to every environment; the operator can now refuse to run sessions for accounts that
  are not listed. `allowedAccountsFrom.configMapKeyRef` names a ConfigMap key with one Anthropic account ID
  (`user_...`) per line. The spawn-runner hook refuses an unlisted creator before anything is created, the
  ClaudeRunner controller checks again before it creates the pod, and a running session is stopped when its
  account is removed from the list or the list is deleted. `mode: Audit` reports without refusing. A missing
  list refuses everyone; a list that cannot be read is retried and never treated as an answer; a line that
  is not an account ID is ignored and reported by line number. Rejected on fixed fleets and together with
  `onDemand.orchestrator.minIdle`. See
  [docs/authorization.md](docs/authorization.md).
- ClaudeEnvironment condition `AccessRestricted`, degradation reasons `AccessListMissing` and
  `AccessListInvalid`, ClaudeRunner reason `Unauthorized`, events `Unauthorized` and `UnauthorizedAudit`,
  and outcome `unauthorized` on `claude_operator_runners_total`.
- `kubectl get crun -o wide` shows the account ID and the reason.

### Changed

- The hook's log line carries `accountID` and, with an access list, `authorization`; a refusal has outcome
  `denied`.
- The orchestrator Role gains `get` on the access-list ConfigMap, by name, when `spec.authorization` is set.
- Dependencies: `k8s.io/*` 0.37.3 and controller-runtime 0.25.3; workflow actions setup-go 7.1.0,
  sbom-action 0.24.4 and cosign-installer 4.1.4; the reply-sink test image digests refreshed.
- Indirect Go modules raised to their latest releases, among them `golang.org/x/*` (net 0.63.0),
  grpc 1.85.0, the OpenTelemetry contrib and proto modules, Prometheus common and procfs, and the go-openapi
  modules. The modules Kubernetes develops together with `k8s.io/*` (`k8s.io/kube-openapi`,
  `sigs.k8s.io/json`, the konnectivity client and cel-go) stay at the versions Kubernetes 0.37.3 uses: the
  newest kube-openapi does not build against it.

## [0.3.1] - 2026-11-14

### Fixed

- A ClaudeRunner created moments after its ClaudeEnvironment is no longer failed with `EnvironmentMissing`
  when the manager's cache has not seen the environment yet: the controller confirms with the API server
  before it fails the runner.

### Changed

- Release and CI workflow actions: cosign-installer 4.1.3, action-gh-release 3.0.4, setup-helm 5.1.0 and
  docker/login-action 4.8.0; the reply-sink test image digests refreshed to the current `golang:1.27` and
  distroless `static:nonroot`.

## [0.3.0] - 2026-11-05

### Security

- Indirect `golang.org/x/net` pinned to 0.62.0 for GO-2026-6860 and GO-2026-6866 (imported, not called);
  `govulncheck -test ./...` reports no vulnerabilities.

### Changed

- Dependencies: `k8s.io/utils` 2026-10-23 and Ginkgo 2.34.0; the reply-sink build image digest refreshed
  to the current `golang:1.27`.
- Chart: with `rbac.namespaced=true`, an empty `watchNamespaces` now makes the manager watch the release
  namespace instead of asking for every namespace, which a Role cannot grant. When `watchNamespaces` lists
  other namespaces, the chart installs a copy of the manager Role and a RoleBinding in each of them, so
  ClaudeEnvironments there need no hand-made RBAC. The namespaces must exist.
- On-demand ClaudeRunners and their pods are named `<prefix>-<orderID>`, with the ClaudeEnvironment name
  as the prefix unless the new `onDemand.runnerNamePrefix` (up to 26 characters) is set, so the runner's
  hostname and default client label say which environment it serves. The prefix is cut to keep the name
  within 63 characters. The work-order Secret stays `<orderID>-work-order`; the orchestrator admission
  policy now checks that reference against `spec.orderID` instead of the object name. See the upgrade notes
  for the redelivery edge during the upgrade.

## [0.2.0] - 2026-10-19

### Added

- The orchestrator Deployment declares its rollout: `maxSurge: 1`, `maxUnavailable: 0` and
  `minReadySeconds: 5`, so an operator upgrade (which rolls the orchestrator through its hook image) or a
  Secret rotation retires an old replica only after its replacement has passed the connected probe.
- A PodDisruptionBudget `<env>-orchestrator` with `minAvailable: 1` whenever `orchestrator.replicas` is 2 or
  more; removed when the count drops to 1. The manager role gains `policy/poddisruptionbudgets`.
- The manager releases its leader-election lease on shutdown (`LeaderElectionReleaseOnCancel`), so the
  replacement pod takes over at once instead of waiting out the lease.
- The upgrade e2e keeps an on-demand runner pod running across the upgrade and asserts it is the same pod
  afterwards, and that the orchestrator rollout completes with no surplus replicas.

### Changed

- The manager Deployment no longer sets a CPU limit by default (the 10m request and the 512Mi memory
  limit stay). CPU is compressible and a CFS quota only throttles the manager's bursts. Set
  `manager.resources.limits.cpu` in the chart, or patch the Deployment, where a namespace quota
  requires one. The CRDs and the pods the operator builds never defaulted CPU limits; only the
  install-hook init container keeps its small fixed resources, overridable via
  `spec.onDemand.orchestrator.hookInstaller.resources`.
- Toolchain: Go 1.27 (`go.mod`, the manager image and the test images build on `golang:1.27`);
  controller-tools 0.23.0, kustomize 5.8.3, golangci-lint 2.15.0 with logtools 0.11.0;
  `k8s.io/utils` refreshed. Go modules and GitHub Actions were already at their latest releases.

### Security

- `golang.org/x/net` pinned to 0.61.0: 0.59.0, pulled in indirectly, carried five HTTP/2 advisories
  (GO-2026-6603, 6610, 6611, 6612, 6617) reachable from the hook's HTTP client. `github.com/google/cel-go`
  pinned to 0.30.0 for GO-2026-6094 (imported through the Kubernetes API types, not called).
  `govulncheck -test ./...` reports no vulnerabilities.

## [0.1.2] - 2026-10-18

### Changed

- Dependencies: github.com/prometheus/client_golang 1.24.1 to 1.25.0 (with client_model, common
  and procfs) and github.com/onsi/ginkgo/v2 2.33.0 to 2.33.1. No behaviour change.

## [0.1.1] - 2026-10-15

### Added

- `spec.onDemand.orchestrator.hookInstaller.resources` replaces the install-hook init container's default
  resources (requests 10m CPU and 16Mi memory, limits 50m and 32Mi), for namespaces whose `LimitRange`
  minimums are above them. The defaults are now documented in docs/on-demand.md.
- README: an uninstall procedure, including how to free a namespace left `Terminating` on runner
  finalizers, and the environment key's 365-day expiry and rotation steps in the quickstart.

## [0.1.0] - 2026-10-13

First release. The API is `claude.cloudeng.ps/v1alpha1`; see the README's API stability
section for what that promises.

### API

- `ClaudeEnvironment` (`claude.cloudeng.ps/v1alpha1`, short name `cenv`) with two modes:
  `spec.fixed` (a Deployment, or a StatefulSet with `persistentWorkspace`) and `spec.onDemand` (an
  orchestrator that spawns one runner pod per session). Runner settings map onto the
  `claude self-hosted-runner` flags.
- `podTemplate.initContainers` on `spec.runner` and `spec.onDemand.orchestrator`: a curated init
  container (name, image, command, args, env, envFrom, volumeMounts, resources, `restartPolicy: Always`
  for sidecars) that the operator hardens like its own containers.
- `ClaudeRunner` (short name `crun`), created by the spawn hook for each on-demand session; phases
  `Pending`, `Running`, `Succeeded`, `Failed`.
- `podTemplate` exposes only fields that keep pods within the Restricted Pod Security Standard.
- CEL validation: image must carry a tag or digest and not be `:latest`; `baseDir` and `volumeMounts` may
  not target `/etc/claude`, `/home/runner` or `/tmp`; `runner.env` and `onDemand.orchestrator.env` may not set operator-owned variables;
  operator-owned `extraArgs` flags rejected; `env` and `volumeMounts` capped at 64 entries;
  `hookTimeoutSeconds` at least 15 and `hookTimeoutSeconds + 5` below `expectedSpawnSeconds`;
  `spec.runner.networkPolicy` with IPv4 `egressCIDRs`.

### Controllers

- Status conditions `Ready`, `SecretFound`, `FleetAvailable`, `Progressing`, `Degraded`,
  `SecretOnRunners`; the `Degraded` message lists every active reason as `<Reason>: <message>`, and each
  Warning is emitted once per transition. Normal `Created` events for new workload objects.
- Failed-start detection (`RunnerFailedStart`) with a redacted, truncated last fatal line.
- Drain budget computed from the runner settings and applied as `terminationGracePeriodSeconds`.
- On-demand: orchestrator Deployment with an exec readiness probe on `"connected": true`, per-environment
  ServiceAccount and least-privilege Role, `SpawnTimeout`, `PodLost`, `WorkOrderMissing`,
  `EnvironmentMismatch` (owner name and UID) handling, TTL after finish, and a sweep that deletes orphaned
  work-order Secrets (`OrphanedWorkOrderDeleted`).
- Event reason `PodFailed` replaces `RunnerFailed` for failed runner pods.
- Optional per-environment egress NetworkPolicies `<env>-egress` and `<env>-egress-apiserver`.
- Label-filtered caches for Pods, ServiceAccounts, Roles, RoleBindings and NetworkPolicies;
  `--watch-namespaces` limits every cache.
- Injectable clocks; the suites run under `-race`.
- Metrics: `claude_operator_environment_ready`, `claude_operator_drain_budget_seconds`,
  `claude_operator_fixed_fleet_replicas`, `claude_operator_environment_runners`,
  `claude_operator_runner_spawn_duration_seconds` (from the pod's start time),
  `claude_operator_runners_total`. Optional OTLP tracing.

### Hook

- `spawn-runner` hook in the operator image: idempotent on redelivery, soft `maxConcurrentRunners` cap,
  Secret then ClaudeRunner with ownership hand-off, deletion of the Secret on a non-retryable failure,
  exit codes 0, 1, 2, one redacted JSON log line per run.
- Deadline derived from `hookTimeoutSeconds` (`CLAUDE_OPERATOR_HOOK_TIMEOUT_SECONDS`, minus 10 s, floor 5 s).
- Label values hashed for IDs longer than 63 characters; a bare `eyJ` JWT segment is redacted.

### Security

- Every operator-created pod is Restricted-compliant; runner pods mount no ServiceAccount token by default.
- ValidatingAdmissionPolicies `orchestrator-secrets` and `orchestrator-runners` (Kubernetes 1.30+) confine
  each orchestrator identity to its own environment's work orders.
- `SECURITY.md` with private vulnerability reporting.

### Chart

- Helm chart `claude-selfhosted-operator` generated from the kustomize installer, with
  `admissionPolicy.enabled`, `watchNamespaces`, `tracing.endpoint`, `tracing.sampleRatio`, a ServiceMonitor
  and a runner PodMonitor behind `prometheus.enabled`; the hook image follows `manager.image`.

### Testing

- envtest suites for both controllers and the CEL rules; kind e2e with a stub runner (fixed fleet,
  on-demand, admission denials, NetworkPolicy shape); chart contract test; upgrade e2e from the previous
  revision; manual real-environment test (`real-e2e`) with a registration level and a session level.

### CI and release

- Workflows `lint.yml`, `test.yml` (unit, race, chart lint and contract), `test-e2e.yml` (kind e2e and upgrade) and the manual `real-e2e.yml`; Dependabot for Go modules, Actions and Docker.
- `release.yml`: multi-arch image tagged `vX.Y.Z` and `vX.Y` (no `latest`), keyless cosign signature, SPDX
  SBOM attestation, OCI chart, GitHub Release with `install.yaml`; `dry_run` by default. The runner image is
  never published.

### Docs

- README quickstart, on-demand guide, hardening (Anthropic's checklist mapped to the operator), upgrade,
  metrics and alert rules, troubleshooting, testing, release checklist, contributing guide.

### Removed

- The manager's `--zap-*` flags; use `--log-level` and `--log-format`.

[Unreleased]: https://github.com/AhmadMasry/claude-self-hosted-environment-operator/compare/v0.7.2...HEAD
[0.7.2]: https://github.com/AhmadMasry/claude-self-hosted-environment-operator/compare/v0.7.1...v0.7.2
[0.7.1]: https://github.com/AhmadMasry/claude-self-hosted-environment-operator/compare/v0.7.0...v0.7.1
[0.7.0]: https://github.com/AhmadMasry/claude-self-hosted-environment-operator/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/AhmadMasry/claude-self-hosted-environment-operator/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/AhmadMasry/claude-self-hosted-environment-operator/compare/v0.4.1...v0.5.0
[0.4.1]: https://github.com/AhmadMasry/claude-self-hosted-environment-operator/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/AhmadMasry/claude-self-hosted-environment-operator/compare/v0.3.1...v0.4.0
[0.3.1]: https://github.com/AhmadMasry/claude-self-hosted-environment-operator/compare/v0.3.0...v0.3.1
[0.3.0]: https://github.com/AhmadMasry/claude-self-hosted-environment-operator/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/AhmadMasry/claude-self-hosted-environment-operator/compare/v0.1.2...v0.2.0
[0.1.2]: https://github.com/AhmadMasry/claude-self-hosted-environment-operator/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/AhmadMasry/claude-self-hosted-environment-operator/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/AhmadMasry/claude-self-hosted-environment-operator/releases/tag/v0.1.0
