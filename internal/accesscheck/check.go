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
	// Fail does not start the session, for want of a verdict.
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
	// check_failed or being_replaced.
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
}

// Check decides on one session: it verifies the identity, decides with the
// access list, records the verdict in the pod's lock, and compares the lock
// stored with the one wanted. A pod runs Claude only for the account in its
// lock, and never after it has refused a session.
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

	stored, err := d.EnsureLock(ctx, selfhostedv1alpha1.ClaudeRunnerLockSpec{
		PodName:   pod.Name,
		AccountID: id.AccountID,
		SessionID: id.SessionID,
		Refused:   refused,
		CheckedAt: metav1.NewTime(d.Now()),
	})
	if err != nil {
		return notChecked(s, id)
	}

	// A refused session is told why at once, whatever the pod's lock says;
	// the hold is only for a session that would otherwise start.
	if refused {
		return Outcome{Action: Refuse, Line: deniedPrefix + decision.Message, Result: resultRefused, Identity: id}
	}
	if stored.Refused || stored.AccountID != id.AccountID {
		return Outcome{Action: Hold, Result: resultBeingReplaced, Identity: id}
	}
	result := resultAllowed
	if !decision.Allowed {
		result = resultAudit
	}
	return Outcome{Action: Start, Result: result, Identity: id}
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
