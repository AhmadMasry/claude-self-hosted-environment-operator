# Hardening

This page maps Anthropic's production hardening checklist to what the operator does and what is left to
you, then covers the operator's own security controls: Pod Security, the admission policies, the egress
NetworkPolicy, Secret hygiene, RBAC and cache scope, and the image supply chain.

Sources: [Deploy self-hosted environments to production, "Harden your deployment"](https://code.claude.com/docs/en/self-hosted-environments-deploy#harden-your-deployment),
[Network requirements](https://code.claude.com/docs/en/self-hosted-environments-deploy#network-requirements)
and the [reference](https://code.claude.com/docs/en/self-hosted-environments-reference).

## Anthropic's checklist, item by item

| Checklist item | What the operator does | What you do |
| :- | :- | :- |
| **Ephemeral, per-session containers** (`--capacity 1`, default `--drain-grace-sec 0`, no filesystem reuse) | On-demand mode (`spec.onDemand`) creates one pod per session with `restartPolicy: Never` and deletes it after `runnerTTLSecondsAfterFinished`; CEL requires `runner.capacity == 1` in on-demand mode ("onDemand requires runner.capacity == 1"). `settings.drainGraceSeconds` defaults to `0`. In fixed mode the pods are a Deployment with `restartPolicy: Always`: a runner that exits is restarted in the same pod, so its `emptyDir` workspace survives the restart. `fixed.persistentWorkspace` reuses a PVC on purpose and CEL requires `settings.lockToAccount` with it ("fixed.persistentWorkspace requires runner.settings.lockToAccount"), so a workspace never crosses owners. On a fixed fleet with an [access list](authorization.md), the operator also replaces a pod once its runner has exited after a session, so each pod serves one account: the kubelet restarts the runner in the same pod, and the operator deletes the pod once the restarted runner is ready (these pods probe the runner's readiness one second after it starts and every two seconds after that), so that the runner acts on the stop signal, or at once when the kubelet holds the runner back instead of restarting it. A session that restarted runner takes is handed back when the pod is deleted; if the access check has already started for it, the check holds it until then. Claude is not started for it in that pod, except in the rare cases listed under the two rules of the [access check](authorization.md#fixed-fleets-and-warm-pools-the-access-check); another runner starts it with no failure shown. | Prefer on-demand mode. In fixed mode keep `capacity: 1` and `drainGraceSeconds: 0` if you need one session per container. |
| **No broad credentials in the image** | Runner pods do not mount a ServiceAccount token unless you set `podTemplate.automountServiceAccountToken: true`. The exception is the pods that run the [access check](authorization.md#fixed-fleets-and-warm-pools-the-access-check) (a fixed fleet or the standby runners of a warm pool, with an access list): they get a projected token bound to the pod, valid for 600 seconds, that can read the list's ConfigMap, read a lock by name and create locks (with the [`runner-locks` policy](#admission-policy), only the pod's own). With the operator's `<env>-runner` ServiceAccount that is all it can do; a ServiceAccount named in `podTemplate.serviceAccountName` keeps its other bindings, so give it no other Kubernetes rights. Per-session credentials go through `runner.wrapperScript` (rendered as `--exec-path`) and the `checkout` hook in `runner.lifecycleHooks` (rendered as `--hooks-dir`), or `settings.useAnthropicGitProxy`. | Build the runner image without long-lived keys or tokens. |
| **Keep the environment secret off session-running hosts** | In on-demand mode the environment Secret is mounted only on the orchestrator pod; each runner pod gets its single-use work-order JWT. The `SecretOnRunners` condition reports `False/OnDemandSecretOnOrchestrator` in on-demand mode and `True/FixedModeSecretOnPods` in fixed mode, so the posture is visible on every environment. | Prefer on-demand mode. On a fixed fleet, treat the key as readable by every session and rotate it after any suspected compromise. |
| **Default-deny network egress** | `spec.runner.networkPolicy.enabled: true` adds a default-deny egress NetworkPolicy for every pod of the environment (see [NetworkPolicy](#networkpolicy)). Off by default. | Enable it, list `egressCIDRs`, and run a CNI that enforces NetworkPolicy. Hostname allowlists need a DNS-aware policy from your CNI or an egress proxy. |
| **Least-privilege host IAM** | The runner pod's identity is `podTemplate.serviceAccountName` (default: the namespace's `default` ServiceAccount, token not mounted). Pods that run the access check use `<env>-runner`, which the operator creates, unless the template names a ServiceAccount other than `default`. The orchestrator's ServiceAccount `<env>-orchestrator` holds only the namespaced Role described in [RBAC scope](#rbac-scope-and-caches). Node IAM is outside the operator. | Give the node identity only what the kubelet needs. Use IRSA or Workload Identity through `podTemplate.serviceAccountName` when sessions need cloud access. |
| **Block the cloud metadata endpoint from sessions** | When `networkPolicy.enabled` is true, `169.254.169.254` is denied unless it falls inside an `egressCIDRs` entry, and then the operator adds `except: [169.254.169.254/32]` to that entry. | Also block it at the node: IMDSv2 with a hop limit of one, or GKE Workload Identity with metadata concealment. Whether a NetworkPolicy stops link-local traffic depends on the CNI. |
| **Init containers under the same profile** | `podTemplate.initContainers` takes a curated container (no `securityContext`, no `ports`, no `privileged`); the operator sets no privilege escalation, all capabilities dropped and a read-only root filesystem on each, and the pod's `runAsNonRoot` and seccomp profile apply. See [customization](customization.md). | Hand results over through the `workspace`, `home` and `tmp` volumes. |
| **Per-runner filesystem isolation** (hooks dir, wrapper and `~/.claude/` read-only to the session) | Each runner pod has its own `emptyDir` workspace. The environment secret, `lifecycleHooks` (`/etc/claude/hooks`), `wrapperScript` and `hostConfig` (`/etc/claude/host-config`) are mounted read-only, and the root filesystem is read-only. `hostConfig` keys are mounted one by one with `subPath`, as plain files: a ConfigMap directory mount exposes symlinks, and the runner's host-config snapshot captured nothing from such a mount, so nothing reached the sessions. CEL rejects `baseDir` and user `volumeMounts` on `/etc/claude`, `/home/runner` or `/tmp` ("volumeMounts must not target /etc/claude, /home/runner or /tmp", "baseDir must not be /etc/claude, /home/runner or /tmp"). | Ship host config through `runner.hostConfig`, not through a writable volume. |
| **Dispatch has no per-environment access control** | Anthropic lets every member dispatch to every environment, and the operator cannot change who may dispatch. It can decide what the cluster runs: `spec.authorization` names a ConfigMap of allowed account IDs, in every mode. It governs only the runners that environment starts: no other runner may share its environment key. The operator degrades the environment with `EnvironmentKeyShared` when another ClaudeEnvironment in the namespace uses the same Secret. On an on-demand environment a session from any other account gets no pod. On a fixed fleet or a warm pool the access check in the runner pod refuses it before Claude starts, after the pod has cloned the session's repository, and Anthropic's retries cannot be cut off. In every mode a running session is stopped when its account is removed (see [access lists](authorization.md#the-three-modes)). `settings.lockToAccount` renders `--lock-to-account` and pre-locks runners to one account; it cannot be combined with an access list. | Run environments that reach data not all members may read with `spec.authorization`, each in its own namespace, preferably in on-demand mode. On a protected fixed fleet, rotate the environment key after removing someone, and keep the [`runner-locks` policy](#admission-policy) on. Without an access list, put on a runner only data that every member may read. See [Personal data](#personal-data) for `lockToAccount`. |
| **Enforce the repo-settings guard** (`--confine-repo-settings`) | `settings.confineRepoSettings` renders `--confine-repo-settings`; allowed values `warn` (default, as in the product), `enforce`, `off`. | Set `confineRepoSettings: enforce` in production. |

The product also notes that your organization's IP allowlist does not cover runner traffic; the operator
does not change that.

## Threat model in brief

- **The orchestrator identity.** In on-demand mode the orchestrator pod holds the environment key and a
  ServiceAccount token that can create Secrets and ClaudeRunners in its namespace. It runs no user code.
  If it were compromised it could mint work orders and mount Secrets into runner pods; the admission
  policy below confines what it can write.
- **Runner pods.** They run model-directed code for anyone who can dispatch to the environment, or, with
  `spec.authorization`, for the accounts on the environment's [access list](authorization.md). With
  `authorization.refusal: InSession`, an account that is not on the list gets a refusal pod, which runs
  Anthropic's runner and the operator's own binary and no session code. They get
  no ServiceAccount token by default, cannot escalate privileges, and in on-demand mode hold only a
  single-use work order.
- **Runner pods that hold an API token.** The pods of a fixed fleet with an access list, and the standby
  pods of a warm pool with one, run the access check and hold a token bound to the pod, with a route to the
  API server. Session code can read that token. It can `get` the one ConfigMap of the access list (account
  IDs, never emails) and `create` and `get` ClaudeRunnerLocks; with the [`runner-locks`
  policy](#admission-policy) it can create only its own pod's lock, which the check has already written.
  With the operator's `<env>-runner` ServiceAccount it cannot change or delete a lock, list locks or pods,
  or touch Secrets. A ServiceAccount named in `podTemplate.serviceAccountName` brings every right bound to
  it into the pod, because the check mounts its token whatever `automountServiceAccountToken` says: give
  such a ServiceAccount no other Kubernetes rights. A fixed fleet also keeps the
  environment key in every pod: a session that copied it keeps a working key after its account is taken off
  the list, so rotate the key then (see [access lists](authorization.md#removing-access)).
- **The operator.** The manager holds cluster-wide read on Secrets and ConfigMaps (unless scoped with
  `--watch-namespaces`) and write on the objects it creates. It never logs, emits or exports a Secret value,
  an email, or a JWT; Warning messages built from pod termination messages are redacted.

## Pod Security

Every pod the operator creates meets the Restricted Pod Security Standard: `runAsNonRoot`, the
`RuntimeDefault` seccomp profile, `allowPrivilegeEscalation: false`, all capabilities dropped and a
read-only root filesystem. The `podTemplate` API leaves out the fields that could break the standard
(`hostNetwork`, `hostPID`, `privileged` and others are unknown fields), and volumes are limited to the
sources the standard allows. Enforce it on the namespace:

    kubectl label namespace <ns> pod-security.kubernetes.io/enforce=restricted

The same label belongs on the operator's namespace (`claude-selfhosted-operator-system`).

## Admission policy

Two ValidatingAdmissionPolicy objects, `orchestrator-secrets` and `orchestrator-runners` (installed with the
`claude-selfhosted-operator-` prefix), confine each orchestrator identity. Source:
[`config/admission/orchestrator-policy.yaml`](../config/admission/orchestrator-policy.yaml).

They match a request only when both hold:

- the user is `system:serviceaccount:<namespace>:<env>-orchestrator`, and
- the authorizer allows that user to `get` `claudeenvironments/<env>` in that namespace. The operator's
  orchestrator Role grants exactly that, so a third-party ServiceAccount whose name merely ends in
  `-orchestrator` is not affected.

For a matched identity:

- **Secrets** (CREATE, UPDATE, DELETE; a patch arrives as UPDATE): the name must end in `-work-order`, and the
  label `claude.cloudeng.ps/environment` must equal `<env>` on the new object (CREATE, UPDATE) and
  on the old object (UPDATE, DELETE), and the new object's `type` must be `Opaque` (CREATE, UPDATE; an
  omitted type is defaulted to `Opaque` before admission). An orchestrator can therefore touch only its own
  environment's work orders, even in a shared namespace, and cannot mint a
  `kubernetes.io/service-account-token` Secret under a work-order name. Denial message: "an orchestrator ServiceAccount may only manage its own
  environment's Secrets named \*-work-order".
- **ClaudeRunners** (CREATE): the controller owner reference must be the ClaudeEnvironment `<env>` with
  apiVersion `claude.cloudeng.ps/v1alpha1`, `spec.environmentRef.name` must be `<env>`, and
  `spec.workOrderSecretRef.name` must be `metadata.name + '-work-order'`. Denial message: "an orchestrator
  may only create ClaudeRunners owned by its own ClaudeEnvironment that reference their own work order".

A third policy, `runner-locks`, confines the runner pods that run the
[access check](authorization.md#fixed-fleets-and-warm-pools-the-access-check). Source:
[`config/admission/runner-locks-policy.yaml`](../config/admission/runner-locks-policy.yaml). It matches the
creation of a ClaudeRunnerLock by any ServiceAccount and allows it only when all of these hold:

- the token is bound to a pod (the request carries `authentication.kubernetes.io/pod-uid` and `pod-name` in
  the user's extra fields), and the ServiceAccount is in the lock's namespace;
- `metadata.name` is that pod's UID;
- `spec.podName` is that pod's name;
- the only owner reference is that pod;
- the lock carries no finalizers.

A pod can therefore create one object, its own lock, and a token that is not bound to a pod can create none.
Denial message: "a runner pod may only create its own lock: named after the pod's UID, with spec.podName the
pod's name, the pod as the only owner and no finalizers".

The policies require Kubernetes 1.30 (ValidatingAdmissionPolicy v1, `admissionregistration.k8s.io/v1`);
they are tested on 1.37 (envtest and kind). The `runner-locks` policy and the installation of the CRDs
were also run once against the API servers of Kubernetes 1.30 to 1.36 (envtest, at release 0.6.0); that
run is not part of CI. On an older cluster:

- Helm: `--set admissionPolicy.enabled=false`.
- kustomize: remove `- ../admission` from `config/default/kustomization.yaml`.

Without the policy, give each on-demand environment its own namespace: the orchestrator's Role can
create, patch and delete any Secret in that namespace.

Without `runner-locks`, RBAC alone lets a runner pod create a lock under any name, because RBAC cannot
restrict a `create` by name. What still holds: a pod cannot change its own lock, which exists before its
session code runs; it cannot list locks or pods, so it does not know another pod's UID; and the operator
ignores a lock whose name is not the UID of a live runner pod, and removes it when it carries the
environment's label. What is lost: the API server no
longer proves which pod wrote a lock. Keep the policy on for fixed fleets and warm pools with an access list.

## NetworkPolicy

Set `spec.runner.networkPolicy.enabled: true`. The operator then manages:

- `<env>-egress`, selecting every pod labelled `claude.cloudeng.ps/environment=<env>` (runners and
  the orchestrator), egress only: DNS (UDP and TCP 53) to `k8s-app=kube-dns` pods in `kube-system`, TCP 443
  to each entry of `spec.runner.networkPolicy.egressCIDRs`, then every rule of
  `spec.runner.networkPolicy.additionalEgress` as written. With an empty list and no additional rules only
  DNS is allowed.
- `<env>-egress-apiserver`, in on-demand mode only, selecting the orchestrator pods: TCP to every
  address and port of the `default/kubernetes` Endpoints, so the spawn hook can reach the API server.
  The operator reads those Endpoints on every reconcile (no watch), so a control-plane IP change is picked
  up on the next reconcile of the environment (any change to it, its runners or its pods, and at the latest
the 10-minute resync); until then an enforcing CNI blocks the hook.

  When the manager flag `--apiserver-endpoints` (chart value `networkPolicy.apiServerEndpoints`, a list of
  `ip:port`, IPv6 bracketed) is set, the policy allows every listed port to every listed address instead (an address x port cross-product, so
  `10.0.0.1:6443,10.0.0.2:443` also opens 10.0.0.1:443 and 10.0.0.2:6443),
  and the Endpoints are not read. The chart's `rbac.namespaced=true` cannot grant `get` on
  `default/kubernetes`, so that mode requires the value whenever an on-demand environment, or a fixed
  fleet or warm pool with an access list, enables the policy; a control-plane IP change then needs a value
  update and a manager restart.
- `<env>-egress-apiserver-check`, for an environment with an access list whose runner pods run the
  [access check](authorization.md#fixed-fleets-and-warm-pools-the-access-check), selecting the pods labelled
  `claude.cloudeng.ps/access-check=true`: the same API server rule as `<env>-egress-apiserver`, so the check
  can read the list and write its lock. A fixed fleet gets this policy without `<env>-egress-apiserver`, and
  the Endpoints and `--apiserver-endpoints` rules above apply to it too. On a fixed fleet the default-deny
  policy `<env>-egress` is applied first: when the API server addresses cannot be read, the fleet has
  default-deny without this policy, the check in its pods cannot reach the API server and does not start
  sessions (`try again`), and the environment reports the failure until a later pass applies it. The other runner pods of a warm pool
  stay without the route.

`additionalEgress` takes up to 16 standard `NetworkPolicyEgressRule` objects for what `egressCIDRs` cannot
express: in-cluster services selected by pod or namespace labels, or ports other than 443 (for example an
internal proxy, an artifact mirror, or the reply sink of the real-environment test). An `ipBlock` in those
rules that covers `169.254.169.254` gets the metadata exclusion added, as `egressCIDRs` entries do.

`egressCIDRs` takes IPv4 CIDRs only, octets 0 to 255 and prefix 0 to 32 (CEL: "egressCIDRs must be IPv4 CIDRs"), at most 64 entries. A
NetworkPolicy cannot name hosts, so list the address ranges of `api.anthropic.com` and your git host
(see [Network requirements](https://code.claude.com/docs/en/self-hosted-environments-deploy#network-requirements)
for the full list, for example `downloads.claude.ai` when sessions install plugins). Ranges can change; if
your CNI offers DNS-aware policies (for example Cilium `toFQDNs` or Calico domain-based policies), use one
of those in addition to or instead of this policy, or route egress through a proxy. The metadata
exclusion is described in the checklist above.

kind enforces NetworkPolicy out of the box since v0.24.0 (kindnetd with
[kube-network-policies](https://github.com/kubernetes-sigs/kube-network-policies)), but the e2e suite
asserts only the policies' shape, not that traffic outside them is blocked.

## Secret hygiene

- **Environment key Secret.** Create it from a file written under `umask 077` (see
  [`examples/fixed-fleet.yaml`](../examples/fixed-fleet.yaml)); the key name defaults to
  `environment-secret`. The operator only references it by name and never reads its value into a log,
  event or condition.
- **Work-order Secrets.** The spawn hook creates `<orderID>-work-order` (key `jwt`), labelled with the
  environment and order ID and owned by the ClaudeEnvironment, then hands ownership to the ClaudeRunner,
  so deleting the runner deletes its work order.
- **Orphan sweep.** If the hook dies between its two creates, the Secret would hold a live JWT with no
  runner. On every on-demand reconcile the operator deletes a Secret that carries both operator labels,
  ends in `-work-order`, is controlled by the ClaudeEnvironment, is older than
  `onDemand.orchestrator.expectedSpawnSeconds`, and has no ClaudeRunner for its order (checked against the
  API server, not the cache). The delete uses UID and resourceVersion preconditions, the environment key
  Secret is excluded by name, and each deletion emits a Normal `OrphanedWorkOrderDeleted` event.
- **Operator-owned variables.** CEL rejects `runner.env` entries named `SELF_HOSTED_RUNNER_HOST_CONFIG_DIR`,
  `SELF_HOSTED_RUNNER_CLIENT_LABEL` or `SELF_HOSTED_RUNNER_ENVIRONMENT_SECRET` ("env may not set
  operator-owned variables"), and `extraArgs` that set operator-owned flags. It also rejects
  `onDemand.orchestrator.env` entries whose name starts with `CLAUDE_OPERATOR_` ("orchestrator.env may not
  set operator-owned variables"), because they would override the values the hook depends on.

### Personal data

`settings.lockToAccount` accepts an email address. The value is stored in the ClaudeEnvironment object
and passed to the runner as `--lock-to-account`, so treat the object as containing personal data and
limit who can read it. The runner's own `claude_code_self_hosted_runner_locked_account{email}` series
carries the account email as a label; drop or hash it at scrape time if your metrics store is broadly
readable (see [metrics](metrics.md)). A locked runner also writes the email to its own log, in its periodic
`polling ok ... locked_account=<email>` line, even when the fleet is locked by account ID; treat the runner
pods' logs as containing personal data too.

## RBAC scope and caches

The manager's ClusterRole is generated from the controllers' RBAC markers (`config/rbac/role.yaml`). Its
informers are scoped as follows:

| Object | Cached |
| :- | :- |
| Pods | Only pods with `claude.cloudeng.ps/role` in (`runner`, `orchestrator`) |
| ServiceAccounts, Roles, RoleBindings, NetworkPolicies | Only objects labelled `app.kubernetes.io/part-of=claude-code-self-hosted-runner` |
| Secrets, ConfigMaps | All, because users name them |

On a large cluster the Secret and ConfigMap caches cost memory and give the manager read access to every
Secret. Run the manager with `--watch-namespaces=<ns1>,<ns2>` (Helm value `watchNamespaces`) to limit every
cache to those namespaces; environments in other namespaces are then ignored. The ClusterRole itself is
not narrowed by the flag.

### Namespaced install

The chart value `rbac.namespaced=true` replaces the ClusterRole and ClusterRoleBinding with a Role and
RoleBinding in the release namespace, for clusters where the operator may not hold cluster-wide rights.
Every rule in the manager role is for namespaced resources, so nothing is lost; what changes is where the
operator may act. In this mode:

- The operator, the ClaudeEnvironment objects, the environment key Secret, the orchestrator and every
  runner pod live in the release namespace. The operator creates ClaudeRunners and pods in the
  environment's namespace, and the Role covers only its own. The CRDs are cluster-scoped and are
  installed as usual.
- Leave `watchNamespaces` empty to watch the release namespace only: the chart passes that namespace as
  `--watch-namespaces`, since a Role cannot grant the cluster-wide list and watch an empty flag asks for.
  To serve more namespaces, list them in `watchNamespaces`; for each one other than the release
  namespace the chart also installs a copy of the manager Role and a RoleBinding to the manager
  ServiceAccount, so environments there need no hand-made RBAC. The namespaces must exist before the
  install or upgrade.
- Set `networkPolicy.apiServerEndpoints` if any on-demand environment, or any fixed fleet or warm pool
  with an access list, enables `spec.runner.networkPolicy`;
  a Role cannot grant `get` on the `default/kubernetes` Endpoints. The symptom without it is in
  [troubleshooting](../TROUBLESHOOTING.md#--watch-namespaces-mistakes).

The README quickstart uses two namespaces and so does not apply as written. A single-namespace install
looks like this:

```bash
kubectl apply -f examples/namespace.yaml   # claude-runners, labelled Restricted
helm install claude-selfhosted-operator oci://ghcr.io/ahmadmasry/charts/claude-selfhosted-operator \
  --namespace claude-runners \
  --set rbac.namespaced=true
```

Then create the Secret and the ClaudeEnvironment in `claude-runners` as in the quickstart.

To let the namespaced operator also serve a second namespace, add it to `watchNamespaces`; the chart
installs the Role and RoleBinding there and the manager watches it after the rollout:

```bash
kubectl create namespace team-a
kubectl label namespace team-a pod-security.kubernetes.io/enforce=restricted
helm upgrade claude-selfhosted-operator oci://ghcr.io/ahmadmasry/charts/claude-selfhosted-operator \
  --namespace claude-runners --reuse-values --set watchNamespaces=claude-runners\,team-a
```

The release namespace keeps its Role whether or not it is in the list; a list that omits it only stops the
manager from watching it. Past a handful of namespaces, the default cluster-scoped RBAC with
`watchNamespaces` is the simpler shape.

The orchestrator Role (one per on-demand environment, `<env>-orchestrator`) grants `get` on its own
`claudeenvironments` object, `create, get` on `clauderunners` (plus `list` when `maxConcurrentRunners` is
above 0) and `create, patch, delete` on `secrets`. The manager needs `create, patch, delete` on Secrets
because it can only grant what it holds.

The runner Role (`<env>-runner`, only while an environment with an access list runs the
[access check](authorization.md#fixed-fleets-and-warm-pools-the-access-check) or still has a standby runner
that has not ended) grants exactly two rules: `get` on `configmaps` limited by `resourceNames` to the
ConfigMap of the access list, and `create, get` on `clauderunnerlocks`. It is bound to the runner pods'
ServiceAccount: `podTemplate.serviceAccountName`, or `<env>-runner`, which the operator creates, when the
template names none or names `default`. The namespace's `default` ServiceAccount never gets these rights.

## Image supply chain

- The operator image `ghcr.io/ahmadmasry/claude-self-hosted-environment-operator` is multi-arch, tagged
  `vX.Y.Z` and `vX.Y` (never `latest`), signed keyless with cosign through GitHub OIDC, and carries an SPDX
  SBOM attestation. Verify before deploying:

  ```bash
  cosign verify \
    --certificate-identity-regexp 'https://github.com/AhmadMasry/claude-self-hosted-environment-operator/.*' \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    ghcr.io/ahmadmasry/claude-self-hosted-environment-operator:vX.Y.Z
  ```

  `cosign verify-attestation --type spdxjson` with the same identity flags checks the SBOM. See
  [release](release.md).
- The runner image is yours. Anthropic publishes none and this project never publishes one, because it
  bundles Anthropic's `claude` binary. Build it from
  [`examples/runner-image`](../examples/runner-image/README.md), pin `CLAUDE_CODE_VERSION`, and reference it
  by tag or digest: CEL rejects an image without one and rejects `:latest` ("runner.image must carry a tag or
  digest and must not use :latest").
