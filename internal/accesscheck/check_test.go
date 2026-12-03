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
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/authz"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
)

const (
	// fakeToken stands in for the session token the decoder was given. It
	// is in every error the fakes return, so a line that echoed an error
	// would show it.
	fakeToken = "FAKE-SESSION-TOKEN-NOT-A-JWT"
	listName  = "prod-access-list"

	lineIdentity = "Access check failed: this session's identity could not be verified on this self-hosted environment"
	lineNoCheck  = "Access check failed: this self-hosted environment could not check its access list just now; try again"
	lineBusy     = "Access check failed: this runner is busy with another person's session; your session is retried on another runner"
	lineBobNotOn = "Access denied: account " + bob + " is not on this self-hosted environment's access list; ask the environment's administrators to add this account ID"
)

var (
	now = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	pod = PodIdentity{Namespace: "claude", Name: "prod-runner-5d8c7b9f4-abcde", UID: "00000000-0000-4000-8000-000000000001"}

	// The claims carry an email to prove it never reaches a line or a lock.
	userClaims = func(account string) []byte {
		return []byte(`{"iss":"ccr","ccr:role":"session_worker","ccr:account_id":"` + account +
			`","ccr:session_id":"` + session + `","act":{"sub":"user:` + account + `","email":"person@example.com"}}`)
	}
	agentClaims = []byte(`{"iss":"ccr","ccr:role":"session_worker","ccr:session_id":"` + session +
		`","act":{"sub":"agent:svc_1"}}`)
	wrongClaims = []byte(`{"iss":"ccr","ccr:role":"session_worker","ccr:account_id":"` + bob +
		`","ccr:session_id":"` + session + `","act":{"sub":"user:` + alice + `"}}`)

	errFake = fmt.Errorf("configmaps %q is forbidden for token %s", listName, fakeToken)
)

// fakes are Deps that record their calls.
type fakes struct {
	claims    []byte
	decodeErr error
	list      *authz.AccessList
	listErr   error
	stored    *selfhostedv1alpha1.ClaudeRunnerLockSpec // nil: the lock is created as wanted
	lockErr   error
	// runnerStart is when the runner that started the check was started.
	runnerStart    time.Time
	runnerStartErr error
	// ticks is the same start in clock ticks. A case that sets neither ticks
	// nor ticksErr runs twice: with the ticks unreadable and with ownTicks.
	ticks    int64
	ticksErr error
	// dropTicks returns the lock the check wanted without its ticks, as a
	// read of a lock stored where the lock CRD predates the field does.
	dropTicks bool

	listCalls  int
	lockCalls  int
	startCalls int
	wanted     selfhostedv1alpha1.ClaudeRunnerLockSpec
}

func (f *fakes) deps() Deps {
	return Deps{
		Decode: func(context.Context) ([]byte, error) {
			if f.decodeErr != nil {
				return nil, f.decodeErr
			}
			return f.claims, nil
		},
		ReadList: func(context.Context) (*authz.AccessList, error) {
			f.listCalls++
			return f.list, f.listErr
		},
		EnsureLock: func(_ context.Context, want selfhostedv1alpha1.ClaudeRunnerLockSpec) (selfhostedv1alpha1.ClaudeRunnerLockSpec, error) {
			f.lockCalls++
			f.wanted = want
			if f.lockErr != nil {
				return selfhostedv1alpha1.ClaudeRunnerLockSpec{}, f.lockErr
			}
			if f.stored != nil {
				return *f.stored, nil
			}
			if f.dropTicks {
				want.RunnerStartTicks = nil
			}
			return want, nil
		},
		Now: func() time.Time { return now },
		RunnerStart: func() (time.Time, error) {
			f.startCalls++
			return f.runnerStart, f.runnerStartErr
		},
		RunnerStartTicks: func() (int64, error) { return f.ticks, f.ticksErr },
	}
}

// storedAt is when the lock of storedLock was written, an hour before this
// check.
var storedAt = now.Add(-time.Hour)

func storedLock(account string, refused bool) *selfhostedv1alpha1.ClaudeRunnerLockSpec {
	return &selfhostedv1alpha1.ClaudeRunnerLockSpec{
		PodName: pod.Name, AccountID: account, SessionID: "cse_01EXAMPLE0000000000000002",
		Refused: refused, CheckedAt: metav1.NewTime(storedAt),
	}
}

// The start of this check's runner in clock ticks, and of another runner.
const (
	ownTicks   int64 = 4242
	otherTicks int64 = 4141
)

// withTicks is lock as written by a runner that started at ticks.
func withTicks(lock *selfhostedv1alpha1.ClaudeRunnerLockSpec, ticks int64) *selfhostedv1alpha1.ClaudeRunnerLockSpec {
	lock.RunnerStartTicks = &ticks
	return lock
}

func ticksText(ticks *int64) string {
	if ticks == nil {
		return "none"
	}
	return fmt.Sprint(*ticks)
}

// lockWant is the lock a case expects Check to ask for.
type lockWant struct {
	account string
	refused bool
}

func TestCheck(t *testing.T) {
	onList := authz.Parse(alice)
	missing := &authz.AccessList{Missing: fmt.Sprintf("ConfigMap %q not found", listName)}
	aliceID := Identity{AccountID: alice, SessionID: session}
	bobID := Identity{AccountID: bob, SessionID: session}
	agentID := Identity{SessionID: session}

	type tc struct {
		name  string
		audit bool
		f     fakes

		action     Action
		result     string
		line       string // exact
		linePrefix string
		identity   Identity
		unrecorded bool
		noList     bool      // ReadList not called
		lock       *lockWant // nil: EnsureLock not called
		judged     bool      // RunnerStart called once; otherwise not at all
	}
	// The runner that wrote the stored lock, and one the kubelet started
	// after it.
	sameLife := storedAt.Add(-10 * time.Second)
	restarted := storedAt.Add(10 * time.Second)
	cases := []tc{
		{name: "1 account on the list, Enforce",
			f:      fakes{claims: userClaims(alice), list: onList},
			action: Start, result: resultAllowed, identity: aliceID, lock: &lockWant{alice, false}},
		{name: "1 account on the list, Audit", audit: true,
			f:      fakes{claims: userClaims(alice), list: onList},
			action: Start, result: resultAllowed, identity: aliceID, lock: &lockWant{alice, false}},
		{name: "2 account not on the list, Enforce",
			f:      fakes{claims: userClaims(bob), list: onList},
			action: Refuse, result: resultRefused, line: lineBobNotOn, identity: bobID, lock: &lockWant{bob, true}},
		{name: "3 account not on the list, Audit", audit: true,
			f:      fakes{claims: userClaims(bob), list: onList},
			action: Start, result: resultAudit, identity: bobID, lock: &lockWant{bob, false}},
		{name: "4 agent session, Enforce",
			f:      fakes{claims: agentClaims, list: onList},
			action: Refuse, result: resultRefused, linePrefix: "Access denied: this session has no user account ID",
			identity: agentID, lock: &lockWant{"", true}},
		{name: "5 agent session, Audit", audit: true,
			f:      fakes{claims: agentClaims, list: onList},
			action: Start, result: resultAudit, identity: agentID, lock: &lockWant{"", false}},
		{name: "6 list missing, Enforce",
			f:      fakes{claims: userClaims(alice), list: missing},
			action: Refuse, result: resultRefused,
			linePrefix: "Access denied: this self-hosted environment's access list is unavailable",
			identity:   aliceID, lock: &lockWant{alice, true}},
		{name: "6 list missing, Audit", audit: true,
			f:      fakes{claims: userClaims(alice), list: missing},
			action: Start, result: resultAudit, identity: aliceID, lock: &lockWant{alice, false}},
		{name: "7 decode fails, Enforce",
			f:      fakes{decodeErr: errFake, list: onList},
			action: Fail, result: resultIdentityFailed, line: lineIdentity, noList: true},
		{name: "7 decode fails, Audit", audit: true,
			f:      fakes{decodeErr: errFake, list: onList},
			action: Fail, result: resultIdentityFailed, line: lineIdentity, noList: true},
		{name: "8 claims wrong, Enforce",
			f:      fakes{claims: wrongClaims, list: onList},
			action: Fail, result: resultIdentityFailed, line: lineIdentity, noList: true},
		{name: "8 claims wrong, Audit", audit: true,
			f:      fakes{claims: wrongClaims, list: onList},
			action: Fail, result: resultIdentityFailed, line: lineIdentity, noList: true},
		{name: "9 list read fails, Enforce",
			f:      fakes{claims: userClaims(alice), listErr: errFake},
			action: Fail, result: resultCheckFailed, line: lineNoCheck, identity: aliceID},
		{name: "10 list read fails, Audit", audit: true,
			f:      fakes{claims: userClaims(alice), listErr: errFake},
			action: Start, result: resultAudit, identity: aliceID, unrecorded: true},
		{name: "11 lock write fails, Enforce",
			f:      fakes{claims: userClaims(alice), list: onList, lockErr: errFake},
			action: Fail, result: resultCheckFailed, line: lineNoCheck, identity: aliceID, lock: &lockWant{alice, false}},
		{name: "11 lock write fails for a refusal, Enforce",
			f:      fakes{claims: userClaims(bob), list: onList, lockErr: errFake},
			action: Fail, result: resultCheckFailed, line: lineNoCheck, identity: bobID, lock: &lockWant{bob, true}},
		{name: "12 lock write fails, Audit", audit: true,
			f:      fakes{claims: userClaims(bob), list: onList, lockErr: errFake},
			action: Start, result: resultAudit, identity: bobID, unrecorded: true, lock: &lockWant{bob, false}},
		{name: "13 stored lock of the same account, Enforce",
			f:      fakes{claims: userClaims(alice), list: onList, stored: storedLock(alice, false), runnerStart: sameLife},
			action: Start, result: resultAllowed, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "13 stored lock of an agent session, Audit", audit: true,
			f:      fakes{claims: agentClaims, list: onList, stored: storedLock("", false), runnerStart: sameLife},
			action: Start, result: resultAudit, identity: agentID, lock: &lockWant{"", false}, judged: true},
		{name: "14 stored lock of another account, same runner life, Enforce",
			f:      fakes{claims: userClaims(alice), list: onList, stored: storedLock(bob, false), runnerStart: sameLife},
			action: Fail, result: resultRunnerBusy, line: lineBusy, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "14 stored lock of another account, same runner life, Audit", audit: true,
			f:      fakes{claims: userClaims(alice), list: onList, stored: storedLock(bob, false), runnerStart: sameLife},
			action: Fail, result: resultRunnerBusy, line: lineBusy, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "14 stored lock of an agent session, user session, same runner life, Enforce",
			f:      fakes{claims: userClaims(alice), list: onList, stored: storedLock("", false), runnerStart: sameLife},
			action: Fail, result: resultRunnerBusy, line: lineBusy, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "14 stored lock of another account written in this check's second",
			f: fakes{claims: userClaims(alice), list: onList, runnerStartErr: errFake,
				stored: &selfhostedv1alpha1.ClaudeRunnerLockSpec{PodName: pod.Name, AccountID: bob, CheckedAt: metav1.NewTime(now)}},
			action: Fail, result: resultRunnerBusy, line: lineBusy, identity: aliceID, lock: &lockWant{alice, false}},
		{name: "14 stored lock of another account, runner restarted since, Enforce",
			f:      fakes{claims: userClaims(alice), list: onList, stored: storedLock(bob, false), runnerStart: restarted},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "14 stored lock of another account, runner restarted since, Audit", audit: true,
			f:      fakes{claims: userClaims(alice), list: onList, stored: storedLock(bob, false), runnerStart: restarted},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "14 stored lock of another account, runner start unknown, Enforce",
			f:      fakes{claims: userClaims(alice), list: onList, stored: storedLock(bob, false), runnerStartErr: errFake},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "14 stored lock of another account, runner start unknown, Audit", audit: true,
			f:      fakes{claims: userClaims(alice), list: onList, stored: storedLock(bob, false), runnerStartErr: errFake},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "15 stored refusal of the same account, Enforce",
			f:      fakes{claims: userClaims(alice), list: onList, stored: storedLock(alice, true)},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}},
		{name: "15 stored refusal of another account, same runner life, Enforce",
			f:      fakes{claims: userClaims(alice), list: onList, stored: storedLock(bob, true), runnerStart: sameLife},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}},
		{name: "15 stored refusal of another account, same runner life, Audit", audit: true,
			f:      fakes{claims: userClaims(alice), list: onList, stored: storedLock(bob, true), runnerStart: sameLife},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}},
		{name: "16 refused, stored lock of the same refused account",
			f:      fakes{claims: userClaims(bob), list: onList, stored: storedLock(bob, true)},
			action: Refuse, result: resultRefused, line: lineBobNotOn, identity: bobID, lock: &lockWant{bob, true}},
		{name: "16 refused, stored lock of an allowed account",
			f:      fakes{claims: userClaims(bob), list: onList, stored: storedLock(alice, false)},
			action: Refuse, result: resultRefused, line: lineBobNotOn, identity: bobID, lock: &lockWant{bob, true}},
		{name: "16 refused, stored refusal of another account",
			f:      fakes{claims: userClaims(bob), list: onList, stored: storedLock(alice, true)},
			action: Refuse, result: resultRefused, line: lineBobNotOn, identity: bobID, lock: &lockWant{bob, true}},
		{name: "17 stored lock of the same account, runner restarted since, Enforce",
			f:      fakes{claims: userClaims(alice), list: onList, stored: storedLock(alice, false), runnerStart: restarted},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "17 stored lock of the same account, runner restarted since, Audit", audit: true,
			f:      fakes{claims: userClaims(bob), list: onList, stored: storedLock(bob, false), runnerStart: restarted},
			action: Hold, result: resultBeingReplaced, identity: bobID, lock: &lockWant{bob, false}, judged: true},
		{name: "17 runner started in the second the stored lock was written",
			f: fakes{claims: userClaims(alice), list: onList, stored: storedLock(alice, false),
				runnerStart: storedAt.Add(900 * time.Millisecond)},
			action: Start, result: resultAllowed, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "18 runner start unknown, stored lock, Enforce",
			f:      fakes{claims: userClaims(alice), list: onList, stored: storedLock(alice, false), runnerStartErr: errFake},
			action: Fail, result: resultCheckFailed, line: lineNoCheck, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "18 runner start unknown, stored lock, Audit", audit: true,
			f:      fakes{claims: userClaims(alice), list: onList, stored: storedLock(alice, false), runnerStartErr: errFake},
			action: Start, result: resultAllowed, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "19 a lock this check created is not judged",
			f:      fakes{claims: userClaims(alice), list: onList, runnerStart: now.Add(time.Hour), runnerStartErr: errFake},
			action: Start, result: resultAllowed, identity: aliceID, lock: &lockWant{alice, false}},
		{name: "19 a stored lock written in this check's second is not judged",
			f: fakes{claims: userClaims(alice), list: onList, runnerStartErr: errFake,
				stored: &selfhostedv1alpha1.ClaudeRunnerLockSpec{PodName: pod.Name, AccountID: alice, CheckedAt: metav1.NewTime(now)}},
			action: Start, result: resultAllowed, identity: aliceID, lock: &lockWant{alice, false}},
		{name: "20 refused in a restarted runner: refused with the line, never held",
			f:      fakes{claims: userClaims(bob), list: onList, stored: storedLock(bob, true), runnerStart: restarted},
			action: Refuse, result: resultRefused, line: lineBobNotOn, identity: bobID, lock: &lockWant{bob, true}},
		// A stored lock with the ticks of its runner, compared with this
		// check's own: equal is the same runner life, whatever the clock says.
		{name: "21 same account, lock from an earlier second, equal ticks, runner started after it by the clock",
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(alice, false), ownTicks),
				ticks: ownTicks, runnerStart: restarted},
			action: Start, result: resultAllowed, identity: aliceID, lock: &lockWant{alice, false}},
		{name: "21 same account, lock written in this check's second, other ticks",
			f: fakes{claims: userClaims(alice), list: onList, ticks: ownTicks, runnerStartErr: errFake,
				stored: withTicks(&selfhostedv1alpha1.ClaudeRunnerLockSpec{PodName: pod.Name, AccountID: alice, CheckedAt: metav1.NewTime(now)}, otherTicks)},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "21 same account, runner started in the lock's second by the clock, other ticks, Audit", audit: true,
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(alice, false), otherTicks),
				ticks: ownTicks, runnerStart: storedAt.Add(900 * time.Millisecond)},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "22 another account, runner started in the lock's second by the clock, other ticks, Enforce",
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(bob, false), otherTicks),
				ticks: ownTicks, runnerStart: storedAt.Add(900 * time.Millisecond)},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "22 another account, runner started in the lock's second by the clock, other ticks, Audit", audit: true,
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(bob, false), otherTicks),
				ticks: ownTicks, runnerStart: storedAt.Add(900 * time.Millisecond)},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "22 another account, equal ticks, runner started after the lock by the clock, Enforce",
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(bob, false), ownTicks),
				ticks: ownTicks, runnerStart: restarted},
			action: Fail, result: resultRunnerBusy, line: lineBusy, identity: aliceID, lock: &lockWant{alice, false}},
		{name: "22 another account, equal ticks, Audit", audit: true,
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(bob, false), ownTicks),
				ticks: ownTicks, runnerStartErr: errFake},
			action: Fail, result: resultRunnerBusy, line: lineBusy, identity: aliceID, lock: &lockWant{alice, false}},
		// A stored lock with ticks while this check cannot read its own:
		// the times are compared, as for a lock without ticks.
		{name: "23 lock with ticks, own ticks and start unreadable, Enforce",
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(alice, false), ownTicks),
				ticksErr: errFake, runnerStartErr: errFake},
			action: Fail, result: resultCheckFailed, line: lineNoCheck, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "23 lock with ticks, own ticks and start unreadable, Audit", audit: true,
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(alice, false), ownTicks),
				ticksErr: errFake, runnerStartErr: errFake},
			action: Start, result: resultAllowed, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "23 lock of another account with ticks, own ticks and start unreadable, Enforce",
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(bob, false), ownTicks),
				ticksErr: errFake, runnerStartErr: errFake},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "23 lock of another account with ticks, own ticks and start unreadable, Audit", audit: true,
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(bob, false), ownTicks),
				ticksErr: errFake, runnerStartErr: errFake},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "23 lock with ticks, own ticks unreadable, runner restarted since by the clock",
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(alice, false), ownTicks),
				ticksErr: errFake, runnerStart: restarted},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		// Ticks present on both sides decide even when the start time
		// cannot be read.
		{name: "23 same account, lock from an earlier second, equal ticks, start unreadable, Enforce",
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(alice, false), ownTicks),
				ticks: ownTicks, runnerStartErr: errFake},
			action: Start, result: resultAllowed, identity: aliceID, lock: &lockWant{alice, false}},
		{name: "23 same account, lock from an earlier second, equal ticks, start unreadable, Audit", audit: true,
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(alice, false), ownTicks),
				ticks: ownTicks, runnerStartErr: errFake},
			action: Start, result: resultAllowed, identity: aliceID, lock: &lockWant{alice, false}},
		{name: "23 same account, lock from an earlier second, other ticks, start unreadable, Enforce",
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(alice, false), otherTicks),
				ticks: ownTicks, runnerStartErr: errFake},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "23 same account, lock from an earlier second, other ticks, start unreadable, Audit", audit: true,
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(alice, false), otherTicks),
				ticks: ownTicks, runnerStartErr: errFake},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		// Where the lock CRD predates the field, a read of the lock returns
		// it without the ticks the check sent: the lock is still this
		// check's, and the times decide.
		{name: "24 the lock is returned without the ticks the check sent, as a read where the CRD lacks the field returns it",
			f:      fakes{claims: userClaims(alice), list: onList, ticks: ownTicks, dropTicks: true, runnerStartErr: errFake},
			action: Start, result: resultAllowed, identity: aliceID, lock: &lockWant{alice, false}},
		// Other ticks with a start more than a second before the lock: the
		// node's clock was set back, the operator does not see the restart,
		// and the check answers as the times would.
		{name: "25 same account, other ticks, start two seconds before the lock, Enforce",
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(alice, false), otherTicks),
				ticks: ownTicks, runnerStart: storedAt.Add(-2 * time.Second)},
			action: Start, result: resultAllowed, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "25 same account, other ticks, start well before the lock, Audit", audit: true,
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(alice, false), otherTicks),
				ticks: ownTicks, runnerStart: sameLife},
			action: Start, result: resultAllowed, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "25 another account, other ticks, start two seconds before the lock, Enforce",
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(bob, false), otherTicks),
				ticks: ownTicks, runnerStart: storedAt.Add(-2 * time.Second)},
			action: Fail, result: resultRunnerBusy, line: lineBusy, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "25 another account, other ticks, start well before the lock, Audit", audit: true,
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(bob, false), otherTicks),
				ticks: ownTicks, runnerStart: sameLife},
			action: Fail, result: resultRunnerBusy, line: lineBusy, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		// Other ticks with a start at most a second before the lock, or
		// after it: the normal restart, held.
		{name: "25 same account, other ticks, start exactly one second before the lock",
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(alice, false), otherTicks),
				ticks: ownTicks, runnerStart: storedAt.Add(-time.Second)},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "25 another account, other ticks, start exactly one second before the lock",
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(bob, false), otherTicks),
				ticks: ownTicks, runnerStart: storedAt.Add(-time.Second)},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
		{name: "25 same account, other ticks, start after the lock",
			f: fakes{claims: userClaims(alice), list: onList, stored: withTicks(storedLock(alice, false), otherTicks),
				ticks: ownTicks, runnerStart: restarted},
			action: Hold, result: resultBeingReplaced, identity: aliceID, lock: &lockWant{alice, false}, judged: true},
	}
	for _, c := range cases {
		// A case that does not set this check's own ticks must hold whether
		// they can be read or not, so it runs twice.
		variants := []fakes{c.f}
		if c.f.ticks == 0 && c.f.ticksErr == nil {
			unreadable, read := c.f, c.f
			unreadable.ticksErr = errFake
			read.ticks = ownTicks
			variants = []fakes{unreadable, read}
		}
		for _, f := range variants {
			name := c.name
			switch {
			case len(variants) == 1:
			case f.ticksErr != nil:
				name += ", own ticks unreadable"
			default:
				name += ", own ticks read"
			}
			t.Run(name, func(t *testing.T) {
				s := builders.AccessCheckSettings{Environment: "prod", ConfigMapName: listName, ConfigMapKey: "accounts", Audit: c.audit}
				got := Check(context.Background(), s, pod, f.deps())
				if got.Action != c.action || got.Result != c.result {
					t.Fatalf("got action %d result %q, want %d %q", got.Action, got.Result, c.action, c.result)
				}
				switch {
				case c.line != "":
					if got.Line != c.line {
						t.Fatalf("line:\n got %q\nwant %q", got.Line, c.line)
					}
				case c.linePrefix != "":
					if !strings.HasPrefix(got.Line, c.linePrefix) {
						t.Fatalf("line %q does not start with %q", got.Line, c.linePrefix)
					}
				default:
					if got.Line != "" {
						t.Fatalf("want no line, got %q", got.Line)
					}
				}
				for _, v := range []string{listName, fakeToken, "@"} {
					if strings.Contains(got.Line, v) {
						t.Fatalf("line %q contains %q", got.Line, v)
					}
				}
				if got.Identity != c.identity {
					t.Fatalf("identity: got %+v want %+v", got.Identity, c.identity)
				}
				if got.Unrecorded != c.unrecorded {
					t.Fatalf("unrecorded: got %v want %v", got.Unrecorded, c.unrecorded)
				}
				if wantList := map[bool]int{true: 0, false: 1}[c.noList]; f.listCalls != wantList {
					t.Fatalf("ReadList called %d times, want %d", f.listCalls, wantList)
				}
				if wantStart := map[bool]int{true: 1, false: 0}[c.judged]; f.startCalls != wantStart {
					t.Fatalf("RunnerStart called %d times, want %d", f.startCalls, wantStart)
				}
				if c.lock == nil {
					if f.lockCalls != 0 {
						t.Fatalf("EnsureLock called with %+v, want no call", f.wanted)
					}
					return
				}
				if f.lockCalls != 1 {
					t.Fatalf("EnsureLock called %d times, want 1", f.lockCalls)
				}
				want := selfhostedv1alpha1.ClaudeRunnerLockSpec{
					PodName: pod.Name, AccountID: c.lock.account, SessionID: session,
					Refused: c.lock.refused, CheckedAt: metav1.NewTime(now),
				}
				if !f.wanted.CheckedAt.Equal(&want.CheckedAt) || f.wanted.PodName != want.PodName ||
					f.wanted.AccountID != want.AccountID || f.wanted.SessionID != want.SessionID ||
					f.wanted.Refused != want.Refused {
					t.Fatalf("lock:\n got %+v\nwant %+v", f.wanted, want)
				}
				var wantTicks *int64
				if f.ticksErr == nil {
					wantTicks = &f.ticks
				}
				if !ptr.Equal(f.wanted.RunnerStartTicks, wantTicks) {
					t.Fatalf("lock ticks: got %s want %s", ticksText(f.wanted.RunnerStartTicks), ticksText(wantTicks))
				}
			})
		}
	}
}

// TestRunnerBusyLineInDocs compares the busy line byte for byte with the one
// the docs show, so that neither can change without the other.
func TestRunnerBusyLineInDocs(t *testing.T) {
	if lineRunnerBusy != lineBusy {
		t.Fatalf("lineRunnerBusy is %q, want %q", lineRunnerBusy, lineBusy)
	}
	for _, doc := range []string{"../../docs/authorization.md", "../../TROUBLESHOOTING.md"} {
		b, err := os.ReadFile(doc)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(b, []byte("`"+lineRunnerBusy+"`")) {
			t.Errorf("%s does not show the line %q", doc, lineRunnerBusy)
		}
	}
}

// TestCheckErrorsNeverReachTheLine guards the fakes above: their error does
// carry the values a line must not show.
func TestCheckErrorsNeverReachTheLine(t *testing.T) {
	if !strings.Contains(errFake.Error(), listName) || !strings.Contains(errFake.Error(), fakeToken) {
		t.Fatal("the fake error must carry the ConfigMap name and the token text")
	}
}
