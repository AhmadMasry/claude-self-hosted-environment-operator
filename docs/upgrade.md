# Upgrading

## Supported path

Upgrade one release at a time, from N-1 to N. CI runs the upgrade e2e (`make test-e2e-upgrade`, job
"Upgrade from the previous revision" in `test-e2e.yml`) on every push and pull request: it builds the
previous revision (the merge-base with `master`, or `HEAD~1` on `master`) in a temporary worktree,
installs its installer with `kubectl apply --server-side`, creates a fixed-fleet environment, applies the
candidate's manifests over it, and asserts that:

- the manager rolls to the new image;
- the CRDs carry the candidate's CEL rules;
- the existing runner Deployment converges and the environment stays `Ready`;
- no `FailedCreate` events appear;
- a spec the new rules reject, which the previous revision accepted, is now rejected.

The e2e covers the kustomize installer path. The Helm chart is generated from the same manifests and its
CRDs, RBAC and Restricted settings are checked against them by the chart contract test (`make test-chart`),
but `helm upgrade` itself is not exercised in CI.

## Installer users

Apply the new release's installer over the old one:

    kubectl apply --server-side -f https://github.com/AhmadMasry/claude-self-hosted-environment-operator/releases/download/vX.Y.Z/install.yaml

The installer lists the CRDs before the manager Deployment, so the new schema is in place before the new
manager starts. `--server-side` avoids the client-side annotation size limit on the CRDs. If a field
manager conflict is reported for a field you changed by hand, decide whether to keep your change and
rerun with `--force-conflicts` only if the installer's value should win.

## Helm users

    helm upgrade claude-selfhosted-operator oci://ghcr.io/ahmadmasry/charts/claude-selfhosted-operator \
      --namespace claude-selfhosted-operator-system --version X.Y.Z --reset-then-reuse-values

`--reset-then-reuse-values` (Helm 3.14 or later) starts from the new chart's defaults and then applies the
values you set on the previous release, so values added in the new chart get their defaults; `--reuse-values`
reuses the previous release's full merged values and leaves new values unset.

Helm does not upgrade CRDs placed in a chart's `crds/` directory. This chart renders its CRDs from
`templates/crd/` instead (behind `crd.enabled`, default `true`), so `helm upgrade` updates them. They carry
`helm.sh/resource-policy: keep` while `crd.keep` is `true` (the default), so `helm uninstall` leaves the CRDs
and your ClaudeEnvironments in place.

In the release after 0.6.0 the ClaudeRunnerLock CRD gains a field, `spec.runnerStartTicks`, with which the
access check tells one runner in a pod from the next. Until the CRDs are updated the API server drops that
field from the locks the pods write, and the check falls back to comparing times, as in 0.6.0. The operator
of this release, unlike 0.6.0, counts a runner restarted within the second its lock was written as gone, so
such a runner gets its session started and then its pod replaced (see [authorization](authorization.md)).

Check `dist/chart/values.yaml` of the new version for new values before reusing old ones. The values the
operator adds to the plugin's defaults are `admissionPolicy.enabled`, `watchNamespaces`,
`tracing.endpoint` and `tracing.sampleRatio`; the hook image (`--hook-image`) always follows
`manager.image.repository` and `manager.image.tag`.

## When the CRD schema gets stricter

A release can add validation, as the hardening release did (image tag or digest, reserved mount paths and
env names, `hookTimeoutSeconds` at least 15, IPv4 `egressCIDRs`). Kubernetes does not re-validate stored
objects when a CRD changes: existing ClaudeEnvironments stay in place, keep reconciling and stay `Ready`.
The new rules apply when an object is created or updated. With CRD validation ratcheting (on by default
since Kubernetes 1.30) an update that leaves an offending field unchanged is still accepted; an update that
touches it must satisfy the new rule. On Kubernetes 1.30 to 1.32 the API server does not ratchet CEL rules
(all of the above but `hookTimeoutSeconds`) on status updates: it refuses the operator's status updates of
such an object, so its status and conditions stop updating until the field is fixed. Fix such objects at
your next edit; `kubectl apply --dry-run=server` shows the CEL message without changing anything.

**A missing `spec`.** The release after 0.6.0 makes `spec` required on a ClaudeEnvironment. Ratcheting does
not cover a missing required field: an environment stored without `spec` keeps getting the operator's status
updates and can be deleted, but any edit that does not add `spec`, such as a label or an annotation, is
refused with `spec: Required value`. Such an environment never worked (the operator reported a missing
Secret); delete it, or give it a complete `spec`.

**ConfigMap references.** The release after 0.6.0 refuses a
`spec.authorization.allowedAccountsFrom.configMapKeyRef` or `spec.runner.wrapperScript` whose `name` cannot
be a ConfigMap's name (lower-case letters, digits, `-` and `.`, each part between dots starting and ending
with a letter or digit, at most 253 characters) or whose `key` cannot be a key in a ConfigMap (letters,
digits, `-`, `_` and `.`, at most 253 characters, not `.` and not starting with `..`). Such an environment
never worked: with the access list it showed `AccessListMissing`, with the wrapper script its runner pods
could not start. On Kubernetes 1.30 to 1.32 the API server applies the character rules, not the length
limit, to status updates too: from the moment the CRD is upgraded the operator's status updates of an
environment whose reference breaks them are refused. The operator keeps applying the
environment's objects, but its status and conditions stop updating, and with them the events the operator
sends when a status changes; events it sends directly still appear, and the manager logs the rule's message
on every retry. Edits that leave the reference unchanged are still accepted. From Kubernetes 1.33 the status
keeps updating, and only an edit that changes the reference to another value the rule refuses is refused.
The remedy is to correct the reference: that edit is accepted on every version, and from then on the status
updates again. List the affected environments before upgrading:

    kubectl get claudeenvironments -A -o json | jq -r '
        def name_ok: length <= 253
          and test("^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$");
        def key_ok: length <= 253 and test("^[-._a-zA-Z0-9]+$") and . != "." and (startswith("..") | not);
        .items[] | select(any(.spec.authorization.allowedAccountsFrom.configMapKeyRef,
              .spec.runner.wrapperScript | select(. != null);
            (.name | name_ok | not) or (.key | key_ok | not)))
        | "\(.metadata.namespace)/\(.metadata.name)"'

**The exception: the name rules of the release after 0.6.0.** That release limits an environment's name to
63 characters, and with `spec.fixed.persistentWorkspace` to 45 characters without a dot. These rules look
at the whole object, so ratcheting never applies to them: from the moment the CRD is upgraded, every write to
an environment with such a name is refused, the operator's own status updates included. The operator keeps
applying the environment's objects, but its status and conditions stop updating, and with them the events the
operator sends when a status changes; events it sends directly, such as a failed apply, still appear. The
manager logs the rule's message on every retry, and no edit is accepted. An environment named over 63
characters could not create its objects. One with a persistent workspace and a name of 46 to 54 characters
could create its pods only while its StatefulSet's revision hash happened to be short, which gets rarer with
every extra character; with 55 characters or more it never could, whatever the hash, because the pods' label
`<name>-runner-<hash>` would be longer than 63 characters. One with a persistent workspace and a dot in its
name never had its StatefulSet: Kubernetes refuses a dot in a StatefulSet's name, and the operator reported
`WorkloadApplyFailed`. The only remedy is to delete it and create it again under a shorter name, or one
without a dot; deleting it is still accepted. With a persistent workspace the volume claims are named after
the old name (`workspace-<name>-runner-<n>`): the StatefulSet leaves them in place, and their data does not
follow to the new environment's claims by itself. List the affected environments before upgrading:

    kubectl get claudeenvironments -A -o json | jq -r '.items[] | select((.metadata.name | length) > 63 or
        (.spec.fixed.persistentWorkspace != null
          and ((.metadata.name | length) > 45 or (.metadata.name | contains(".")))))
        | "\(.metadata.namespace)/\(.metadata.name)"'

The operator re-renders its workloads after an upgrade. A change in the rendered pod template (new flags,
labels or defaults) rolls the runner Deployment or StatefulSet and the orchestrator Deployment once, under
the same drain budget as any other rollout. The orchestrator always rolls, because its hook image is the
operator image; the rollout surges one pod and retires an old one only after the new one is connected (see
[orchestrator rollouts](on-demand.md#orchestrator-rollouts)). On-demand runner pods are untouched: they
belong to their ClaudeRunner, not to the orchestrator, and sessions in progress keep running. The manager
releases its leader lease on shutdown, so the new manager pod takes over without waiting out the lease;
ClaudeRunners created during the handover get their pods as soon as it is in.

A fixed fleet with an access list rolls whenever an upgrade changes the operator image, because the
`install-access-check` init container of its pods runs that image. From the release after 0.6.0 that roll
also gives its runner container a readiness probe that starts one second after the runner and runs every two
seconds; a fleet without an access list keeps its probe and does not roll for it.

### Notes for the hardening release

- The manager no longer accepts the `--zap-*` flags. Logging is set with `--log-format` (`json` or `text`)
  and `--log-level` (`debug`, `info` or `error`). Remove any `--zap-*` entry from custom manager args
  before upgrading, or the manager exits with "flag provided but not defined".
- The admission policies need Kubernetes 1.30 or later. On older clusters upgrade with
  `admissionPolicy.enabled=false`, or remove `../admission` from the kustomization.
- The orchestrator gets `CLAUDE_OPERATOR_HOOK_TIMEOUT_SECONDS`; an orchestrator still running an older
  pod template without it uses a 60-second timeout, so its hook deadline is 50 seconds until it rolls.

### Notes for the runner-name release

- On-demand ClaudeRunners and their pods are named `<prefix>-<orderID>` (the environment name unless
  `onDemand.runnerNamePrefix` is set) instead of the bare order ID. Runners in flight keep their names.
  A work order first delivered before the upgrade and redelivered after it is not recognised under the old
  name, so a second runner starts and fails on the already-used token while the first one continues.
  Upgrade while no order is in flight if that matters, and update anything that matched pod names on the
  order ID alone.

### Notes for the access-lists-on-fleets-and-pools release

- **A new CRD**, `clauderunnerlocks.claude.cloudeng.ps`, and changed `claudeenvironments` and `clauderunners`
  CRDs. The installer and the chart carry all three; with a custom deployment, apply the CRDs from
  `config/crd` before the new manager starts. A third admission policy, `runner-locks`, ships next to the two
  orchestrator policies and follows `admissionPolicy.enabled` (see
  [hardening](hardening.md#admission-policy)).
- **Before upgrading, remove `lockToAccount` or the access list from any environment that sets both.** An
  access list together with `--lock-to-account` is now rejected in every mode, on-demand included: a
  pre-locked runner serves one account, so the list could act on that account only. The rule covers
  `runner.settings.lockToAccount`, `--lock-to-account` in `runner.extraArgs` and
  `SELF_HOSTED_RUNNER_LOCK_TO_ACCOUNT` in `runner.env`. Kubernetes does not re-validate a stored object, so
  such an environment keeps running. From Kubernetes 1.30, validation ratcheting lets the API server accept
  an update that leaves the `spec` unchanged; on 1.30 to 1.32 it still refuses the operator's status updates,
  so the environment's status and conditions stop updating. The object is refused at its next `spec` edit
  with
  `authorization cannot be combined with --lock-to-account (...)`. On older clusters every update to it can
  be refused. Find them with:

      kubectl get cenv -A -o json | jq -r '.items[] | select(.spec.authorization and
        ((.spec.runner.settings.lockToAccount // "") != "" or
         any(.spec.runner.extraArgs[]?; startswith("--lock-to-account")) or
         any(.spec.runner.env[]?; .name == "SELF_HOSTED_RUNNER_LOCK_TO_ACCOUNT")))
        | "\(.metadata.namespace)/\(.metadata.name)"'

- An existing fixed fleet or warm pool has no access list, because validation rejected that combination
  until this release. Setting `authorization` on one is the opt-in; it rolls a fixed fleet onto pods that
  run the [access check](authorization.md#fixed-fleets-and-warm-pools-the-access-check).

## Rollback

- Installer: apply the previous release's `install.yaml` with `kubectl apply --server-side`. The CRDs
  return to the old schema.
- Helm: `helm rollback claude-selfhosted-operator <revision> -n claude-selfhosted-operator-system`.

Status fields the older version does not know are pruned the next time it writes an object's status;
spec fields that only the newer schema knows are pruned on the next write of the object, so remove them
from your manifests first. The older manager re-renders the workloads, which rolls the pods once.
