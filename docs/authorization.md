# Access lists

Anthropic does not restrict who may use a self-hosted environment: "any member of your Anthropic
organization can dispatch a session to any of its environments"
([Harden your deployment](https://code.claude.com/docs/en/self-hosted-environments-deploy#harden-your-deployment)).
An environment that runs on a production cluster is therefore open to every member of the organization.

`spec.authorization` adds the missing check on the cluster side. It names a ConfigMap that lists the
Anthropic account IDs allowed to use the environment. A session created by anyone else does not run, and a
running session is stopped when its creator is taken off the list.

Access lists work in every mode: on-demand environments, warm pools (`onDemand.orchestrator.minIdle` above
0) and fixed fleets. Where the check runs, and what a refusal costs, differs between them; see
[The three modes](#the-three-modes).

The creator is the account Anthropic names on the spawn request, which its hook contract describes as the
"tagged ID of the account that enqueued the session". In a runner pod that runs the
[access check](#fixed-fleets-and-warm-pools-the-access-check), it is the `ccr:account_id` claim of the
session's token, which Anthropic describes as "the same value the spawn-runner hook's
`CLAUDE_RUNNER_ACCOUNT_ID` carries".

The check decides what the cluster runs. It does not hide the environment in claude.ai or stop a member
from selecting it: that part belongs to Anthropic.

## Set it up

1. Create the list, one account ID per line:

   ```yaml
   apiVersion: v1
   kind: ConfigMap
   metadata:
     name: prod-access
     namespace: claude-prod
   data:
     accounts: |
       # text after a # is a comment
       user_01EXAMPLE0000000000000001   # platform lead
       user_01EXAMPLE0000000000000002   # on-call engineer
   ```

2. Point the environment at it:

   ```yaml
   apiVersion: claude.cloudeng.ps/v1alpha1
   kind: ClaudeEnvironment
   metadata:
     name: prod
     namespace: claude-prod
   spec:
     authorization:
       mode: Enforce            # the default; Audit reports and refuses nobody
       allowedAccountsFrom:
         configMapKeyRef: {name: prod-access, key: accounts}
     onDemand: {}             # or a warm pool, or fixed: {replicas: 3}
     # environmentSecretRef, runner ... as before
   ```

   [`examples/fixed-fleet-access-list.yaml`](../examples/fixed-fleet-access-list.yaml) and
   [`examples/warm-pool-access-list.yaml`](../examples/warm-pool-access-list.yaml) show a protected fixed
   fleet and a protected warm pool.

3. Check that it is in force:

       kubectl -n claude-prod get cenv prod \
         -o jsonpath='{.status.conditions[?(@.type=="AccessRestricted")]}{"\n"}'

   `status: "True"`, reason `AccessListEnforced` and the message `2 accounts allowed by ConfigMap
   "prod-access" key "accounts"` mean the list is read and enforced. On a fixed fleet the message ends with
   `; the check runs in the runner pods`, on a warm pool with `; the check runs in standby runner pods`.
   When the operator has no hook image of its own (`--hook-image`), both end with `; no new pod starts with
   the check until the operator's hook image is set`: the check is installed from that image, so a fixed
   fleet does not run and a warm pool starts no new standby pod, while standby pods already running keep
   their check.
   In Enforce mode, while a fixed fleet rolls out the check, the condition is `False` with reason
   `AccessCheckPending` and the message `<n> of <total> runner pods do not run the access check yet`; those
   pods still serve every account. In Audit mode it stays `AccessListAudited`. On a warm pool, a runner that
   was pre-warmed before the list applied does not run the check either: in Enforce mode it is stopped, as
   `Failed` with reason `Unauthorized` and a message that says so, and replaced by a standby runner that
   runs the check.

Without `spec.authorization` nothing changes: every member of the organization can use the environment.

### Finding account IDs

The list holds account IDs, the tagged `user_...` values Anthropic sends with every spawn request. Email
addresses are not accepted: Anthropic's documentation says the email can be missing and tells integrators
to key on the account ID, an address can be reassigned to another person, and the operator never stores or
logs an email. To collect the IDs of the people who use an environment today:

- Start in `mode: Audit`, let people work, then read the runners:

      kubectl -n claude-prod get crun -o wide      # the ACCOUNT column
      kubectl -n claude-prod get events --field-selector reason=UnauthorizedAudit

- Or read the orchestrator's log, which records the account ID of every request, with or without an access
  list:

      kubectl -n claude-prod logs deploy/prod-orchestrator -c orchestrator | grep accountID

- On a fixed fleet or a warm pool, read the locks the runner pods write (in Audit mode too):

      kubectl -n claude-prod get crlock      # the ACCOUNT column

- The refusal message (below) carries the account ID of the person who was refused.

## Rules

| Case | `Enforce` | `Audit` |
| :- | :- | :- |
| The creator's account ID is on the list | Runs | Runs |
| The creator's account ID is not on the list | Refused; a running session is stopped | Runs, and is reported |
| The session has no user account ID (a Claude Tag channel session, for example) | Refused | Runs, and is reported |
| The ConfigMap or the key does not exist | Every session is refused and running sessions are stopped; the environment is `Degraded` with `AccessListMissing` | Runs; the environment is `Degraded` with `AccessListMissing` |
| A line is not an account ID (an email address, a typo) | The line is ignored; the environment is `Degraded` with `AccessListInvalid` and the line numbers | The same |
| The list is empty | Nobody is allowed | Runs, and is reported |

A line that is not an account ID neither widens access nor locks out the other accounts. Its text is never
copied into a status, an event or a log, because a mistyped entry is often an email address.

## The three modes

| | On-demand (`minIdle` 0) | Warm pool (`minIdle` above 0) | Fixed fleet |
| :- | :- | :- | :- |
| Where the decision is made | In the spawn-runner hook, before anything is created | In the standby runner pod, by the [access check](#fixed-fleets-and-warm-pools-the-access-check), before Claude starts. A session that reaches the hook because no standby runner was idle is checked by the hook, as on-demand | In every runner pod, by the access check, before Claude starts |
| What exists before a refusal | Nothing (`AtSpawn`), or a refusal pod that clones nothing (`InSession`) | A standby pod, which has cloned the session's repository | A runner pod, which has cloned the session's repository |
| What the person sees | `AtSpawn`: nothing, their client keeps waiting. `InSession`: their client stops and shows the reason | Their client stops and shows the reason. A session that reaches the hook because no standby runner was idle is handled as on-demand: with `AtSpawn` the client keeps waiting | Their client stops and shows the reason |
| Can Anthropic's retries be cut off | Yes: the hook ends them with exit code 2 | No: a standby runner takes queued work without asking | No: a runner takes queued work without asking |
| Stopping a session when its account is removed | The ClaudeRunner controller deletes the pod | The ClaudeRunner controller ends the standby runner and deletes its pod | The ClaudeEnvironment controller deletes the pod |
| Runner pods hold a Kubernetes API token | No | Standby pods: yes, with the rights below | Yes, with the rights below |
| `authorization.refusal` | Applies | Applies to the sessions that reach the hook only | No effect |

On-demand mode is the strongest of the three: nothing runs for a refused account and its retries end. On a
fleet or a pool the check refuses after a pod has taken the session; [Limits](#limits) lists what that
costs.

## Where the check runs on an on-demand environment

The same function runs in two places, and both read the ConfigMap from the API server at that moment, never
from a cache:

1. **The spawn-runner hook**, when Anthropic asks the orchestrator for a runner. A refused creator ends the
   hook with exit code 2 before anything is created: no Secret, no ClaudeRunner, no pod. Exit code 2 tells
   Anthropic not to retry. A session that is resumed asks for a new runner, so it passes through the hook
   again. With `refusal: InSession` the hook creates a refusal runner instead; see
   [What a refused session looks like](#what-a-refused-session-looks-like).
2. **The ClaudeRunner controller**, before it creates the pod and on every later pass of a runner whose pod
   is still alive. It is the component that starts pods, so no ClaudeRunner gets a pod without passing the
   check. A refused runner ends as `Failed` with reason `Unauthorized`, and its pod is deleted.

This is enough for on-demand environments because a work order is bound to one session and the runner pod
serves that session only.

A list that cannot be read is never treated as an answer. If the API server does not return the ConfigMap
for any reason other than "it does not exist", the hook ends with the retryable exit code 1 and Anthropic
asks again, and the controller retries without stopping anyone. This also covers the moment after you add
`spec.authorization` or rename the list, when the orchestrator's Role has not been updated yet. Before the
controller stops a runner it reads the ClaudeEnvironment from the API server as well, so a session is not
stopped over a list the environment no longer names.

## Fixed fleets and warm pools: the access check

A fixed fleet has no spawn request, and a standby runner of a warm pool is started before any session exists
and takes whatever session is queued next. Neither tells the operator whose session it is before a runner
has taken it. So the check runs in the runner pod, in the runner pods of a protected fixed fleet and in the
standby runner pods of a protected warm pool.

The check is tested on envtest and on kind with a stand-in runner, and it was run against a real Anthropic
environment on 2026-12-02: a fixed fleet and a warm pool, each with an account off the list, on the list and
removed during its session, with `runner.networkPolicy` enabled, under a cluster-wide install and under the
chart's `rbac.namespaced=true`. What that run showed:

- Anthropic's runner is the first process of its container, and it exits by itself when the sessions of its
  account are over (`account workload drained`). That exit is what lets the operator replace a fleet pod.
- A refused session failed with the `Access denied: ...` line as its reason, and the operator replaced the
  fleet pod 16 seconds later. On a warm pool the standby runner ended `Failed` with reason `Unauthorized`.
- Taking an account off the list marked the pod of its running session for deletion within the same second,
  and the pod was gone four seconds later, on a fleet and on a pool. The next runner refused Anthropic's
  retry of that session.
- A session that waited in the queue while a fleet pod was being replaced was taken by the restarted
  runner, failed, and was retried by Anthropic five minutes or more later. The operator has since been
  changed to wait for the restarted runner to be ready before it deletes the pod; see the first entry
  under [Limits](#limits).

On 2026-12-03 the fixed-fleet cases were run again with the 0.7.0 operator and two accounts of one
organization, on a one-pod fleet in Enforce mode. The sessions had no repository. What that run showed:

- The account that was not on the list was refused at each of Anthropic's attempts: four in three minutes,
  after waits of about 25, 45 and 90 seconds. Each refusal carried the `Access denied: ...` line, and the
  operator replaced the pod about 20 seconds later with a Warning event `Unauthorized`. On claude.ai the
  person saw the line and a notice that the session was waiting to try again.
- After the account was added to the list, that person's next session started and Claude answered.
- With that change, and with the runner's readiness probe on these pods starting one second after the
  runner and running every two seconds, a one-pod fleet in Enforce mode served three sessions queued behind
  each other, and none failed or showed `this runner is being replaced`. Each time, the kubelet restarted
  the runner after its session, and the restarted runner took the next waiting session about half a second
  after it registered. The operator deleted the pod 2 to 4 seconds after the runner had restarted; the
  runner acted on the stop signal and handed the session back (where the logs show it, before the session's
  repository was cloned), and a fresh pod's runner took the session about one second later. Each waiting
  person's session started 10 to 12 seconds after the previous person's runner had exited; before the
  probe was made faster, the same run gave about 21 seconds. In one start the runner needed about 1.8
  seconds before it could act on a stop signal; the operator's delete, which waits for the readiness probe,
  still came after that.

How a session goes:

1. A runner takes the session and clones its repository. This is Anthropic's runner; nothing of the
   operator's runs before this point.
2. The runner starts the operator's **access check** in place of Claude: the operator passes it to the
   runner as `--exec-path`.
3. The check verifies the session's token with Anthropic's verifier (`claude self-hosted-runner
   decode-token`, which checks the signature and expiry), then checks the claims the verifier leaves out:
   `iss` is `ccr`, `ccr:role` is `session_worker`, `act.sub` starts with `user:` (or `agent:` with no
   account ID, an agent session), and `ccr:account_id` is a `user_...` ID equal to `act.sub` without
   `user:`. The token's `aud` is not checked.
4. It reads the list from the API server and applies the [rules](#rules) the hook applies.
5. It writes the pod's **lock**, a ClaudeRunnerLock that records which account the pod serves, for an
   allowed and for a refused session alike.
6. Allowed, or Audit mode: it hands over to Claude, through `runner.wrapperScript` when the environment has
   one. Refused: it prints one line and fails the session, and the person's client shows that line.

The check gives itself 30 seconds for steps 3 to 5. It reads the list on every session start, so an edit to
the list applies to the next session without restarting anything.

Two rules hold on every pod that runs the check:

- **A pod runs Claude only for the account in its lock, never after it has refused a session, and only in
  the runner that wrote the lock.** A second session of the same account in that runner starts (with
  `runner.capacity` above 1, for example). A session of another account is never started: while the
  runner that wrote the lock still runs, it fails at once with `this runner is busy with another person's
  session`, and Anthropic retries it on another runner; when it reaches a runner started after the lock was
  written, or the check cannot tell which runner wrote the lock, it waits, as any session there does, for
  the pod to be replaced. The lock records when the runner that wrote it started: the start of the
  container's first process, in clock ticks since the node booted (`runnerStartTicks`, from `/proc`). The
  check reads the same value for its own runner and takes equal values for the same runner: within one boot
  of the node, two runners never share the value, also when both started within one second. The count starts
  again when the node reboots; if the pod survives a short reboot, a restarted runner's value can, rarely,
  equal the stored one, and a session of the lock's account then starts and is interrupted when the operator
  replaces the pod. A lock without the value (the check that wrote it could not read it, or the cluster's
  lock CRD is older than the field), or a check that cannot read its own, falls back to comparing the start
  time of the container's first process with the lock's `checkedAt`, in whole seconds; a runner restarted
  within the second in which the lock was written then counts as the one that wrote it, so a session of the
  lock's account starts there and is interrupted when the operator replaces the pod.
- **A fixed-fleet pod serves one account for its whole life.** After its runner has served or refused a
  session it exits. The kubelet restarts the runner in the same pod. These pods probe the runner's
  readiness one second after it starts and every two seconds after that, and the operator deletes the pod
  once that probe has passed, so that the runner acts on the stop signal, or at once when the kubelet holds
  the runner back instead of restarting it; the Deployment starts a fresh one.
  A session the restarted runner takes in the meantime, even one of the same, listed account, is handed
  back when the pod is deleted; if the check has already started for it, the check holds it until then.
  Claude is not started for it in that pod, except in the rare cases the first rule, the end of this one
  and the `shareProcessNamespace` entry under [Limits](#limits) describe, and another runner starts it with
  no failure shown. That session is delayed; see
  [Limits](#limits). The operator decides that the runner has exited from the runner container's start and
  exit times, on the node's clock in whole seconds, against the lock's `checkedAt`: a runner that is running
  counts as exited when it started after `checkedAt`, or when its previous run ended at or after
  `checkedAt`, which also covers a restart within the second in which the lock was written. A runner that
  fails before any lock exists has served nobody and is left to the kubelet's restart back-off, as without
  a list. The operator's decision can be wrong in two cases. If the lock was written in the very second in
  which the runner's previous run ended, the pod is replaced while a session runs; the runner has to
  register, take a session and clone its repository before the check writes the lock, so in practice this
  cannot happen. If the node's clock was set back after the lock was written, the operator does not see the
  restart. The check notices that the clock went back (its runner's start time is more than a second before
  the lock's `checkedAt`) and lets the pod go on serving the lock's account, as in 0.6.0: a
  session of that account starts, one of another account gets the busy-runner answer. Only when the
  restarted runner's start, by the set-back clock, falls in the second before the lock's `checkedAt` or in
  that second itself is a session held; it fails after 60 seconds, and the next restart falls outside that
  window.

When a lock's account is taken off the list, the operator stops the session: on a fixed fleet it deletes the
pod; on a warm pool it ends the standby runner as `Failed` with reason `Unauthorized` and deletes its pod.
Anthropic hands the session to another runner, whose check refuses it with the reason. How long the deleted
pod can keep running is under [Removing access](#removing-access).
In Enforce mode, if the session ends before the operator sees the change, a standby runner whose pod has
finished ends with its pod's outcome, `Succeeded` after a session that ended normally or `Failed` if the
pod failed, with no event, as in on-demand mode. A fixed fleet still reports that pod with an
`Unauthorized` event on the environment when it replaces it. In Audit mode nothing is stopped; once the
pod has finished, a standby runner whose account the list refuses gets an `UnauthorizedAudit` event, and a
fixed fleet reports the replaced pod with an `UnauthorizedAudit` event on the environment.

### What the check prints

The person sees the check's last line under the failed session. "Access denied" is used only for a verdict:

| Situation | `Enforce` | `Audit` | Line |
| :- | :- | :- | :- |
| Account on the list | Starts | Starts | none |
| Account not on the list | Refused | Starts | `Access denied: account user_... is not on this self-hosted environment's access list; ask the environment's administrators to add this account ID` |
| No user account (an agent session) | Refused | Starts | `Access denied: this session has no user account ID, and this self-hosted environment serves only the accounts on its access list` |
| The ConfigMap or the key does not exist | Refused | Starts | `Access denied: this self-hosted environment's access list is unavailable, so every session is refused; ask the environment's administrators` |
| The token could not be verified, or a claim is wrong | Not started | Not started | `Access check failed: this session's identity could not be verified on this self-hosted environment` |
| The list could not be read, or the lock could not be read or written | Not started | Starts | `Access check failed: this self-hosted environment could not check its access list just now; try again` |
| The pod's lock records a refusal, or was written by an earlier runner in this pod, or names another account and the check cannot tell which runner wrote it | Held, then not started | The same | `Access check failed: this runner is being replaced; the session is retried on another runner` |
| The pod's lock names another account, and the runner that wrote it is still running | Not started | Not started | `Access check failed: this runner is busy with another person's session; your session is retried on another runner` |
| The pod has a lock of the same account from an earlier session and the check cannot tell which runner wrote it | Not started | Starts | `Access check failed: this self-hosted environment could not check its access list just now; try again` |

In the `being_replaced` row the check waits up to 60 seconds for the pod to be deleted, without starting
Claude. If the pod goes, the runner hands the session back and Anthropic gives it to another runner with no
failure shown; if it is still there, the session fails with that line. When the session reached a runner the
kubelet restarted after the lock was written, also within the same second, the operator deletes the pod once
that runner is ready, so the pod is gone within those 60 seconds unless the operator is not running, or
cannot delete the pod, for that long. A session of another account that reaches a runner still serving its
lock's account (with `runner.capacity` above 1) is not held: it fails at once with its own line, the
`runner_busy` row, unless the check cannot tell which runner wrote the lock; then it is held, as the table
says. The check cannot tell when the lock is from an earlier second than the check's own, the lock or the
check lacks the runner's start in clock ticks, and the start time of the container's first process cannot be
read either. The check never prints the token, an email address or the name of the list's ConfigMap.

It also writes one line per decision to the runner container's log, with the session ID, the first eight
hex digits of the SHA-256 of the account ID, and the result (`allowed`, `audit`, `refused`,
`identity_failed`, `check_failed`, `being_replaced`, `runner_busy` or `start_failed`). The line ends with
`unrecorded=true` when Audit mode started a session without a lock. A second line for the same session, with `start_failed` and the operating
system's error text (`error="no such file or directory"`), means the check let the session start but Claude,
or the wrapper script, could not be started, and the session failed:

    kubectl -n claude-prod logs <pod> -c runner | grep access-check

### The lock

    kubectl -n claude-prod get crlock

    NAME                                   POD                          ACCOUNT                       REFUSED   AGE
    00000000-0000-4000-8000-000000000001   prod-runner-5d8c7b9f4-abcde  user_01EXAMPLE0000000000000001  false     4m

A runner pod writes one lock, named after its own UID, before Claude starts. It never changes, and it is
deleted with the pod. People never create a lock. The operator removes a lock that matches no live runner
pod by name and UID, and every lock of an environment whose access list was removed. `REFUSED` is `true` when
the pod turned a session away: that is how the operator learns of a refusal on a fleet or a pool.

### What these runner pods get

Only the pods that run the check change. On-demand pods, and the pods a warm pool starts for sessions that
reach the hook, stay as they are.

- **An init container, `install-access-check`**, which copies the check from the operator's image
  (`--hook-image`) into a volume the runner mounts read-only. Its resources default to requests of 10m CPU
  and 16Mi memory and limits of 50m and 32Mi, which a namespace `LimitRange` with higher minimums rejects.
  A fixed fleet replaces them with `fixed.accessCheckInstaller.resources` (the whole block replaces the
  defaults); setting or changing it replaces the fleet's pods, as any change to the pod template does. A
  warm pool uses `onDemand.orchestrator.hookInstaller.resources`, and its standby pods also get the
  orchestrator's image pull secrets, to pull the operator's image.

  ```yaml
  spec:
    fixed:
      accessCheckInstaller:
        resources:
          requests: {cpu: 100m, memory: 64Mi}
          limits: {cpu: 200m, memory: 128Mi}
  ```
- **A Kubernetes API token**, in a projected volume: bound to the pod, valid for 600 seconds and rotated by
  the kubelet, with the cluster CA and the pod's name and UID. It is mounted whatever
  `automountServiceAccountToken` says, which stays as the environment sets it for the default mount.
- **The ServiceAccount `<env>-runner`**, which the operator creates, unless `podTemplate.serviceAccountName`
  names another; it sets `automountServiceAccountToken: false`, so another pod that names it gets no token
  unless that pod asks for one. A template that names `default` counts as naming none. Image pull secrets or
  workload-identity annotations attached to the namespace's `default` ServiceAccount therefore no longer
  apply to these pods: set `podTemplate.imagePullSecrets`, or name a ServiceAccount of your own, which the
  operator then binds the Role to without creating one. A ServiceAccount you name keeps every other right
  bound to it, and the check mounts its token into the pod, where session code can read it: give it no
  other Kubernetes rights.
- **The Role `<env>-runner`**, bound to that ServiceAccount: `get` on the one ConfigMap that holds the list,
  by name, and `create` and `get` on `clauderunnerlocks`. With the operator's `<env>-runner` ServiceAccount
  the token can do nothing else. Session code in the pod can read the token, so it can read the list too
  (the account IDs on it, which are never email addresses) and a lock whose name, a pod's UID, it knows.
- **The NetworkPolicy `<env>-egress-apiserver-check`**, with `runner.networkPolicy.enabled`, which lets
  these pods reach the API server. It is built from the API server's addresses, like the orchestrator's
  policy: with the chart's `rbac.namespaced=true`, set `networkPolicy.apiServerEndpoints` (see
  [hardening](hardening.md#namespaced-install)). Without the policy the check cannot reach the API server
  and does not start sessions.
- **The label `claude.cloudeng.ps/access-check=true`.**

The ServiceAccount, Role, RoleBinding and NetworkPolicy exist while the environment has an access list and
either runs the check or still has a standby runner that has not ended.

Changing the mode, the list's ConfigMap name or key, or `runner.wrapperScript` rolls a fixed fleet. Editing
the list's content does not.

A protected fixed fleet does not run without the operator's image: without `--hook-image` the environment is
`FleetAvailable=False` and `Degraded` with reason `HookImageUnset`, and an existing runner Deployment is
deleted. A fleet without the check would serve everyone.

## What a refused session looks like

`spec.authorization.refusal` chooses between two ways of turning a session away. Who is refused is the
same in both; what differs is what the person sees and what the cluster runs to show it.

### `AtSpawn`, the default: refused before anything exists

The spawn-runner hook refuses the request, and nothing is created in the cluster.

The session shows **Failed** in the environment's **Activity** tab on the admin page. Anthropic keeps the
reason as the session's spawn error, taken from the last 512 characters the hook wrote to its standard
error. The hook writes one of these lines:

    error: account user_01ABC... is not on this self-hosted environment's access list; ask the environment's administrators to add this account ID
    error: this session has no user account ID, and this self-hosted environment serves only the accounts on its access list
    error: this self-hosted environment's access list is unavailable, so every session is refused; ask the environment's administrators

These three lines name the account ID, so it can be added to the list, and nothing about the cluster.

The person's own client is not told. In a test with Claude Desktop, a session refused this way kept
waiting, for the first message and for a follow-up message alike. Use this mode when nothing at all may
start for an account that is not on the list, and tell people where to ask for access some other way, for
example with a status message on the environment (Cloud environments page in the admin settings).

A refused session stays blocked until its user sends it a new message or an Owner selects **Retry** in the
Activity tab. Either one sends a new spawn request, which is checked again. The block is per session:
refusals do not slow down or pause the environment for the accounts on the list. Two of the orchestrator's
own metrics count them, `queue_circuit_broken_sessions` and `sessions_given_up_total{cause="hook_declined"}`,
so an alert on blocked sessions also fires for refusals.

### `InSession`: the person's client stops and shows the reason

```yaml
spec:
  authorization:
    refusal: InSession
    allowedAccountsFrom:
      configMapKeyRef: {name: prod-access, key: accounts}
```

Anthropic shows a person an error only when a runner fails their session; a refusal in the hook never
reaches the client. So in this mode the operator answers a refused account with a **refusal pod**: a runner
that picks the session up, reports the reason, and fails it.

1. The hook creates a ClaudeRunner marked `spec.refused: true` instead of refusing.
2. The controller starts the refusal pod. It is your runner pod with the operator's own binary in the two
   places the runner calls before Claude: as the `checkout` hook and as the wrapper. An init container
   copies the binary from the operator image.
3. The runner picks up the session. The checkout step reports `Access denied: account user_... is not on
   this self-hosted environment's access list; ...` and fails, before any repository is cloned. For a
   session without a repository the wrapper does the same. Claude never starts.
4. The runner reports the failed session and exits. Anthropic then asks for another runner on its own; the
   hook refuses that request as in `AtSpawn`, so there is one pod for one attempt and no loop.

Checked against a real environment:

- A new session from an account that is not on the list was picked up by the refusal pod and failed at the
  checkout step two seconds later, with the `Access denied: ...` line as the reason. Anthropic's retry
  arrived about twenty seconds after that and was refused in the hook, and nothing followed.
- A running session whose account was taken off the list was stopped, Anthropic asked for a new runner, and
  a refusal pod answered it the same way.
- In Claude Desktop, a session refused by the wrapper stopped within seconds as **Failed** ("Failed after 1
  attempt") and showed the `Access denied: ...` line under its details. The headline and the surrounding
  wording are Anthropic's; only that line is the operator's.

A follow-up message in the same session gets a refusal pod again.

What a refusal pod is:

| Same as a runner pod of the environment | Different |
| :- | :- |
| The runner image, env, volumes, init containers and sidecars, ServiceAccount, resources, node selection and image pull settings. The runner may need any of them to reach Anthropic (proxy settings, CA bundles, a proxy sidecar), and none of them is under the session creator's control | Claude never starts: the operator's binary is the checkout hook and the wrapper |
| | `runner.wrapperScript`, `runner.lifecycleHooks` and `runner.hostConfig` are not mounted, and the git transport settings are dropped, since nothing is cloned |
| | One more init container, `install-refusal`, from the operator image, pulled with the runner's and the orchestrator's image pull secrets |
| | A deadline: the time a runner pod is given to start (`onDemand.orchestrator.expectedSpawnSeconds`) plus three minutes |

No code that the session's creator controls runs in it. Its ClaudeRunner ends as `Failed` with reason
`Unauthorized` once the pod has finished, and the pod is kept until the runner's TTL like any finished
runner. It carries the label `claude.cloudeng.ps/refusal=true`. If the pod never gets to report (it cannot
be scheduled, an image cannot be pulled, it is evicted), the runner ends as `SpawnTimeout` or `PodLost`, or
as `Unauthorized` with a note that the pod failed; the person's client then keeps waiting as with
`AtSpawn`, and Anthropic's follow-up request is refused in the hook.

What it costs, and the bounds on it:

- **One short-lived pod for each attempt** by an account that is not on the list: each new session and each
  new message. It requests the resources of a runner pod for the seconds it lives, and runs the
  environment's init containers first. In the test the refusal came two seconds after the runner picked
  the session up, and the runner had deregistered about twenty seconds later.
- **About five refusal pods at a time for an environment.** When five refusal runners have not finished,
  the hook refuses as in `AtSpawn` until one does. The bound is soft, like `onDemand.maxConcurrentRunners`:
  hook runs that arrive together can overshoot it by a few. Refusal runners are outside
  `maxConcurrentRunners`, so they never take one of its slots from an allowed session and never wait for
  one. A namespace ResourceQuota does count them: size it for five more runner pods, or stay with `AtSpawn`.
- **Only requests a person caused get a pod**: a new session, a new message, and the loss of a runner,
  which is how a session ends when its account is taken off the list. The loss of a refusal pod itself is
  not answered with another. Anthropic's automatic retries, a request without a reason (an older Claude
  Code that does not pass `CLAUDE_RUNNER_SPAWN_REASON`) and any reason the operator does not know are
  refused in the hook.

In Audit mode nobody is refused, so the setting has no effect there.

### On a fixed fleet or a warm pool

The access check refuses in the session, so the person's client stops and shows the `Access denied: ...`
line. On a warm pool this holds for sessions a standby runner takes; a session that reaches the hook is
refused as on an on-demand environment. `authorization.refusal` has no effect on a fixed fleet, which has no spawn hook; the API server
fills in its default, so the field cannot be rejected there. On a warm pool it applies only to the sessions
that reach the hook because no standby runner was idle.

| Case | What happens |
| :- | :- |
| Not on the list, new session or message | The client stops and shows the `Access denied: ...` line. In the spike for this feature, where a script stood in for the check, Claude Desktop showed "Claude Code stopped or couldn't start in this self-hosted environment" with the line under "View details". On claude.ai, in the run with a second account, the person saw the line and a notice that the session was waiting to try again |
| After that | Anthropic keeps offering the session to further runners, with growing waits. Each attempt is refused the same way and takes a runner for a while; see [Limits](#limits) |
| Removed from the list during a session | The session is interrupted when the pod is deleted, then fails with the `Access denied: ...` line on the next runner |
| On the list | No difference, apart from the check's time at each start: one call to Anthropic's key endpoint and two or three to the Kubernetes API |

The refusal is recorded in the pod's lock. On a warm pool the standby runner ends as `Failed` with reason
`Unauthorized` once its pod has finished, and the pod is kept until the runner's TTL. On a fixed fleet the
operator replaces the pod once its runner has exited, with a Warning event `Unauthorized` on the
ClaudeEnvironment.

## Removing access

Edit the ConfigMap in place and remove the line. The change applies at once:

- a new or resumed session from that account is refused;
- a session of that account that is running is stopped: the controller marks its ClaudeRunner `Failed` with
  reason `Unauthorized` and deletes the pod. Work the session had not pushed is lost with the pod. The
  runner drains and deregisters, and Anthropic asks for a new runner for the session. With `AtSpawn` the
  hook refuses that request; with `refusal: InSession` a refusal pod answers it, so the person's client
  shows why the session ended. In a test against a real environment the runner was marked `Unauthorized`
  within a second of the edit and its pod was gone three seconds later.

On a fixed fleet or a warm pool the operator finds the session from the pod's lock: it deletes the fleet pod,
or ends the standby runner as `Failed` with reason `Unauthorized` and deletes its pod. The runner that
Anthropic hands the session to next refuses it with the `Access denied: ...` line.

**How long stopping a session can take.** The operator stops a session by deleting its pod, and the pod
then has its whole termination grace period: the runner's drain budget, which the environment shows in
`status.computedDrainBudgetSeconds`, or `runner.terminationGracePeriodSeconds` when that is set. With the
default settings the budget is 80 seconds, but the runner stops Claude at once: in the run against a real
environment on 2026-12-02 the pod was gone four seconds after the account was removed.
`runner.settings.drainWaitSeconds` and `runner.settings.deferShutdownMaxMinutes` set the runner's
`--drain-wait-sec` and `--defer-shutdown-max-min` flags, and the operator adds them to the budget:
`drainWaitSeconds` as it is, `deferShutdownMaxMinutes` as minutes plus at least 75 seconds. With either of
them set, a removed person's session can go on for up to the budget after the removal. On-demand runners
are stopped the same way, and have been since access lists were added in 0.4.0.

**Rotate a fixed fleet's environment key after removing someone.** Every runner pod of a fixed fleet holds the
environment key (`SecretOnRunners=True`), so any session that ran there could have copied it and could run a
runner of its own elsewhere. Taking the account off the list does not undo that. Create a new key from the
environment's Configuration tab in claude.ai, update the Secret, and revoke the old key once the pods have
rolled. A warm pool does not need this: its pods hold a single-use work order, not the key.

Deleting the ConfigMap refuses everyone and stops every running session of the environment. Change the list
by editing it, not by deleting and recreating it (`kubectl replace --force` does the latter).

Switching `mode` from `Audit` to `Enforce` applies the list to the sessions that are running at that moment
too. On a warm pool, a standby pod that still runs the check in Audit mode and has recorded no session is
stopped and replaced at the switch: it is either idle or serves a session that Audit mode started without a
record. A session that is being started on such a pod at that very moment can be interrupted once; it is
retried on a new runner.

## Rolling it out with Audit mode

`mode: Audit` refuses nobody. It reports each session that `Enforce` would refuse:

- the hook's log line carries `"authorization":"audit_denied"`;
- the ClaudeRunner gets a Warning event `UnauthorizedAudit` with the account ID;
- the environment's `AccessRestricted` condition is `False` with reason `AccessListAudited`.

On a fixed fleet or a warm pool the lock is the only record until the pod is done: `UnauthorizedAudit` is
reported when a standby pod finishes (on its ClaudeRunner) or when a fleet pod is replaced (on the
ClaudeEnvironment), not when the session starts. `kubectl get crlock` shows the accounts at once.

Audit mode never refuses a session. If the list is missing or cannot be read, the session starts anyway;
a read failure appears as a `warning` in the hook's log line. On a fixed fleet or a warm pool, a session
whose token was verified starts in Audit mode even when the list or the lock could not be read or written,
with nothing recorded in a lock; the check's diagnostic line in the container log then ends with
`unrecorded=true`. Only a pod that is being replaced holds a session back, in both modes.

Run in Audit mode until the events stop naming people who should have access, then switch to `Enforce`.

## Limits

- **A session queued behind a busy protected fleet starts later than on a free pod.** The pod that just
  finished a session is replaced first: the operator waits until its restarted runner's readiness probe
  has passed (the probe runs one second after the runner starts and every two seconds after that), deletes
  the pod, and the session then starts on a fresh pod after Anthropic gives it to another runner. In a run
  against a real environment with three sessions queued behind a one-pod fleet, each waiting person's
  session started 10 to 12 seconds after the previous person's runner had exited, with no failure. A
  session the restarted runner takes in the meantime is handed back when the pod is deleted; if the check
  has already started for it, the check holds it until then. Claude is not started for it in that pod,
  except in the rare cases listed under [the two rules](#fixed-fleets-and-warm-pools-the-access-check) of the
  check. A warm pool is not affected: a standby pod is never restarted.
- **On a fixed fleet or a warm pool a refusal comes after a pod has taken the session.** The pod exists and
  the session's repository is cloned into it before the check runs; none of the refused person's code runs.
- **Retries cannot be cut off on a fixed fleet or a warm pool.** On-demand mode ends them with the hook's exit
  code 2. A fleet runner or a standby runner takes queued work without asking, so each of Anthropic's
  retries reaches a runner and is refused there. How long Anthropic keeps retrying is not documented: in the
  spike for this feature, with a script standing in for the check, one session was offered to a fleet at
  least 8 times with no end within about 40 minutes, and to a pool after waits of 28, 47, 93, 188 and 327
  seconds.
- **Each refused attempt uses a runner.** On a warm pool that is one standby pod per attempt, and the
  orchestrator starts a replacement (19 pods in 15 minutes for about nine queued sessions in the spike). On a
  fixed fleet the pod is out for about 20 seconds and is then replaced. A member who is not on the list can
  therefore slow the environment down for the people who are. `minIdle`, `fixed.replicas` and
  `maxConcurrentRunners` bound the effect; the operator cannot remove it.
- **Runner pods that run the check hold a Kubernetes API token** and can reach the API server, with the
  rights listed [above](#what-these-runner-pods-get). On-demand pods have neither. Keep the
  [`runner-locks` admission policy](hardening.md#admission-policy) on.
- **A fixed fleet keeps the environment key in every pod.** Rotate it after removing someone; see
  [Removing access](#removing-access).
- **`lockToAccount` or an access list, not both.** `authorization` cannot be combined with
  `--lock-to-account` in any mode: Anthropic assigns a pre-locked runner the sessions of one account only, so
  the list could act on that one account, and everyone else, listed or not, would wait with no message. The
  operator also cannot compare the two, since the flag accepts an email address. Validation rejects the
  three routes it can see, `runner.settings.lockToAccount`, `--lock-to-account` in `runner.extraArgs` and
  `SELF_HOSTED_RUNNER_LOCK_TO_ACCOUNT` in `runner.env`, with `authorization cannot be combined with
  --lock-to-account (...)`. It cannot see the variable set through `podTemplate` `envFrom` from a ConfigMap
  or Secret: do not set it there, or the pre-locked runner serves that one account while everyone else waits
  with no message. Use `lockToAccount` without a list to give one person a fleet of their own: Anthropic
  enforces it before a session reaches the pod, and nothing is cloned for anyone else. Use a list for
  several people. Anthropic checks a `lockToAccount` value when the runner registers: it must be the account
  ID or email address of a member of the environment's organization. With any other value the runner does
  not start, and the environment reports `RunnerFailedStart` with the runner's `lock_to_account_id must be a
  user_<id> or an email address` line.
- **No persistent workspace.** `authorization` cannot be combined with `fixed.persistentWorkspace`, which
  requires `lockToAccount`.
- **No `command` lifecycle hook where the check runs.** The check is the runner's `--exec-path`, and the
  runner ignores a `command` hook and `SELF_HOSTED_RUNNER_EXEC_PATH` once that flag is set. The check still
  runs, and the environment is `Degraded` with reason `AccessCheckBypassed`. Use `runner.wrapperScript` to
  run a program around Claude: the check hands over to it.
- **Keep `shareProcessNamespace` off on pods that run the check.** A pod's lock serves one runner life. When
  the runner of a fixed-fleet pod exits and the kubelet restarts it in the same pod, the check of the next
  session reads the start of the container's first process (PID 1 in `/proc`) and holds the session (`this
  runner is being replaced`) when it differs from the start the lock records, or, when either lacks that
  value, when that process started after the lock's `checkedAt`. With `shareProcessNamespace: true` on the
  pod, PID 1 is the pod's pause process, which started before the lock and never restarts, so a session of
  the lock's own account would start on the restarted runner instead of being held. The operator's API
  cannot set the field, but a mutating webhook of the cluster could. The operator still replaces the pod
  once its runner has exited and the restarted runner is ready.
- **Keep the runner container's readiness probe on pods that run the check.** The operator learns from it
  that a restarted runner can be stopped. The operator's API cannot remove the probe, but a mutating
  webhook of the cluster could; without it the kubelet reports a restarted runner ready at once, and the
  runner ignores the stop signal, stays registered for the pod's termination grace period and can take a
  waiting session, which the check holds and which then fails once.
- **With `runner.capacity` above 1, a pod that runs the check serves one person at a time.** The free slots
  serve only further sessions of the account the pod already serves. A session of anyone else that reaches
  such a runner fails at once with `this runner is busy with another person's session; your session is
  retried on another runner`, and Anthropic retries it. If people see that line, give the fleet more
  `fixed.replicas`, or keep `runner.capacity` at 1.
- **A failed read is a retry, never a verdict.** When the request for the list or the environment fails (a
  timeout, a server error, throttling), an Enforce-mode fleet deletes no pod on that pass, and the check in
  the pods starts no session (`could not check its access list just now; try again`). Running sessions
  continue until a read succeeds. A ConfigMap or key that does not exist is an answer, not a failed read:
  every session is refused and running sessions are stopped (see [Rules](#rules)).
- **Edge cases of mode and list changes.** In Enforce mode, a warm-pool session of an unlisted account that
  started under Audit mode and whose pod finishes before the operator sees its lock ends `Succeeded` without
  an event: a finished pod keeps its outcome, as on on-demand. When the access list is removed from a warm
  pool, a standby pod that still carries the check fails its next session once with the `try again` line;
  Anthropic's retry lands on a runner without the check.
- **One protected ClaudeEnvironment per environment key.** The list governs only the runners this
  ClaudeEnvironment starts. A session the hook refuses stays queued at Anthropic, and so does a session the
  controller stopped. Any other runner registered with the same environment key can claim it: a fixed fleet,
  standby runners, or a runner outside the cluster. In a test, a fixed fleet started with the key of a
  protected environment picked up, within seconds, sessions the access list had refused the day before.
  That fleet was locked to the same account; an unlocked one locks to whichever session it claims first.
  Give a protected environment a key of its own and register nothing else with it.

  The operator flags the case it can see. When another ClaudeEnvironment in the same namespace names the
  same Secret and key and is not held to the same access list, the protected environment is `Degraded`
  with reason `EnvironmentKeyShared` and a message that names the other environment. It cannot see a copy
  of the key in another Secret, another namespace, another cluster or outside Kubernetes, so the rule
  above still has to be kept by hand.
- **Sessions without a user account are refused**, since there is no account ID to look up. Claude Tag
  channel sessions are the documented case.
- **Account IDs only.** There are no groups, and no email addresses.

## Who you are trusting

- **The namespace.** Anyone who can edit ConfigMaps or ClaudeEnvironments in the environment's namespace can
  add themselves to the list or remove the check. The built-in `edit` role is enough. This is not a new
  exposure, because the same rights already reach the environment key, but it sets the boundary: keep each
  protected environment in its own namespace, grant write access there sparingly, and change the list
  through reviewed Git commits.
- **The orchestrator.** Its Role gains `get` on that one ConfigMap by name and nothing else. It cannot
  list ConfigMaps or change the list.
- **The account ID.** Anthropic sends it with the spawn request over the connection the orchestrator
  authenticates with the environment key. The hook copies it into `ClaudeRunner.spec.accountID`, which is
  immutable. The orchestrator pod runs no session code. The operator does not verify the work order's
  signature itself; whoever could forge a request already holds the environment key. For the same reason,
  whoever can create ClaudeRunners in the namespace chooses the account ID they carry. The hook is the
  only intended creator, and the [admission policy](on-demand.md#admission-policy) ties each ClaudeRunner the
  orchestrator's identity creates to its own environment and work order. On a fixed fleet or a warm pool
  the access check takes the account ID from the session's token after Anthropic's verifier has checked its
  signature and expiry, so nothing in the cluster supplies it.
- **Anthropic's runner, on a fixed fleet or a warm pool.** The design trusts it to start the `--exec-path`
  program for every session start, including a resumed or requeued session, and to hand it the session's
  own token.
- **Session code in a runner pod that runs the check.** It runs as the same user as the check and can read
  the pod's API token. With the operator's `<env>-runner` ServiceAccount that token can read the list, read a
  lock whose name it knows, and create locks, and nothing else; a ServiceAccount named in
  `podTemplate.serviceAccountName` adds every right bound to it, so give it none. The lock is written
  before Claude starts and cannot be changed or deleted with the `<env>-runner` token. With the
  `runner-locks` admission policy the token can create no lock but its own pod's; without it, RBAC alone
  lets it create a lock under any name (see [hardening](hardening.md#admission-policy)).
- **The people who are not on the list, with `refusal: InSession`.** Each of their attempts starts a
  refusal pod. It runs nothing they control, and about five run at a time for an environment, but they
  can keep those five busy, each with the resources of a runner pod. With `AtSpawn` they can start nothing.
  On a fixed fleet or a warm pool each of their attempts takes a runner until the check has refused it,
  without a bound of its own (see [Limits](#limits)).
- **The people on the list.** Inside a session they can do whatever the runner pod can do. The list decides
  who gets a session, not what a session may reach; see [hardening](hardening.md) for that.

## Audit trail

| Where | What it records |
| :- | :- |
| Orchestrator log, one JSON line per hook run | `accountID`, `authorization` (`allowed`, `denied`, `audit_denied`), `outcome` (`denied` for a refusal in the hook), `refusal` (`hook` or `session`: how a refusal was delivered), `spawnReason`, `sessionID`, `orderID` |
| ClaudeRunner | `spec.accountID` for every session that ran through the hook; `spec.refused: true` for a refusal runner; `spec.standby: true` for a standby runner of a protected warm pool; `status.reason: Unauthorized` and a Warning event `Unauthorized` when the controller refused or stopped it, or when a refusal pod or a standby pod's check has reported; Warning event `UnauthorizedAudit` in Audit mode |
| ClaudeRunnerLock (fixed fleets and warm pools) | The pod, the account ID, the first session ID and whether the pod refused a session; it lives as long as the pod |
| Runner container log (fixed fleets and warm pools) | One `access-check` line per decision: session ID, a hash of the account ID, the result |
| ClaudeEnvironment | Condition `AccessRestricted`; `Degraded` with `AccessListMissing`, `AccessListInvalid`, `EnvironmentKeyShared` or `AccessCheckBypassed`; on a fixed fleet, a Warning event `Unauthorized` for each pod deleted because its lock was a refusal or its account left the list, and `UnauthorizedAudit` in Audit mode |
| Metrics | `claude_operator_runners_total{outcome="unauthorized"}` counts the runners the controller refused or stopped, the refusal runners, the standby runners whose check refused a session, and on a fixed fleet each pod deleted for a refusal or a removed account. Refusals in the hook create no runner and appear in the orchestrator log only |

No email address is read, stored or logged at any point.

    kubectl -n claude-prod logs deploy/prod-orchestrator -c orchestrator | grep '"authorization":"denied"'
    kubectl -n claude-prod get pods -l claude.cloudeng.ps/refusal=true    # refusal pods still kept
    kubectl -n claude-prod get crun -o wide            # ACCOUNT and REASON columns
    kubectl -n claude-prod get crlock                  # fixed fleets and warm pools: POD, ACCOUNT, REFUSED
    kubectl -n claude-prod get events --field-selector reason=Unauthorized
