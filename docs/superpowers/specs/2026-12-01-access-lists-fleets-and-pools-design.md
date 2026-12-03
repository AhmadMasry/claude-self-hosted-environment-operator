# Access lists on fixed fleets and warm pools: design

Date: 2026-12-01
Status: approved by the user on 2026-12-01; built with the refinements listed in section 15;
released in 0.6.0. The real-environment run of section 10 was done on 2026-12-02; `docs/authorization.md` records what it showed.
Extends: `docs/authorization.md` (access lists as shipped in v0.4.0, v0.4.1 and v0.5.0) and
`docs/superpowers/specs/2026-10-02-claude-selfhosted-operator-design.md`

## 1. Purpose, decisions and terms

An access list (`spec.authorization`) says which Anthropic accounts an environment serves. Today it
works only on on-demand environments without standby runners, because only there the operator sees
the session's account before a runner exists. This design brings the same three behaviours to fixed
fleets and warm pools:

1. A session from an account that is not on the list does not run.
2. The person is told why, in their own client.
3. A running session is stopped when its account is taken off the list.

Decisions made with the user:

- 2026-11-26: identifiers are "IDs only"; revocation: "stop sessions already running also if it is
  not too expensive."
- 2026-11-30: "can we have the same mechanics for on demand mode whitelisting for both fixed fleets
  and warm pools after our session today?", and after the answer: "we need to stop running session
  too". Stopping is a requirement for both modes.
- 2026-12-01: "the above design will not touch anything from the on-demand side, correct?" Read
  here as a requirement: an on-demand environment behaves exactly as in v0.5.0 (section 6), with
  the one exception in the next decision.
- 2026-12-01, on an access list together with `runner.settings.lockToAccount`: "then also refuse
  it on on-demand, the behaviour should be consistant". The combination is rejected in every mode
  (section 4.7). This is the only change to on-demand.
- 2026-12-01: "keep lockToAccount". The field is not removed in favour of a list with one ID
  (section 13).
- 2026-12-01: "I reviewed the spec, proceed." The three points that section 14 left to the
  reviewer stand as written.

Terms used below:

| Term | Meaning |
| :- | :- |
| Protected environment | A ClaudeEnvironment with `spec.authorization`. |
| On-demand environment | `spec.onDemand` with `orchestrator.minIdle` at 0: one pod per session, requested through the spawn hook. |
| Warm pool | `spec.onDemand` with `orchestrator.minIdle` above 0. |
| Standby runner | A runner a warm pool starts ahead of any session. It takes whatever session is queued next. |
| Fixed fleet | `spec.fixed`: a Deployment of runners that take queued sessions. |
| Owner | Anthropic's word for the account a session belongs to. A runner serves one owner. |
| Lock | The new record in which a runner pod states which account it serves (section 4.2). |

## 2. Facts the design rests on

Measured on the real test environment on 2026-11-30, with a script standing in for the check
(kind, operator built from master at 2bb52d7). Timings are single observations, not guarantees.

| Fact | Fixed fleet | Warm pool |
| :- | :- | :- |
| A check at the wrapper step can verify the session's account with Anthropic's verifier | Yes | Yes |
| A refused session shows the check's message to the person | Yes | Yes |
| The spawn hook sees the session before a runner takes it | There is no hook | Only when no standby is idle: 2 of 19 requests. The other 17 were `prewarm` requests with no session |
| Deleting the pod of a running session | The next runner picked it up and the check refused it 7 s after the delete | Refused 19 s after the delete |
| Anthropic offers a refused session to the next runner | Yes, at least 8 times for one session, no end within about 40 minutes | Yes, after waits of 28, 47, 93, 188 and 327 s, one standby pod per attempt (19 pods in 15 minutes for about nine queued sessions) |

Further observations:

- After any session a fleet runner logs "account workload drained — exiting (grace=0, no re-poll).
  Orchestrator will restart." and exits with code 0 (pod status `Completed`). The kubelet restarted
  it in the same pod about 1 s later, and the restarted runner picked up the next queued session
  within 3 s. After two quick exits the pods sat in `CrashLoopBackOff`.
- The runner exposes its account only as an email address
  (`claude_code_self_hosted_runner_locked_account{email}`); `/healthz` has no account at all. The
  operator must never read an email, so it cannot learn a pod's account from the runner.
- An access list mounted into the pod as a ConfigMap file took 47 s to show an edit.
- A ServiceAccount token bound to a pod reached the API server with
  `authentication.kubernetes.io/pod-name` and `pod-uid` in the user's extra fields (Kubernetes
  v1.37 on kind).

Not tested, for lack of a second account: any case where two different accounts meet on one pod.

## 3. The design in brief

One sentence: the pod checks the session before Claude starts, tells the operator whose session it
is in a way session code cannot forge, and the operator deletes the pod when that account leaves
the list.

What happens to a session on a protected fixed fleet or warm pool:

1. A runner takes the session and clones its repository. This is Anthropic's runner; the operator
   has no say before this point.
2. The runner starts the operator's **access check** in place of Claude.
3. The check verifies the session token with Anthropic's verifier and reads the access list from
   the Kubernetes API. It applies the rule the spawn hook applies (`internal/authz`).
4. The check writes a **lock**: a small object that says "pod P serves account A". A pod can write
   only its own lock, once.
5. Allowed: the check hands over to Claude, through the environment's own wrapper script if it has
   one. Refused: the check prints the reason and fails, and the person's client shows it.
6. The operator watches locks and access lists. When a lock's account is no longer listed, it
   deletes the pod. Anthropic hands the session to another runner, whose check refuses it with the
   reason.

Two rules keep this sound:

- **A pod runs Claude only for the account in its lock, and never after it has refused a session.**
- **On a fixed fleet, a pod whose runner has exited is replaced, not reused.** A pod then serves
  one account for its whole life, as an on-demand pod does.

## 4. Components

### 4.1 The access check

The check is the operator's hook binary (`cmd/spawn-runner`) under one more name, as the refusal
wrapper of v0.5.0 is. An init container, `install-access-check`, copies it from the operator's
image into a volume the runner container mounts read-only. The runner gets `--exec-path` pointing
at it.

It runs in every runner pod of a protected fixed fleet and in every standby runner pod of a
protected warm pool. It does not run in on-demand pods (section 6).

Why the wrapper step: Anthropic starts the wrapper "in place of the Claude Code binary each time
it starts a session, including when a session resumes or is requeued", so the check also runs on
every resume. A `checkout` hook would run earlier, but it replaces the built-in clone, so a
session that passes could not be cloned normally.

Steps, in order:

1. **Verify the token.** Run `"$CLAUDE_RUNNER_CLAUDE_BIN" self-hosted-runner decode-token`. It
   reads `CLAUDE_CODE_SESSION_ACCESS_TOKEN`, verifies the signature against Anthropic's keys and
   checks expiry. A non-zero exit ends the check: the session is not started.
2. **Check the claims.** `decode-token` "performs the signature and expiry checks only", so the
   check does the rest:

   | Claim | Required |
   | :- | :- |
   | `iss` | exactly `ccr` |
   | `ccr:role` | exactly `session_worker` |
   | `act.sub` | starts with `user:` |
   | `ccr:account_id` | matches `^user_[A-Za-z0-9_-]{1,128}$` and equals `act.sub` without `user:` |

   A session created by an agent (Claude Tag) has no user account and is refused in Enforce mode,
   as it is on on-demand today.
3. **Read the list** from the API server, not from a mounted file, and decide with
   `authz.Parse` and `Decide`.
4. **Write the lock** (section 4.2) whenever there is a verdict, for an allowed and for a refused
   session alike. In Audit mode nobody is refused, so the lock always records a started session.
5. **Act.**
   - Allowed, or Audit mode: `exec` the next program with the same arguments, environment, stdin
     and file descriptors. The next program is the environment's `runner.wrapperScript` when it
     has one, else `$CLAUDE_RUNNER_CLAUDE_BIN`. The user's wrapper is unchanged.
   - Refused: print one line to stderr and exit 1.

The check reads its settings (the list's ConfigMap name and key, the mode, the next program) from
files the init container wrote, and the pod's name and UID from a projected volume. It never reads
`CCR_SESSION_ACCOUNT_EMAIL`, and it never prints the token, an email, or a ConfigMap name: the
person sees the wrapper's stderr.

Not checked: the token's `aud` (the environment ID). The operator does not know the environment's
ID, and the token is handed to the check by the runner that claimed the session with this
environment's key; it does not arrive from a network peer.

What the check prints. "Access denied" is used only for a verdict:

| Situation | Enforce | Audit | Line on stderr |
| :- | :- | :- | :- |
| Account on the list | starts | starts | none |
| Account not on the list | refused | starts | `Access denied: account user_... is not on this self-hosted environment's access list; ask the environment's administrators to add this account ID` |
| No user account (agent session) | refused | starts | `Access denied: this session has no user account ID, ...` |
| List missing (no ConfigMap or key) | refused | starts | `Access denied: this self-hosted environment's access list is unavailable, ...` |
| Token not verified, or claims wrong | not started | not started | `Access check failed: this session's identity could not be verified on this self-hosted environment` |
| List or lock could not be read or written | not started | starts | `Access check failed: this self-hosted environment could not check its access list just now; try again` |
| Pod's lock is a refusal, or was written by an earlier runner in the pod, or names another account and the check cannot tell which runner wrote it | held, then not started | same | `Access check failed: this runner is being replaced; the session is retried on another runner` |
| Pod's lock names another account, and the runner that wrote it is still running | not started | not started | `Access check failed: this runner is busy with another person's session; your session is retried on another runner` |
| Pod's lock of the same account was written by an earlier check and the check cannot tell which runner wrote it | not started | starts | `Access check failed: this self-hosted environment could not check its access list just now; try again` |

The first three lines are the existing messages of `internal/authz`, unchanged.

The `held` row is the first rule of section 3. When the check finds that its pod already has a lock
that records a refusal, or a lock written by an earlier runner in the pod, the pod is one the
operator is about to replace. The check then waits, without starting
Claude, for the pod to be deleted: the runner hands the session back and Anthropic gives it to
another runner, with no failure shown. If the pod is still there after 60 seconds, the check fails
with the line above. A lock for another account that the runner of this check wrote itself means
that runner still serves that account (with `runner.capacity` above 1), and the operator does not
replace the pod while it does: the check fails the session at once with the `busy` line, in both
modes, and leaves the lock as it is (diagnostic result `runner_busy`). When the check cannot tell
which runner wrote the lock, the two cases cannot be told apart and the session is held.

"Written by this runner" is one runner life per lock. The runner's start is that of the container's first
process (PID 1, the runner or the init that started it): field 22 of `/proc/1/stat`, in clock ticks since
boot. The check reads it before it writes the lock and records it in the lock as `runnerStartTicks`; a value
it cannot read is left out. When both the stored lock and this check have the value, the lock is taken for
this runner's when the two are equal; within one boot of the node two runners never share it, also when both
started within one second, and no clock takes part. Different ticks are a later runner; the check then also
reads its start time, and when that is more than a second before the lock's `checkedAt`, the node's clock
was set back since the lock was written, the operator cannot see the restart, and the check answers as the
times alone would. A clock set back after a restart and before that runner's first check makes the check
start one session of the lock's account, which the operator, having recorded the restart before the step,
then cuts when it replaces the pod; the outcome is that of a repeated tick value. Otherwise the start is
turned into a time with `btime` from `/proc/stat` and compared with the stored lock's `checkedAt` in whole
seconds, as the lock stores them; the same second counts as the same life. A lock the check has just created
carries the check's own time, which no runner start can be after, so the start is read only for a lock
written in an earlier second. After a reboot that the pod survives, the tick count starts again and a
restarted runner's value can, rarely, equal the stored one; a session of the lock's account then starts and
the operator replaces the pod. The operator's rule (section 4.6) was extended to agree with the check: a
running runner also counts as gone when its previous run ended at or after the lock's `checkedAt`, so a
runner restarted within the lock's second, which the check holds, gets its pod replaced once it is ready. A
cluster whose lock CRD predates the field stores the lock without it. The lock a check has just created
still carries the ticks it sent, because the create response does not clear them, so it is judged by equal
ticks; a lock read back later carries none, and the times decide. The outcome is that of the times either
way, and the check compares only the account and the refusal of the lock stored with the lock it wanted, so
the missing field never makes it someone else's lock. A refusal is still refused with its own line first.

The check gives itself 30 seconds for steps 1 to 4.

### 4.2 The lock: `ClaudeRunnerLock`

A new namespaced kind, written by runner pods and read by the operator.

```yaml
apiVersion: claude.cloudeng.ps/v1alpha1
kind: ClaudeRunnerLock
metadata:
  name: 00000000-0000-4000-8000-000000000001     # the pod's UID
  namespace: claude
  labels:
    claude.cloudeng.ps/environment: prod
  ownerReferences:
    - apiVersion: v1
      kind: Pod
      name: prod-runner-5d8c7b9f4-abcde
      uid: 00000000-0000-4000-8000-000000000001
spec:
  podName: prod-runner-5d8c7b9f4-abcde
  accountID: user_01EXAMPLE0000000000000001
  sessionID: cse_01EXAMPLE0000000000000001       # the first session, for reference only
  refused: false
  checkedAt: "2026-12-01T10:00:00Z"              # the pod's clock when the check wrote the lock
  runnerStartTicks: 4242                         # the runner's start, clock ticks since boot; optional
```

- **One per pod, named after the pod's UID.** A UID is never reused, so a new pod never meets the
  lock of an old one, and the admission rule is a single equality.
- **Immutable.** The CRD rejects any change to `spec` (`self == oldSelf`, as `ClaudeRunner` does).
  There is no status.
- **Written before Claude starts**, so it exists before any session code runs in the pod.
- **Deleted with the pod**, through the owner reference.
- `refused: true` records that the pod turned a session away. It is how the operator learns of
  refusals on fleets and pools (section 4.8).
- `checkedAt` is the pod's own clock at the moment the check wrote the lock. The operator
  compares it with the start and exit times of the runner container, which the same node's clock
  sets, to tell whether the runner that wrote the lock has exited (section 4.6). No clock of another
  machine takes part in that comparison.
- `runnerStartTicks` is the start of the container's first process, the runner that wrote the lock, in
  clock ticks since the node booted (at least 1). The check compares it with its own runner's to tell
  a runner life from the next (section 4.1). It is absent when the check could not read it. The
  operator does not read it: it cannot read the pod's `/proc`.
- The `claude.cloudeng.ps/environment` label names the environment, so each controller finds the
  locks of its own environment. It is not trusted: a lock counts only when its name and
  `podName` match a live runner pod of that environment.

When the lock already exists, the check reads it. Same account, not a refusal, and written by the
runner that started this check: the session starts (a second session of the same owner, for example
at `capacity` above 1). Written before this runner started, which on a fixed fleet means the kubelet
restarted the runner in the same pod: the session is held. "Written by" and "before" are decided as
section 4.1 says. Anything else: the held row of the table
in section 4.1.

### 4.3 Who may write a lock: RBAC and admission policy

Session code runs as the same user as the check and can read the pod's API token. The design
assumes it will. What that token can do:

| Right | Scope | Why |
| :- | :- | :- |
| `get` ConfigMap | the one ConfigMap that holds the list, by name | the check reads the list |
| `create`, `get` ClaudeRunnerLock | the namespace | the check writes and re-reads its lock |

There is no `list`, `update`, `patch` or `delete`, and nothing on Pods or Secrets. The Role
`<env>-runner` is bound to the ServiceAccount the runner pods use: `podTemplate.serviceAccountName`
when the environment names one, else a ServiceAccount `<env>-runner` the operator creates. The
namespace's `default` ServiceAccount is never given these rights: a pod template that names
`default` counts as naming none, and its pods run as `<env>-runner`. A ServiceAccount the pod
template names keeps whatever else is bound to it, and the check mounts its token into the pod,
whatever `automountServiceAccountToken` says, where session code can read it. Such a ServiceAccount
should therefore hold no other Kubernetes rights; the rights in the table above are the whole of
the token's rights only for the `<env>-runner` ServiceAccount the operator creates.

These objects, and the NetworkPolicy of section 4.4, exist while the environment has an access
list and either runs the check or still has a standby runner that has not ended. Scaling a pool
down to `minIdle` 0 therefore does not take them from standby pods that are still running.

A new ValidatingAdmissionPolicy, `runner-locks`, ships next to the two the operator already has
(`config/admission`). It matches the creation of a ClaudeRunnerLock by any ServiceAccount and
allows it only when all of these hold:

- the token is bound to a pod (the request carries `authentication.kubernetes.io/pod-uid`),
- `metadata.name` equals that pod UID,
- `spec.podName` equals the token's pod name,
- the only owner reference is that pod,
- the lock carries no finalizers.

A lock created with a finalizer would never be removed: the pod's token can only create and read
locks, garbage collection after the pod is gone waits for the finalizer, and a delete by the
operator only marks the lock.

So a pod can create one object: its own lock. A token that is not bound to a pod can create none.

The policy needs Kubernetes 1.30, like the existing two, and follows the same switch
(`admissionPolicy.enabled`). Without it, RBAC alone lets a runner pod create a lock under any
name. What still holds then: a pod cannot change its own lock, which exists before its session
code runs; it cannot list locks or pods, so it does not know another pod's UID; and the operator
ignores a lock whose name is not the UID of a live runner pod, and removes it when it carries the
environment's label. What is lost: the API
server no longer proves who wrote a lock. The docs will say to keep the policy on for protected
fleets and pools.

### 4.4 Changes to runner pods

Only for pods that run the check:

- Init container `install-access-check` from the operator's image (`--hook-image`), under the
  Restricted profile, writing to an `emptyDir` that the runner container mounts read-only.
- A projected volume, read-only, with a ServiceAccount token (bound to the pod, 10-minute expiry,
  rotated by the kubelet), the cluster CA, and the pod's name and UID.
  `automountServiceAccountToken` stays as the environment sets it; the default remains off.
- `--exec-path` set to the check, placed before `extraArgs`.
- Label `claude.cloudeng.ps/access-check: "true"`, so the operator can tell these pods apart.
- With `runner.networkPolicy.enabled`, a second policy, `<env>-egress-apiserver-check`, gives
  these pods the egress rule of `<env>-egress-apiserver`, so they can reach the API server. It is
  a separate object because one policy has one pod selector, and the on-demand pods of a warm
  pool must stay without that route.

The mode and the list's ConfigMap name and key become part of the pod, so changing them rolls a
fixed fleet. Edits to the list's content do not: the check reads it on every session start.

The operator's image must be pullable by runner pods. Without `--hook-image` a protected fleet is
not started and the environment is Degraded with `HookImageUnset`: a fleet without the check would
serve everyone.

### 4.5 Spawn hook: one exemption, for warm pools

Today the hook refuses any request without an account ID. A pre-warm request has none: "This is a
pre-warming request, with no session yet". The hook lets a request through without the list check
when all of these hold, and marks the ClaudeRunner it creates with `spec.standby: true`:

- the environment has `onDemand.orchestrator.minIdle` above 0,
- `CLAUDE_RUNNER_SPAWN_REASON` is `prewarm`,
- the request has no session ID and no account ID.

Every other request is handled exactly as today. A session that reaches the hook on a warm pool,
because no standby was idle, is checked by the hook and gets an ordinary on-demand pod without the
in-pod check; `authorization.refusal` applies to it as on on-demand.

The exemption does not key on "no account ID" alone. An agent session also has none, and it stays
refused.

### 4.6 Controllers: stop, replace, report

| Situation | Action | Controller |
| :- | :- | :- |
| Standby runner without a lock | Nothing: it is idle, or its session has not reached the check | ClaudeRunner |
| Standby runner; its pod's lock records a started session for an account that is not listed (Enforce) | Runner ends Failed/`Unauthorized`, pod deleted. This is the existing stop path, fed with the lock's account instead of `spec.accountID` | ClaudeRunner |
| Standby runner; its pod finished and its lock is a refusal | Runner ends Failed/`Unauthorized` with the refusal's reason, not Succeeded | ClaudeRunner |
| Standby runner in a protected pool whose pod lacks the `access-check` label (started before the list applied), in Enforce mode | Runner ends Failed/`Unauthorized`, pod deleted | ClaudeRunner |
| Fleet pod; its lock records a started session for an account that is not listed (Enforce) | Pod deleted | ClaudeEnvironment |
| Fleet pod that has a lock, of either kind, and whose runner has exited since the lock was written: the runner container was started after the lock's `checkedAt`, or its last exit is not older than `checkedAt` | Pod deleted once the runner container is running and ready, or waiting; the Deployment starts a fresh one | ClaudeEnvironment |
| Runner pod of a fixed fleet's environment that a ClaudeRunner controls (left by a warm pool or on-demand mode before the switch to `fixed`) | Nothing from the ClaudeEnvironment controller: it is not a fleet pod, is not counted for `AccessCheckPending`, and its lock is kept while it lives. The ClaudeRunner controller handles it as above | ClaudeRunner |
| Lock that matches no live runner pod by name and UID | Lock deleted (for a pod that is gone, the owner reference has normally done it) | ClaudeEnvironment |
| Lock of an environment that no longer has an access list | Lock deleted | ClaudeEnvironment |

A pod whose lock is a refusal is not deleted at once. Its runner must first report the refusal to
the session, which is what puts the reason in front of the person; the pod goes when the runner
has exited (fleet) or finished (pool).

Before it stops anything, the controller reads the list and the environment from the API server,
not the cache, as `checkAccess` does today. A list or environment that cannot be read is an error
and a retry, never a verdict. Pods are deleted with a UID precondition. On a pass that cannot read
the list, an Enforce-mode fleet deletes no pod, one whose runner has exited included: the check in
that pod cannot start a session without the list either.

New watches: both controllers watch ClaudeRunnerLocks. The ClaudeEnvironment controller already
watches runner pods and the access list's ConfigMap.

Why a fleet pod is replaced:

- It enforces "one pod, one account". Without it the restarted runner serves the next owner in a
  pod whose lock names the previous one.
- Anthropic describes the same: the runner exits "so the orchestrator you deploy it under, such as
  Kubernetes, can restart it with a fresh disk, ready to serve any owner". A container restart in
  the same pod keeps the `emptyDir` workspace, so it is not a fresh disk.
- It keeps refusals from taking capacity offline. A refused session ends in about 20 seconds, and
  repeated quick exits put the container into the kubelet's restart back-off (10 s doubling to
  5 minutes).

The rule is tied to the lock on purpose. A pod without a lock has served nobody, so a runner that
crashes at start is left to the kubelet's back-off as today. A restart that happened before the
lock was written does not count either: a runner that failed once at start and then took a
session is not interrupted.

The operator decides this from times in every state, never from the state alone. The kubelet
reports a container's state with a delay, so a pod can still show the back-off of an earlier
failure when its lock appears. A container that is not running counts as exited only when its
last exit is not older than `checkedAt`. When a time is missing the pod is kept until its next
status update; the check in the pod keeps the first rule of section 3 meanwhile. These times come from
the node's clock in whole seconds, which makes the decision wrong in two cases. A lock written in the
very second in which the runner's previous run ended makes the operator replace the pod while a session
runs; the runner registers, takes a session and clones first, so in practice this cannot happen. A node
clock set back after the lock was written hides the restart from the operator; the check notices it
(section 4.1) and lets the pod go on serving the lock's account. Only when the restarted runner's start,
by the set-back clock, falls in the second before the lock's `checkedAt` or in that second itself is a
session held; it fails after 60 seconds, and the next restart falls outside that window.

The kubelet restarts the container about a second after the runner exits, before the pod is gone. A
session the restarted runner takes reaches the check, which finds the lock written by an earlier runner
in the pod and holds the session, whatever its account, as described in section 4.1: apart from the
cases above, no session starts in a pod whose runner has already served one, so the delete interrupts
none. Anthropic then gives it to another runner; a session moved after a delete in 7 s in the spike.

### 4.7 API and validation

`ClaudeEnvironment`:

- Removed: the rule "authorization requires onDemand" and the rule that rejects `authorization`
  with `onDemand.orchestrator.minIdle`.
- Added: `authorization` cannot be combined with `--lock-to-account`, in any mode. The rule
  covers the three ways the flag can be set: `runner.settings.lockToAccount`, `--lock-to-account`
  in `runner.extraArgs`, and `SELF_HOSTED_RUNNER_LOCK_TO_ACCOUNT` in `runner.env`. Reasons:
  - Anthropic assigns a pre-locked runner the sessions of one account only (section 12), so the
    list could act on that one account. Every other person, listed or not, would wait with no
    message.
  - The operator cannot compare the two settings: the flag accepts an email address, and the
    operator handles account IDs only.
  - A rule that is strict now can be relaxed later without breaking anyone.
- Added: `authorization` cannot be combined with `fixed.persistentWorkspace`. This follows from
  the rule above, because a persistent workspace requires `lockToAccount`. It keeps its own
  message so that a person is not sent from one error to the next. Replacing the pods of such a
  fleet would not give a fresh workspace either.
- Effect on existing objects: the `--lock-to-account` rule is the only one that can reject an
  object that is valid in v0.5.0, namely an on-demand environment with both settings. From
  Kubernetes 1.30 the API server accepts an update to such an object while its `spec` is
  unchanged (validation ratcheting, section 12), so it keeps working and is refused at its next
  `spec` edit. On older clusters every update to it can be refused. The upgrade notes say to
  remove one of the two settings before upgrading.
- `authorization.refusal` has no effect on a fixed fleet, which has no spawn hook. Its value is
  defaulted by the API server, so it cannot be rejected there.
- No new field. Setting `authorization` on a fixed fleet or a warm pool is the opt-in; no
  existing object can have that combination, because validation rejected it until now.

`ClaudeRunner`: new optional `spec.standby` (boolean, written by the hook, immutable like the rest
of the spec).

`ClaudeRunnerLock`: new kind (section 4.2), short name `crlock`, print columns Pod, Account,
Refused, Age.

### 4.8 Status, events and metrics

- `AccessRestricted` stays the one condition. On a fleet or pool its message says the check runs
  in the runner pods. While a rollout is under way it names how many runner pods do not run the
  check yet (reason `AccessCheckPending`), and it is True only when all do. The pods are counted
  before anything else in the pass, so a pass that stops early cannot report True.
- Degraded, new reason `AccessCheckBypassed`: the environment's `lifecycleHooks` ConfigMap has a
  `command` hook, or `runner.env` sets `SELF_HOSTED_RUNNER_EXEC_PATH`. Anthropic's runner ignores
  both once `--exec-path` is set, so the check still runs; the message says to use
  `runner.wrapperScript`.
- Existing reasons apply unchanged: `AccessListMissing`, `AccessListInvalid`,
  `EnvironmentKeyShared`, `HookImageUnset`.
- Events and the `claude_operator_runners_total{outcome="unauthorized"}` counter:
  - warm pool: on the ClaudeRunner, as today, when it ends Failed/`Unauthorized`;
  - fixed fleet: a Warning `Unauthorized` event on the ClaudeEnvironment and one count when the
    operator deletes a pod because its lock was a refusal or its account left the list. Both are
    made once, with the delete.
- Audit mode: `UnauthorizedAudit` is reported when the pod finishes (pool) or is replaced (fleet),
  not at session start. The lock is the only record until then.
- The check writes one diagnostic line per decision to the container's log (session ID, hashed
  account ID, outcome), the way the spike did through `/proc/1/fd/1`. If that write fails the
  check carries on.

## 5. What a person sees

| Case | Fixed fleet and warm pool |
| :- | :- |
| Not on the list, new session or message | The client stops and shows the "Access denied" line. In Claude Desktop this was "Claude Code stopped or couldn't start in this self-hosted environment" with the line under "View details" (seen on 2026-11-30 for the same wrapper path). |
| After that | Anthropic keeps offering the session to further runners, with growing waits. Each attempt is refused the same way. |
| Removed from the list during a session | The session is interrupted when the pod is deleted, then fails with the "Access denied" line on the next runner (7 s on the fleet, 19 s on the pool in the spike). |
| On the list | No difference, apart from the check's time at each start: one call to Anthropic's key endpoint and two or three to the Kubernetes API. |

## 6. What does not change

For an on-demand environment (`minIdle` at 0):

- The spawn hook decides before any pod exists; `AtSpawn` and `InSession` work as in v0.5.0.
- The controller stops a running session from the account ID in the spawn request.
- Runner pods get no check, no API token and no route to the API server.
- `internal/authz` is used as it is.
- No field changes meaning. Existing manifests stay valid, with the one exception decided on
  2026-12-01: an access list together with `--lock-to-account` is rejected (section 4.7).

Shared code that is edited, and why it cannot change on-demand behaviour:

| Place | Edit | Guard |
| :- | :- | :- |
| Validation rules | two rules lifted, two added | the lifted rules and the `persistentWorkspace` rule only affect objects that were invalid before; the `--lock-to-account` rule is the one deliberate change to on-demand |
| Spawn hook | pre-warm exemption | applies only with `minIdle` above 0 |
| ClaudeRunner controller | reads the lock's account | only for a runner with `spec.standby`, which only the exemption sets |
| Hook installer code | one more installed name | separate entry point |

Requirement for the implementation: the existing on-demand unit, envtest and e2e tests pass
without edits, and the real-environment on-demand test is re-run before release.

## 7. Security: who can do what

| Who | Attempt | What stops it | What remains |
| :- | :- | :- | :- |
| Member not on the list | Run a session | The check refuses before Claude starts; none of their code runs | Their repository is cloned into the pod first |
| Member not on the list | Use up capacity with many sessions | `maxConcurrentRunners` caps a pool's pods | Each attempt occupies a runner for about 20 s and Anthropic repeats it (section 8) |
| Listed member's session code | Write a lock for another pod | Admission policy; lock names are pod UIDs, which it cannot list | Nothing, with the policy on |
| Listed member's session code | Change or delete its own lock, so a later removal is missed | The lock is immutable and written before Claude starts; the `<env>-runner` token has no update or delete right | Nothing, unless a ServiceAccount named in the pod template holds such a right through another binding |
| Listed member's session code | Use any other right of the pod's token | With `<env>-runner`, the token has no other right | A ServiceAccount the pod template names brings every right bound to it, since the check mounts its token: give it no other Kubernetes rights (section 4.3) |
| Listed member's session code | Read the access list | Allowed: it holds the right the check needs | Sessions can see the listed account IDs. They are not email addresses |
| Listed member's session code | Leave something in the pod for the next owner | One pod, one account; a fleet pod is replaced after its runner exits, and the check starts no session in a pod whose lock was written by an earlier runner in the pod | Sessions of the same account share a pod within one runner life (`capacity` above 1) |
| Listed member, fixed fleet | Copy the environment key and run a runner elsewhere | Nothing. A fixed fleet keeps the key in the pod (`SecretOnRunners` reports it) | Removing them from the list does not undo it: rotate the key. A warm pool does not have this problem; its pods hold a single-use work order |
| Removed member | Keep a running session | The operator deletes the pod; the next runner's check refuses | The seconds until the operator acts |
| Anyone with another runner on the same key | Run refused sessions there | `EnvironmentKeyShared`, within the namespace | A copy of the key elsewhere is not detected (existing limit) |

Trust placed in Anthropic's runner: that it starts the wrapper for every session start, and that
the token it hands over is the session's. The design does not rely on the runner's own
one-owner lock; the first rule of section 3 enforces it again in the pod.

## 8. Costs and limits

Weaker than on-demand, by construction:

- A pod exists and the repository is cloned before a refusal.
- Runner pods hold an API token and can reach the API server. On-demand pods have neither.
- **Retries cannot be cut off.** On on-demand the hook ends them with exit code 2. A fleet or a
  standby runner takes queued work without asking, so Anthropic's retries arrive at a runner every
  time. How long Anthropic keeps retrying is not documented and did not end within 40 minutes.
- **Each refused attempt uses a runner.** On a pool that is one standby pod per attempt, and the
  orchestrator pre-warms its replacement. On a fleet the pod is out for about 20 s and is then
  replaced. A member who is not on the list can therefore slow the environment down for the people
  who are. Sizing (`minIdle`, `fixed.replicas`) and `maxConcurrentRunners` bound the effect; the
  operator cannot remove it.
- A fixed fleet keeps the environment key in the pod (section 7).

Other limits:

- A fixed fleet starts one pod per runner exit. A session the restarted runner picked up in the
  old pod is held, not started, until the pod is gone (section 4.6).
- `fixed.persistentWorkspace` cannot be combined with an access list.
- A `command` lifecycle hook is not run in pods that run the check (section 4.8).
- The installer uses the operator's default resources (requests 10m and 16Mi, limits 50m and
  32Mi) unless the environment replaces them; a namespace LimitRange with higher minimums rejects
  a pod with the defaults. A fixed fleet replaces them with `fixed.accessCheckInstaller`; a warm
  pool uses `onDemand.orchestrator.hookInstaller`, as refusal pods do.
- Agent (Claude Tag) sessions are refused in Enforce mode, as on on-demand.

## 9. Failure handling

| Failure | Result |
| :- | :- |
| API server unreachable from the pod, or the request is rejected | Enforce: session not started, "Access check failed". Audit: it starts |
| Anthropic's key endpoint unreachable | Session not started in both modes: without a verified token there is no account to report |
| Lock cannot be written | Enforce: session not started. Claude never starts without a lock. Audit: it starts and the diagnostic line says the record is missing |
| Operator down | The check keeps refusing at start and resume. Stopping running sessions and replacing fleet pods wait for the operator |
| Mode switched from Audit to Enforce | A fleet rolls. A standby pod started under Audit still lets its session start, and the operator stops it at once from the lock |
| Access list added to a running fleet or pool | A fleet rolls; `AccessRestricted` is True only when every pod runs the check. Standby pods without the check are stopped |
| Admission policy off or cluster below 1.30 | Works with the reduced guarantee of section 4.3 |

## 10. Testing

- **Unit.** The check, table-driven: claims, list outcomes, lock outcomes, every stderr line, and
  that no line carries an email, a token or a ConfigMap name. The hand-over keeps stdin and file
  descriptor 3 open (Anthropic's runner reads the child's activity from it). Builders: pod shape,
  Restricted profile, flag order. Hook: the exemption and each case it must not cover (agent
  session, `minIdle` at 0, a `prewarm` reason with an account).
- **envtest.** Validation rules, including an access list with `--lock-to-account` through each
  of its three routes, in each mode. The lock kind (immutability, ID pattern). The admission policy
  with a real pod-bound token from the TokenRequest API: own lock allowed; another name, another
  pod name, a second owner and an unbound token rejected. This comes first, because the docs show
  no policy that reads `request.userInfo.extra` (section 14). Controllers: every row of
  section 4.6, and Audit mode.
- **e2e on kind.** A protected fleet and a protected pool with the stub runner extended to call
  `--exec-path` with a token its own `decode-token` accepts: refused, allowed, removed during a
  session, fleet pod replaced after exit.
- **Unchanged.** The existing on-demand tests, without edits.
- **Real environment** (manual gate before release, as for v0.4.0 and v0.5.0): fleet and pool,
  each with an account off the list, on the list, and removed during a session; then the on-demand
  test again. The two-account cases need a session from a second account.

## 11. Docs, chart and release

- `docs/authorization.md`: the scope section becomes a comparison of the three modes; new parts
  on what a refusal costs on fleets and pools and on rotating a fleet's key after removing someone;
  when to use `lockToAccount` and when a list, and that the two cannot be combined.
- `docs/hardening.md`: the dispatch row, the threat model (runner pods with a token), the
  admission policy section (`runner-locks`), RBAC scope.
- `docs/on-demand.md`, `docs/metrics.md`, `TROUBLESHOOTING.md`, `README.md`, `docs/upgrade.md`
  (a new CRD to apply; before upgrading, remove `lockToAccount` or the access list from any
  environment that sets both), examples for a protected fleet and a protected pool.
- `CHANGELOG.md`: the `--lock-to-account` rule is listed as a validation change that affects
  on-demand environments.
- Generated: CRDs and RBAC through `make manifests generate`; the chart through `make helm-chart`
  and `hack/chart-postprocess.sh`, which gains the new policy.
- Operator RBAC: `clauderunnerlocks` (read, delete, and the two verbs it grants to runner pods).
- Version 0.6.0.

Build order, so that each step can be reviewed and tested alone: the lock kind, policy and check;
then warm pools, which reuse the ClaudeRunner path; then fixed fleets, which add pod replacement.

## 12. Sources and comparison

Anthropic's docs were read as raw pages on 2026-12-01; quotes are verbatim. Page names below stand
for `https://code.claude.com/docs/en/self-hosted-environments` (overview) and the same address
with `-configuration`, `-reference`, `-deploy` and `-identity`.

| Design element | Source |
| :- | :- |
| There is no access control to rely on | "Dispatch has no per-environment access control: any member of your Anthropic organization can dispatch a session to any of its environments." (deploy, Harden your deployment) |
| The check sits at the wrapper | "The runner starts your wrapper in place of the Claude Code binary each time it starts a session, including when a session resumes or is requeued." (configuration, Wrapper scripts) |
| The person sees the reason | "when the wrapper or the child exits non-zero, the runner posts the last lines of stderr to the session ... The session's user sees those lines" (same) |
| Hand-over by `exec`, descriptors kept | "The child's stdin is the runner's control channel ... The runner also opens a pipe on file descriptor 3" (same) |
| Not at the checkout hook | It runs "in place of the runner's built-in clone and fetch", and "The `decode-token` subcommand isn't available here either" (configuration, Lifecycle hooks) |
| Anthropic's verifier, plus our claim checks | `decode-token` "verifies the signature against the JWKS endpoint, checks expiry, and prints the claims as JSON. The subcommand performs the signature and expiry checks only; it doesn't check `iss`, `aud`, or `ccr:role`." (identity) |
| The account ID is the same string everywhere | `ccr:account_id` is "The same value the spawn-runner hook's `CLAUDE_RUNNER_ACCOUNT_ID` carries and `--lock-to-account` accepts" (identity, Claims reference) |
| A user session is one whose `act.sub` starts with `user:` | "Treat a session as user-created only when `act.sub` carries the `user:` prefix" (identity) |
| One owner per runner | "The first session a runner picks up locks the runner to that session's owner" (overview, Key concepts) |
| Replace the fleet pod after the runner exits | "the runner exits as soon as its active sessions finish, without polling for more, so the orchestrator you deploy it under, such as Kubernetes, can restart it with a fresh disk, ready to serve any owner" (overview, Runner lifecycle) |
| A pre-locked runner serves one account, and the flag takes one value | "Pre-lock the runner to a specific account at startup instead of locking on first session. Accepts an email address or `user_...` ID in the environment's organization." (reference, Runner CLI flags). The runner's own help, Claude Code 2.1.332: "Lock runner to a single account at registration ... Only that account's sessions are assigned." The reference marks list-valued flags "Repeatable"; this one is not marked. A list value was not tried against Anthropic |
| Standby runners take any queued work | "the standby runner isn't bound to a session and claims queued work like a fixed-fleet runner" (configuration) |
| Pre-warm requests have no session | `prewarm`: "This is a pre-warming request, with no session yet" (configuration) |
| The operator's flag wins over an environment variable | "When both are set, the flag takes precedence." (reference) and, for the `command` hook, "If `--exec-path` is also set, the flag takes precedence and the `command` hook is ignored." (configuration) |
| No host-side way to end a session | Not found in the docs; deleting the pod is the only lever |

Kubernetes:

| Design element | Source |
| :- | :- |
| A pod's token names the pod | The TokenReview example under "Bound service account tokens" shows `authentication.kubernetes.io/pod-name` and `pod-uid` in `extra`; confirmed on kind v1.37. Such tokens "are automatically invalidated when the Pod they are mounted into is deleted" (Managing Service Accounts) |
| Short-lived projected token | `expirationSeconds` "defaults to 1 hour and must be at least 10 minutes (600 seconds)" (Projected Volumes) |
| A writer confined to its own object | The NodeRestriction plugin: kubelets "will only be allowed to modify their own Node API object, and only modify Pod API objects that are bound to their node" (Admission Controllers). The lock policy applies that idea to pods |
| Policy in CEL, no webhook to run | ValidatingAdmissionPolicy, "Stable since Kubernetes v1.30"; expressions see `object`, `oldObject` and `request` |
| Immutable spec | CRD transition rules, "Stable since Kubernetes v1.29"; already used by `ClaudeRunner` |
| A new rule and objects stored before it | Validation ratcheting: "The API server is willing to accept updates to resources that are not valid after the update, provided that each part of the resource that failed to validate was not changed by the update operation." Validation rules "are ratcheted only if they do not refer to `oldSelf`". The feature gate `CRDValidationRatcheting` is on by default from 1.30 and stable from 1.33 |
| RBAC cannot name the object on create | "You cannot restrict deletecollection or top-level create requests by resource name." (RBAC). Hence the policy |
| Read the list from the API | A mounted ConfigMap updates after "kubelet sync period + cache propagation delay" (ConfigMaps); 47 s in the spike |
| Restart back-off | "exponential backoff delay (10s, 20s, 40s, …), that is capped at 300 seconds (5 minutes)" (Pod Lifecycle) |

actions-runner-controller (ARC), GitHub's operator for self-hosted runners:

| Topic | ARC | This design |
| :- | :- | :- |
| Who may use the runners | Set on GitHub's side: "You can use runner groups to control which organizations or repositories have access to your runner scale sets." Its docs have no per-user list | Anthropic has no such control, so the check is ours |
| One unit of work per pod | "GitHub only assigns one job to a runner", and "When the runner completes its job successfully ... the Ephemeral RunnerSet deletes the runner" | The same for fleets: one account per pod, pod deleted after the runner exits |
| Runner pod's API rights | In Kubernetes mode the docs warn of "elevated privileges with the Kubernetes API server, including the ability to create pods and access secrets" | Read one ConfigMap, create one lock |
| Pod lost during work | Not documented | Measured: the session moves to another runner |

## 13. Alternatives considered

- **One pre-locked runner per listed account** (`lockToAccount`). Anthropic enforces it and nothing
  runs in the pod. It needs one idle runner per listed person, a refused person's client waits as
  before on a fleet, and whether an unmatched session reaches the spawn hook is untested. Kept as
  a possible later option for small lists, not part of this design.
- **The check asks the operator** over HTTPS instead of the Kubernetes API. Runner pods would need
  no RBAC. The operator would gain a network endpoint with its own certificates and would sit in
  the start path of every fleet session; today a fleet keeps working while the operator is down.
- **The record in a pod annotation, a Lease, or the ClaudeRunner's status.** Patching pods is too
  broad a right if the policy is missing; a Lease is a shared kind with other users; a fleet pod
  has no ClaudeRunner.
- **Keep the fleet pod and restart the runner in it.** No pod churn, but one pod then serves
  several accounts in turn, and the record of the current one would have to be writable by the
  pod, which means by session code.
- **Remove `lockToAccount` in favour of a list with one ID.** Not done; the user decided on
  2026-12-01 to keep it. Anthropic enforces the lock before a session reaches the pod, where the
  list refuses after the pod has cloned the repository; `fixed.persistentWorkspace` depends on
  it; and without the field an upgrade would restart locked fleets unlocked.
- **Verify the token in Go** instead of calling `decode-token`. It would work at the checkout
  step too, but passing sessions cannot fall through to the built-in clone from there, and it puts
  a JWT library and Anthropic's token format in the operator.

## 14. Open points

Not known, and the design does not depend on them:

- How long Anthropic keeps offering a refused session to runners.
- What a client shows while a session waits on a pod that is being replaced.

To prove first in the implementation:

- That a ValidatingAdmissionPolicy can read `request.userInfo.extra`. The docs show `request` but
  no example with `extra`. If it cannot, the reduced guarantee of section 4.3 is what ships, and
  that is brought back to the user before going on.
- The cases with two accounts on one pod, on the real environment.

Left to the reviewer, and settled as written by the user's approval on 2026-12-01:

1. The kind's name, `ClaudeRunnerLock`.
2. Recording refusals as locks (`refused: true`). It gives the operator an event and a count per
   refusal; without it, a refusal on a fleet or pool is visible only in the pod's log.
3. The 60-second hold in the check for a pod that is being replaced, against failing the session
   at once.

## 15. Refinements made while building

Each of these changes a sentence of the approved design. The sections above carry the corrected
text; this list says what changed and why, for review.

| Section | Refinement | Why |
| :- | :- | :- |
| 4.3 | A pod template that names the `default` ServiceAccount counts as naming none; its pods run as `<env>-runner` | "never given these rights" has to hold when a template names `default` explicitly |
| 4.3, 4.4 | The runner ServiceAccount, Role, RoleBinding and the check's NetworkPolicy are kept while a standby runner of the environment has not ended | Scaling a protected pool to `minIdle` 0 removed them from standby pods that were still running, so sessions of listed accounts failed there |
| 4.6 | The stop of a standby pod without the `access-check` label applies in Enforce mode only | Audit mode stops nobody |
| 4.6 | In Enforce mode, a standby pod without a lock whose `install-access-check` installed the check in Audit mode is stopped too | Audit mode starts a session whose lock could not be written (`unrecorded=true`); after a switch to Enforce that session would have kept running for an account nobody checked against the list |
| 4.6 | A runner pre-warmed before the list applied (no session, no account, not marked standby) is stopped with its own message, and reported with it in Audit mode | It was stopped with the text of a session without a user account ID, which sent the reader to the wrong cause |
| 4.6 | "The runner has exited" is decided from the runner container's times in every state; a missing time keeps the pod | The kubelet reports state with a delay; a pod that still showed an earlier back-off when its lock appeared would have been deleted in the middle of a listed person's session |
| 4.6 | On a pass that cannot read the list, an Enforce-mode fleet deletes no pod | The report of a delete needs the verdict, and the check in the pod cannot start a session without the list either |
| 4.6 | The locks of an environment whose access list was removed are deleted | Nothing reads them any more |
| 4.6, 4.8 | A runner pod that a ClaudeRunner controls is never a fleet pod: the ClaudeEnvironment controller neither deletes nor reports it, and `AccessCheckPending` does not count it | Such pods carry the fleet's selector labels. After a switch from `onDemand` to `fixed`, the environment controller deleted a finished standby pod before the ClaudeRunner controller had recorded its outcome, reported its refusal a second time, and counted it as a fleet pod without the check |
| 4.8 | `AccessRestricted` is False with reason `AccessCheckPending` until the pods have been counted on that pass | A pass that stopped early, for example on a missing Secret, reported True while pods without the check were still serving |
| 4.1 | The diagnostic line ends with `unrecorded=true` when Audit mode started a session without a lock | Section 9 asks for the missing record to show |
| 4.7 | The `--lock-to-account` rule cannot see a variable set through `podTemplate` `envFrom` | CRD validation does not read ConfigMaps or Secrets; the docs say so |
| 4.3, 7 | A ServiceAccount the pod template names keeps its other bindings, and the check mounts its token into the pod: it should hold no other Kubernetes rights | The first design counted only the Role's rights, which are the token's whole rights only for the `<env>-runner` ServiceAccount the operator creates |
| 4.3 | The policy `runner-locks` also rejects a lock that carries finalizers; decided by the project owner on 2026-12-02 after the whole-branch review | Such a lock is never removed: the pod's token can only create and read locks, garbage collection waits for the finalizer, and a delete by the operator only marks it; session code that reaches the token before the check has written the pod's lock could so leave a lock that outlives its pod |
| 4.1, 4.2, 4.6, 7 | One runner life per lock: the check holds a session whose runner was started after the stored lock's `checkedAt` (from `/proc/1/stat` and `btime`, in whole seconds), in both modes; when that start cannot be read, Enforce does not start the session and Audit does | A session of the same account that reached a fleet runner the kubelet had restarted started, and the operator's delete then interrupted it; it also ran in a pod an earlier session had used |
| 4.6 | A fleet pod whose runner has exited is deleted only once the restarted runner container is running and ready, or waiting; while it is terminated, or running and not ready, nothing is done and the readiness change reconciles the environment again | Measured on 2026-12-02: the runner installs its SIGTERM handler when it registers, 0.55 to 0.69 seconds after the container starts, and the kernel drops a signal sent to a first process without a handler. The delete that followed the exit at once reached the restarted runner before that, so the runner stayed registered for the pod's termination grace period, took a queued session, and the session failed and waited five minutes or more for Anthropic's retry. The readiness probe on `/healthz` answers from the same moment as the handler |
| 4.6 | The readiness wait was run against a real environment on 2026-12-02, with Anthropic's runner on kind, a one-pod protected fleet in Enforce mode and three sessions queued | All three sessions were served; none failed and none showed `this runner is being replaced`. Each time the restarted runner took the next waiting session about half a second after it registered, the check held it, the operator deleted the pod 10 to 11 seconds after the runner had restarted, and the runner handed the session back within half a second of the stop signal. The fresh pod's runner took the session 3 to 4 seconds after the hand-back, and the session started about 21 seconds after the previous runner had exited. In one of the starts the runner needed 1.7 seconds before it could act on a stop signal, against about 0.5 seconds in the others |
| 4.6 | The readiness wait was run again against a real environment on 2026-12-02 with the faster readiness probe on protected fleet pods (first probe one second after the runner container starts, then every two seconds), with the same setup | All three sessions were served; none failed and none showed `this runner is being replaced`. Each time the kubelet restarted the runner after its session, the restarted runner took the next waiting session about half a second after it registered, and the operator deleted the pod 2 to 4 seconds after the runner had restarted. The runner acted on the stop signal each time and handed the session back; where the logs show it, the hand-back came before the session's repository was cloned, so the check had not started for that session in the old pod. The fresh pod's runner took the session about one second after the hand-back, and each session started 10 to 12 seconds after the previous runner had exited, against about 21 seconds in the earlier run. In one of the starts the runner needed about 1.8 seconds before it could act on a stop signal, against about half a second in the others; the delete, which waits for the readiness probe, came after that, and the signal was acted on |
| 4.1 | A session of another account than the lock's, in the runner life that wrote the lock, fails at once with `Access check failed: this runner is busy with another person's session; your session is retried on another runner` (diagnostic result `runner_busy`), in both modes; it is held only when the runner was restarted since the lock or its start cannot be read | With `runner.capacity` above 1 the operator deletes nothing while the lock's account is served, so the held session waited the full 60 seconds and then failed with a line that said the runner was being replaced, which it was not |
| 4.1, 4.2 | The lock records the runner that wrote it, `runnerStartTicks` (field 22 of `/proc/1/stat`), and the check compares it with its own runner's; equal is the same runner life. Comparing the start time with `checkedAt` in whole seconds remains for a lock or a check without the value, which includes a cluster whose lock CRD predates the field. The operator's `runnerGone` also counts a running runner as gone when its previous run ended at or after the lock's `checkedAt`, so the check and the operator agree on a restart within the lock's second | A runner restarted within the second in which the lock was written counted as the same life, for the check and the operator alike: the pod was not replaced and went on serving, a session of the lock's account started in it, and one of another account got the busy line. The comparison also rested on the node's clock and boot time, which a clock step can move across the lock's second |
| 4.1, 4.6 | With different ticks, the check also reads its runner's start time; when it is more than a second before the lock's `checkedAt`, the node's clock was set back since the lock was written, and the check answers as the times alone would: a session of the lock's account starts, another account gets the busy line. A start that cannot be read, or one at most a second before the lock, is still held | The operator decides from the container's times on the node's clock; after a clock set back it never saw the restart, so every session held there failed after 60 seconds until the clock passed `checkedAt`. Before the ticks, check and operator read the same clock and the pod went on serving the lock's account |
