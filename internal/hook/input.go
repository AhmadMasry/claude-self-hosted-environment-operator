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

package hook

import (
	"fmt"
	"strconv"
	"time"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
)

// Input is everything the hook reads from its environment. The account email
// is deliberately not read: it is personally identifiable and never stored.
type Input struct {
	WorkOrderFile  string
	OrderID        string
	SessionID      string
	SessionUUID    string
	Attempt        int32
	ClientPlatform string
	PrimaryRepoURL string
	AccountID      string
	// SpawnReason is why Anthropic asked for a runner: session_created,
	// requeued, runner_reported_failure and so on. Empty when the
	// orchestrator does not pass it.
	SpawnReason          string
	Environment          string
	Namespace            string
	MaxConcurrentRunners int
	HookTimeoutSeconds   int
}

// defaultHookTimeoutSeconds is the orchestrator's --hook-timeout default.
const defaultHookTimeoutSeconds = 60

// Deadline is the context budget for one run: the orchestrator's hook
// timeout minus a margin for process start and exit, never below 5 seconds.
func (in Input) Deadline() time.Duration {
	t := in.HookTimeoutSeconds
	if t <= 0 {
		t = defaultHookTimeoutSeconds
	}
	return max(time.Duration(t)*time.Second-10*time.Second, 5*time.Second)
}

// ParseEnv reads the product's hook variables plus the operator's own.
func ParseEnv(getenv func(string) string) (Input, error) {
	in := Input{
		WorkOrderFile:  getenv("CLAUDE_RUNNER_WORK_ORDER_FILE"),
		OrderID:        getenv("CLAUDE_RUNNER_ORDER_ID"),
		SessionID:      getenv("CLAUDE_RUNNER_SESSION_ID"),
		SessionUUID:    getenv("CLAUDE_RUNNER_SESSION_UUID"),
		ClientPlatform: getenv("CLAUDE_RUNNER_CLIENT_PLATFORM"),
		PrimaryRepoURL: getenv("CLAUDE_RUNNER_PRIMARY_REPO_URL"),
		AccountID:      getenv("CLAUDE_RUNNER_ACCOUNT_ID"),
		SpawnReason:    getenv("CLAUDE_RUNNER_SPAWN_REASON"),
		Environment:    getenv(selfhostedv1alpha1.EnvHookEnvironment),
		Namespace:      getenv(selfhostedv1alpha1.EnvHookNamespace),
	}
	for _, req := range []struct{ name, value string }{
		{"CLAUDE_RUNNER_WORK_ORDER_FILE", in.WorkOrderFile},
		{"CLAUDE_RUNNER_ORDER_ID", in.OrderID},
		{selfhostedv1alpha1.EnvHookEnvironment, in.Environment},
		{selfhostedv1alpha1.EnvHookNamespace, in.Namespace},
	} {
		if req.value == "" {
			return Input{}, fmt.Errorf("required environment variable %s is not set", req.name)
		}
	}
	if s := getenv("CLAUDE_RUNNER_ATTEMPT"); s != "" {
		n, err := strconv.ParseInt(s, 10, 32)
		if err != nil {
			return Input{}, fmt.Errorf("CLAUDE_RUNNER_ATTEMPT is not an integer: %w", err)
		}
		in.Attempt = int32(n)
	}
	if s := getenv(selfhostedv1alpha1.EnvHookMaxConcurrentRunners); s != "" {
		n, err := strconv.ParseInt(s, 10, 32)
		if err != nil {
			return Input{}, fmt.Errorf("%s is not an integer: %w", selfhostedv1alpha1.EnvHookMaxConcurrentRunners, err)
		}
		in.MaxConcurrentRunners = int(n)
	}
	in.HookTimeoutSeconds = defaultHookTimeoutSeconds
	if s := getenv(selfhostedv1alpha1.EnvHookTimeoutSeconds); s != "" {
		n, err := strconv.ParseInt(s, 10, 32)
		if err != nil {
			return Input{}, fmt.Errorf("%s is not an integer: %w", selfhostedv1alpha1.EnvHookTimeoutSeconds, err)
		}
		if n > 0 {
			in.HookTimeoutSeconds = int(n)
		}
	}
	return in, nil
}
