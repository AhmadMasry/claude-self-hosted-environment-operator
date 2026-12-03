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

package accesscheck

import (
	"context"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/authz"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
)

// The lines a person sees when the check does not reach a verdict. A verdict
// is "Access denied: " followed by the message of authz.Decide.
const (
	lineIdentityFailed = "Access check failed: this session's identity could not be verified on this self-hosted environment"
	lineCheckFailed    = "Access check failed: this self-hosted environment could not check its access list just now; try again"
	LineReplaced       = "Access check failed: this runner is being replaced; the session is retried on another runner"
	lineRunnerBusy     = "Access check failed: this runner is busy with another person's session; your session is retried on another runner"

	deniedPrefix = "Access denied: "
)

// The values of Outcome.Result.
const (
	resultAllowed        = "allowed"
	resultAudit          = "audit"
	resultRefused        = "refused"
	resultIdentityFailed = "identity_failed"
	resultCheckFailed    = "check_failed"
	resultBeingReplaced  = "being_replaced"
	resultRunnerBusy     = "runner_busy"
)

// PodIdentity names the runner pod the check runs in.
type PodIdentity struct{ Namespace, Name, UID string }

// Action is what the check does with the session.
type Action int

const (
	// Start hands over to Claude.
	Start Action = iota
	// Refuse turns the session away with a verdict.
	Refuse
	// Fail does not start the session, for want of a verdict, or because the
	// runner is busy with another account's session.
	Fail
	// Hold waits, without starting Claude, for the pod to be replaced.
	Hold
)

// Outcome is the check's decision on one session.
type Outcome struct {
	Action Action
	// Line is what the person sees. It is empty for Start and Hold.
	Line string
	// Result is one of allowed, audit, refused, identity_failed,
	// check_failed, being_replaced or runner_busy.
	Result string
	// Identity is the verified identity; zero when it could not be verified.
	Identity Identity
	// Unrecorded is true when Audit mode started the session without a lock.
	Unrecorded bool
}

// Deps are the check's effects, so that Check itself is a pure decision.
type Deps struct {
	// Decode returns the claims of the verified session token.
	Decode func(ctx context.Context) ([]byte, error)
	// ReadList reads the environment's access list.
	ReadList func(ctx context.Context) (*authz.AccessList, error)
	// EnsureLock creates the pod's lock as want, or returns the one stored.
	EnsureLock func(ctx context.Context, want selfhostedv1alpha1.ClaudeRunnerLockSpec) (stored selfhostedv1alpha1.ClaudeRunnerLockSpec, err error)
	Now        func() time.Time
	// RunnerStart returns when the container's first process, the runner
	// that started this check, was started.
	RunnerStart func() (time.Time, error)
	// RunnerStartTicks returns the same start in clock ticks since the node
	// booted, which the lock records.
	RunnerStartTicks func() (int64, error)
}

// Check decides on one session: it verifies the identity, decides with the
// access list, records the verdict in the pod's lock, and compares the lock
// stored with the one wanted. A pod runs Claude only for the account in its
// lock, never after it has refused a session, and only in the runner life
// that wrote the lock (judgeRunnerLife). A session of another account fails at
// once while the runner that wrote the lock still runs (judgeOtherAccount).
func Check(ctx context.Context, s builders.AccessCheckSettings, pod PodIdentity, d Deps) Outcome {
	data, err := d.Decode(ctx)
	if err != nil {
		return Outcome{Action: Fail, Line: lineIdentityFailed, Result: resultIdentityFailed}
	}
	id, err := ParseClaims(data)
	if err != nil {
		return Outcome{Action: Fail, Line: lineIdentityFailed, Result: resultIdentityFailed}
	}

	list, err := d.ReadList(ctx)
	if err != nil {
		return notChecked(s, id)
	}
	decision := list.Decide(id.AccountID)
	refused := !s.Audit && !decision.Allowed

	want := selfhostedv1alpha1.ClaudeRunnerLockSpec{
		PodName:   pod.Name,
		AccountID: id.AccountID,
		SessionID: id.SessionID,
		Refused:   refused,
		CheckedAt: metav1.NewTime(d.Now()),
	}
	// Ticks that cannot be read leave the lock without them; the runner life
	// is then told by the times alone.
	if ticks, err := d.RunnerStartTicks(); err == nil {
		want.RunnerStartTicks = &ticks
	}
	stored, err := d.EnsureLock(ctx, want)
	if err != nil {
		return notChecked(s, id)
	}

	// A refused session is told why at once, whatever the pod's lock says;
	// the hold is only for a session that would otherwise start.
	if refused {
		return Outcome{Action: Refuse, Line: deniedPrefix + decision.Message, Result: resultRefused, Identity: id}
	}
	// A pod that has refused a session is replaced, whatever account the lock
	// names, so that comes before the account.
	if stored.Refused {
		return Outcome{Action: Hold, Result: resultBeingReplaced, Identity: id}
	}
	if stored.AccountID != id.AccountID {
		return judgeOtherAccount(id, stored, want, d)
	}
	if out, judged := judgeRunnerLife(s, id, stored, want, d); judged {
		return out
	}
	result := resultAllowed
	if !decision.Allowed {
		result = resultAudit
	}
	return Outcome{Action: Start, Result: result, Identity: id}
}

// judgeRunnerLife keeps a pod to one runner life per lock. A lock written by
// an earlier check, before the runner that started this one, belongs to a
// runner that has exited since: on a fixed fleet the kubelet restarted it in
// the same pod, which the operator is about to replace, so the session is held
// rather than started and then interrupted. runnerWroteLock tells the two
// apart. When it cannot, Enforce mode does not start the session and Audit
// mode does. judged is false when the session may start.
func judgeRunnerLife(s builders.AccessCheckSettings, id Identity, stored, want selfhostedv1alpha1.ClaudeRunnerLockSpec,
	d Deps) (out Outcome, judged bool) {
	wrote, err := runnerWroteLock(stored, want, d)
	switch {
	case err != nil && s.Audit:
		return Outcome{}, false
	case err != nil:
		return Outcome{Action: Fail, Line: lineCheckFailed, Result: resultCheckFailed, Identity: id}, true
	case !wrote:
		return Outcome{Action: Hold, Result: resultBeingReplaced, Identity: id}, true
	}
	return Outcome{}, false
}

// judgeOtherAccount decides on a session of another account than the one in
// the pod's lock, which records no refusal. While the runner that wrote the
// lock still runs, it serves that account, and the operator does not replace
// the pod, so the session fails at once, in either mode. A runner restarted
// since is in a pod about to be replaced, so the session is held. When the
// two cannot be told apart, the session is held, which never starts Claude.
func judgeOtherAccount(id Identity, stored, want selfhostedv1alpha1.ClaudeRunnerLockSpec, d Deps) Outcome {
	if wrote, err := runnerWroteLock(stored, want, d); err == nil && wrote {
		return Outcome{Action: Fail, Line: lineRunnerBusy, Result: resultRunnerBusy, Identity: id}
	}
	return Outcome{Action: Hold, Result: resultBeingReplaced, Identity: id}
}

// runnerWroteLock reports whether the runner that started this check is the
// one that wrote the stored lock. When both the stored lock and the lock this
// check wants carry the runner's start in clock ticks, equal ticks are that
// runner. Different ticks are a later runner, which started after the lock was
// written, and the operator replaces its pod once it sees that restart in the
// container's times, on the node's clock. It can see it only if the runner's
// start by that clock is not more than one second before the lock's checkedAt
// (the computed start can be up to a second early). A start more than a second
// before it means the clock was set back since the lock was written: the
// operator does not see the restart and leaves the pod serving, so this check
// answers as the times alone would, as the same runner, rather than hold every
// session for a replacement that does not come. A start that cannot be read
// gives a later runner, as the ticks say. Without ticks on both sides the
// times are compared in whole seconds, as the lock stores them: the runner
// started in or before the lock's second. A lock from this check's own second
// needs no runner start; err is set when the start was needed and could not
// be read. Where the lock
// CRD predates the field, the API server stores no ticks: a lock this check
// has just created still carries the ticks it sent (the create response does
// not clear them) and is judged by them, and a lock read back later carries
// none and is judged by the times. Either way the outcome is that of the
// times.
func runnerWroteLock(stored, want selfhostedv1alpha1.ClaudeRunnerLockSpec, d Deps) (bool, error) {
	lockedAt := stored.CheckedAt.Truncate(time.Second)
	if stored.RunnerStartTicks != nil && want.RunnerStartTicks != nil {
		if *stored.RunnerStartTicks == *want.RunnerStartTicks {
			return true, nil
		}
		started, err := d.RunnerStart()
		if err != nil {
			return false, nil
		}
		return started.Truncate(time.Second).Before(lockedAt.Add(-time.Second)), nil
	}
	if !lockedAt.Before(want.CheckedAt.Truncate(time.Second)) {
		return true, nil
	}
	started, err := d.RunnerStart()
	if err != nil {
		return false, err
	}
	return !started.Truncate(time.Second).After(lockedAt), nil
}

// notChecked is the outcome when the list or the lock could not be read or
// written: Enforce mode does not start the session, Audit mode starts it
// without a record.
func notChecked(s builders.AccessCheckSettings, id Identity) Outcome {
	if s.Audit {
		return Outcome{Action: Start, Result: resultAudit, Identity: id, Unrecorded: true}
	}
	return Outcome{Action: Fail, Line: lineCheckFailed, Result: resultCheckFailed, Identity: id}
}
