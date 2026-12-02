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
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
)

const (
	testNS      = "claude"
	testEnvName = "platform"
	testOrder   = "order-abc"
	testSession = "session_1"
)

func envObj() *selfhostedv1alpha1.ClaudeEnvironment {
	return &selfhostedv1alpha1.ClaudeEnvironment{ObjectMeta: metav1.ObjectMeta{Name: testEnvName, Namespace: testNS, UID: "env-uid"}}
}

func input() Input {
	return Input{WorkOrderFile: "/dev/null", OrderID: testOrder, SessionID: testSession, SessionUUID: "uuid-1",
		Attempt: 1, ClientPlatform: "web_claude_ai", PrimaryRepoURL: "https://github.com/x/y", AccountID: "user_1",
		Environment: testEnvName, Namespace: testNS}
}

func newClient(objs ...client.Object) client.Client {
	return fake.NewClientBuilder().WithScheme(NewScheme()).WithObjects(objs...).Build()
}

func TestParseEnv(t *testing.T) {
	env := map[string]string{
		"CLAUDE_RUNNER_WORK_ORDER_FILE": "/tmp/wo", "CLAUDE_RUNNER_ORDER_ID": "o1", "CLAUDE_RUNNER_SESSION_ID": "s1",
		"CLAUDE_RUNNER_SESSION_UUID": "u1", "CLAUDE_RUNNER_ATTEMPT": "2", "CLAUDE_RUNNER_CLIENT_PLATFORM": "ios",
		"CLAUDE_RUNNER_PRIMARY_REPO_URL": "https://r", "CLAUDE_RUNNER_ACCOUNT_ID": "user_9", "CLAUDE_RUNNER_SPAWN_REASON": reasonRequeued,
		"CLAUDE_RUNNER_ACCOUNT_EMAIL":         "someone@example.com",
		selfhostedv1alpha1.EnvHookEnvironment: "platform", selfhostedv1alpha1.EnvHookNamespace: "claude",
		selfhostedv1alpha1.EnvHookMaxConcurrentRunners: "3",
	}
	in, err := ParseEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if in.OrderID != "o1" || in.Attempt != 2 || in.MaxConcurrentRunners != 3 || in.Namespace != "claude" || in.AccountID != "user_9" ||
		in.SpawnReason != reasonRequeued {
		t.Fatalf("parsed wrong: %+v", in)
	}
	for _, missing := range []string{"CLAUDE_RUNNER_WORK_ORDER_FILE", "CLAUDE_RUNNER_ORDER_ID", selfhostedv1alpha1.EnvHookEnvironment, selfhostedv1alpha1.EnvHookNamespace} {
		e2 := map[string]string{}
		maps.Copy(e2, env)
		delete(e2, missing)
		if _, err := ParseEnv(func(k string) string { return e2[k] }); err == nil || !strings.Contains(err.Error(), missing) {
			t.Fatalf("missing %s must error naming it, got %v", missing, err)
		}
	}
	env["CLAUDE_RUNNER_ATTEMPT"] = ""
	if in, err := ParseEnv(func(k string) string { return env[k] }); err != nil || in.Attempt != 0 {
		t.Fatalf("empty attempt must default to 0: %+v %v", in, err)
	}
	if in.HookTimeoutSeconds != 60 {
		t.Fatalf("absent hook timeout must default to 60: %d", in.HookTimeoutSeconds)
	}
	env[selfhostedv1alpha1.EnvHookTimeoutSeconds] = "45"
	if in, err := ParseEnv(func(k string) string { return env[k] }); err != nil || in.HookTimeoutSeconds != 45 {
		t.Fatalf("hook timeout must be parsed: %+v %v", in, err)
	}
}

func TestDeadline(t *testing.T) {
	cases := map[int]time.Duration{0: 50 * time.Second, 60: 50 * time.Second, 15: 5 * time.Second, 12: 5 * time.Second, 120: 110 * time.Second}
	for timeout, want := range cases {
		in := Input{HookTimeoutSeconds: timeout}
		if got := in.Deadline(); got != want {
			t.Fatalf("timeout %d: got %v want %v", timeout, got, want)
		}
	}
}

func TestRunSubmitsSecretAndRunner(t *testing.T) {
	ctx := context.Background()
	c := newClient(envObj())
	res := Run(ctx, c, input(), []byte("eyJ.fake.jwt"), "00-abc-def-01")
	if res.ExitCode != ExitSubmitted || res.Err != nil || res.Outcome != "submitted" {
		t.Fatalf("unexpected result %+v", res)
	}
	runner := &selfhostedv1alpha1.ClaudeRunner{}
	if err := c.Get(ctx, types.NamespacedName{Name: builders.RunnerName(envObj(), testOrder), Namespace: testNS}, runner); err != nil {
		t.Fatal(err)
	}
	if runner.Spec.OrderID != testOrder || runner.Spec.SessionID != testSession || runner.Spec.AccountID != "user_1" ||
		runner.Spec.WorkOrderSecretRef.Name != testOrder+"-work-order" || runner.Spec.EnvironmentRef.Name != testEnvName {
		t.Fatalf("runner spec wrong: %+v", runner.Spec)
	}
	if runner.Labels[selfhostedv1alpha1.LabelEnvironment] != testEnvName || runner.Labels[selfhostedv1alpha1.LabelOrderID] != testOrder ||
		runner.Labels[selfhostedv1alpha1.LabelSessionID] != testSession {
		t.Fatalf("runner labels wrong: %v", runner.Labels)
	}
	if runner.Annotations[selfhostedv1alpha1.AnnotationTraceparent] != "00-abc-def-01" {
		t.Fatal("traceparent annotation missing")
	}
	if len(runner.OwnerReferences) != 1 || runner.OwnerReferences[0].Kind != "ClaudeEnvironment" || runner.OwnerReferences[0].Controller == nil || !*runner.OwnerReferences[0].Controller {
		t.Fatalf("runner must be controller-owned by the environment: %+v", runner.OwnerReferences)
	}
	if runner.OwnerReferences[0].BlockOwnerDeletion != nil {
		t.Fatalf("runner owner reference must not set blockOwnerDeletion: %+v", runner.OwnerReferences)
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: testOrder + "-work-order", Namespace: testNS}, secret); err != nil {
		t.Fatal(err)
	}
	if string(secret.Data[selfhostedv1alpha1.WorkOrderSecretKey]) != "eyJ.fake.jwt" {
		t.Fatal("jwt not stored under the jwt key")
	}
	if len(secret.OwnerReferences) != 1 || secret.OwnerReferences[0].Kind != "ClaudeRunner" || secret.OwnerReferences[0].Name != builders.RunnerName(envObj(), testOrder) {
		t.Fatalf("secret must be handed to the runner: %+v", secret.OwnerReferences)
	}
	if secret.OwnerReferences[0].Controller == nil || !*secret.OwnerReferences[0].Controller || secret.OwnerReferences[0].BlockOwnerDeletion != nil {
		t.Fatalf("secret owner reference must be a controller reference without blockOwnerDeletion: %+v", secret.OwnerReferences)
	}
	if secret.Labels[selfhostedv1alpha1.LabelOrderID] != testOrder {
		t.Fatal("secret labels missing")
	}
}

func TestRunRedeliveryIsIdempotent(t *testing.T) {
	ctx := context.Background()
	c := newClient(envObj())
	first := Run(ctx, c, input(), []byte("jwt-1"), "")
	if first.ExitCode != ExitSubmitted {
		t.Fatalf("first: %+v", first)
	}
	second := Run(ctx, c, input(), []byte("jwt-2"), "")
	if second.ExitCode != ExitSubmitted || second.Outcome != "redelivered" {
		t.Fatalf("redelivery must exit 0: %+v", second)
	}
	runners := &selfhostedv1alpha1.ClaudeRunnerList{}
	if err := c.List(ctx, runners, client.InNamespace(testNS)); err != nil || len(runners.Items) != 1 {
		t.Fatalf("exactly one runner expected, got %d (%v)", len(runners.Items), err)
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: testOrder + "-work-order", Namespace: testNS}, secret); err != nil {
		t.Fatal(err)
	}
	if string(secret.Data[selfhostedv1alpha1.WorkOrderSecretKey]) != "jwt-1" {
		t.Fatal("redelivery must not overwrite the first work order")
	}
}

func TestRunEnvironmentMissingIsNonRetryable(t *testing.T) {
	res := Run(context.Background(), newClient(), input(), []byte("j"), "")
	if res.ExitCode != ExitNonRetryable || res.Err == nil {
		t.Fatalf("got %+v", res)
	}
}

func TestRunConcurrencyCap(t *testing.T) {
	ctx := context.Background()
	active := &selfhostedv1alpha1.ClaudeRunner{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: testNS,
		Labels: map[string]string{selfhostedv1alpha1.LabelEnvironment: testEnvName}},
		Spec:   selfhostedv1alpha1.ClaudeRunnerSpec{EnvironmentRef: selfhostedv1alpha1.LocalObjectRef{Name: testEnvName}, OrderID: "other", WorkOrderSecretRef: selfhostedv1alpha1.LocalObjectRef{Name: "x"}},
		Status: selfhostedv1alpha1.ClaudeRunnerStatus{Phase: selfhostedv1alpha1.RunnerRunning}}
	done := active.DeepCopy()
	done.Name, done.Spec.OrderID, done.Status.Phase = "done", "done", selfhostedv1alpha1.RunnerSucceeded

	in := input()
	in.MaxConcurrentRunners = 1
	res := Run(ctx, newClient(envObj(), active, done), in, []byte("j"), "")
	if res.ExitCode != ExitRetryable || res.Outcome != "at_capacity" {
		t.Fatalf("at cap must be retryable: %+v", res)
	}
	in.MaxConcurrentRunners = 2
	if res := Run(ctx, newClient(envObj(), active, done), in, []byte("j"), ""); res.ExitCode != ExitSubmitted {
		t.Fatalf("terminal runners must not count: %+v", res)
	}
}

func TestRunClassifiesAPIErrors(t *testing.T) {
	ctx := context.Background()
	gr := schema.GroupResource{Group: "", Resource: "secrets"}
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"timeout", apierrors.NewTimeoutError("slow", 1), ExitRetryable},
		{"too many requests", apierrors.NewTooManyRequests("busy", 1), ExitRetryable},
		{"internal", apierrors.NewInternalError(errors.New("boom")), ExitRetryable},
		{"service unavailable", apierrors.NewServiceUnavailable("down"), ExitRetryable},
		{"transport", errors.New("dial tcp: connection refused"), ExitRetryable},
		{"forbidden", apierrors.NewForbidden(gr, "x", errors.New("no")), ExitNonRetryable},
		{"invalid", apierrors.NewBadRequest("bad"), ExitNonRetryable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(NewScheme()).WithObjects(envObj()).
				WithInterceptorFuncs(interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					return tc.err
				}}).Build()
			res := Run(ctx, c, input(), []byte("j"), "")
			if res.ExitCode != tc.want {
				t.Fatalf("got %d want %d (%+v)", res.ExitCode, tc.want, res)
			}
			if Classify(tc.err) != tc.want {
				t.Fatalf("Classify mismatch")
			}
		})
	}
}

func TestWriteLogNeverPrintsSecrets(t *testing.T) {
	var buf bytes.Buffer
	in := input()
	WriteLog(&buf, in, Result{ExitCode: 2, Outcome: "error", Err: errors.New("forbidden: token eyJhbGci.x.y for someone@example.com")})
	out := buf.String()
	if !strings.HasPrefix(out, "{") || !strings.HasSuffix(strings.TrimSpace(out), "}") {
		t.Fatalf("expected one JSON line, got %q", out)
	}
	for _, leak := range []string{"eyJhbGci", "someone@example.com"} {
		if strings.Contains(out, leak) {
			t.Fatalf("log leaked %q: %s", leak, out)
		}
	}
	if !strings.Contains(out, `"orderID":"order-abc"`) || !strings.Contains(out, `"exitCode":2`) {
		t.Fatalf("log missing fields: %s", out)
	}
}

func TestRunRedeliveryAtCapacityStillExitsZero(t *testing.T) {
	ctx := context.Background()
	own := &selfhostedv1alpha1.ClaudeRunner{ObjectMeta: metav1.ObjectMeta{Name: builders.RunnerName(envObj(), testOrder), Namespace: testNS,
		Labels: map[string]string{selfhostedv1alpha1.LabelEnvironment: testEnvName}},
		Spec:   selfhostedv1alpha1.ClaudeRunnerSpec{EnvironmentRef: selfhostedv1alpha1.LocalObjectRef{Name: testEnvName}, OrderID: testOrder, WorkOrderSecretRef: selfhostedv1alpha1.LocalObjectRef{Name: testOrder + "-work-order"}},
		Status: selfhostedv1alpha1.ClaudeRunnerStatus{Phase: selfhostedv1alpha1.RunnerRunning}}
	c := newClient(envObj(), own)
	in := input()
	in.MaxConcurrentRunners = 1
	res := Run(ctx, c, in, []byte("j"), "")
	if res.ExitCode != ExitSubmitted || res.Outcome != "redelivered" {
		t.Fatalf("redelivery at cap must exit 0: %+v", res)
	}
	secrets := &corev1.SecretList{}
	if err := c.List(ctx, secrets, client.InNamespace(testNS)); err != nil || len(secrets.Items) != 0 {
		t.Fatalf("redelivery must create nothing, got %d secrets (%v)", len(secrets.Items), err)
	}
}

func TestRunNonRetryableRunnerCreateDeletesSecret(t *testing.T) {
	ctx := context.Background()
	gr := schema.GroupResource{Group: "x", Resource: "clauderunners"}
	c := fake.NewClientBuilder().WithScheme(NewScheme()).WithObjects(envObj()).
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*selfhostedv1alpha1.ClaudeRunner); ok {
				return apierrors.NewForbidden(gr, testOrder, errors.New("no"))
			}
			return cl.Create(ctx, obj, opts...)
		}}).Build()
	res := Run(ctx, c, input(), []byte("j"), "")
	if res.ExitCode != ExitNonRetryable {
		t.Fatalf("got %+v", res)
	}
	err := c.Get(ctx, types.NamespacedName{Name: testOrder + "-work-order", Namespace: testNS}, &corev1.Secret{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("work-order Secret must be deleted, got %v", err)
	}
}

func TestRunPatchFailureWarnsAndRedactsInLog(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(NewScheme()).WithObjects(envObj()).
		WithInterceptorFuncs(interceptor.Funcs{Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return errors.New("denied for someone@example.com")
		}}).Build()
	res := Run(ctx, c, input(), []byte("j"), "")
	if res.ExitCode != ExitSubmitted || res.Warning == "" {
		t.Fatalf("patch failure must warn but exit 0: %+v", res)
	}
	var buf bytes.Buffer
	WriteLog(&buf, input(), res)
	out := buf.String()
	if !strings.Contains(out, `"warning"`) || !strings.Contains(out, "[redacted]") || strings.Contains(out, "someone@example.com") {
		t.Fatalf("warning must be logged redacted: %s", out)
	}
}

func TestRedactsBareJWTHeader(t *testing.T) {
	out := Redact("token eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9 rejected")
	if strings.Contains(out, "eyJhbGci") || !strings.Contains(out, "[redacted]") {
		t.Fatalf("a bare JWT header segment must be redacted: %q", out)
	}
}

func TestRunLabelsSecretAndRunnerIndependently(t *testing.T) {
	ctx := context.Background()
	c := newClient(envObj())
	in := input()
	in.OrderID = strings.Repeat("o", 70)
	if res := Run(ctx, c, in, []byte("j"), ""); res.ExitCode != ExitSubmitted {
		t.Fatalf("got %+v", res)
	}
	want := map[string]string{
		selfhostedv1alpha1.LabelEnvironment: testEnvName,
		selfhostedv1alpha1.LabelOrderID:     selfhostedv1alpha1.LabelValue(in.OrderID),
		selfhostedv1alpha1.LabelSessionID:   testSession,
	}
	runner := &selfhostedv1alpha1.ClaudeRunner{}
	if err := c.Get(ctx, types.NamespacedName{Name: builders.RunnerName(envObj(), in.OrderID), Namespace: testNS}, runner); err != nil {
		t.Fatal(err)
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: in.OrderID + "-work-order", Namespace: testNS}, secret); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(runner.Labels, want) {
		t.Fatalf("runner labels %v, want %v", runner.Labels, want)
	}
	if !maps.Equal(secret.Labels, want) {
		t.Fatalf("secret labels %v, want %v", secret.Labels, want)
	}
}

const (
	accessListName   = "platform-access"
	listedAccount    = "user_1" // the account input() carries
	outcomeSubmitted = "submitted"
	outcomeDenied    = "denied"
)

func envWithAccessList(mode selfhostedv1alpha1.AuthorizationMode) *selfhostedv1alpha1.ClaudeEnvironment {
	env := envObj()
	env.Spec.Authorization = &selfhostedv1alpha1.AuthorizationSpec{Mode: mode, AllowedAccountsFrom: selfhostedv1alpha1.AccountListSource{
		ConfigMapKeyRef: selfhostedv1alpha1.ConfigMapKeyRef{Name: accessListName, Key: "accounts"}}}
	return env
}

func accessList(accounts string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: accessListName, Namespace: testNS}, Data: map[string]string{"accounts": accounts}}
}

// spawned counts the ClaudeRunners and Secrets in the test namespace.
func spawned(t *testing.T, c client.Client) int {
	t.Helper()
	runners, secrets := &selfhostedv1alpha1.ClaudeRunnerList{}, &corev1.SecretList{}
	if err := c.List(context.Background(), runners, client.InNamespace(testNS)); err != nil {
		t.Fatal(err)
	}
	if err := c.List(context.Background(), secrets, client.InNamespace(testNS)); err != nil {
		t.Fatal(err)
	}
	return len(runners.Items) + len(secrets.Items)
}

func TestRunAccessList(t *testing.T) {
	const enforce, audit = selfhostedv1alpha1.AuthorizationEnforce, selfhostedv1alpha1.AuthorizationAudit
	cases := []struct {
		name          string
		mode          selfhostedv1alpha1.AuthorizationMode
		list          *corev1.ConfigMap
		account       string
		exit          int
		outcome       string
		authorization string
		message       string
	}{
		{"listed account", enforce, accessList("user_1 # lead\nuser_2\n"), listedAccount, ExitSubmitted, outcomeSubmitted, AuthorizationAllowed, ""},
		{"account not listed", enforce, accessList("user_2\n"), listedAccount, ExitNonRetryable, outcomeDenied, AuthorizationDenied, "account user_1 is not on"},
		{"an unset mode enforces", "", accessList("user_2\n"), listedAccount, ExitNonRetryable, outcomeDenied, AuthorizationDenied, "account user_1 is not on"},
		{"no account ID", enforce, accessList("user_1\n"), "", ExitNonRetryable, outcomeDenied, AuthorizationDenied, "no user account ID"},
		{"empty list", enforce, accessList(""), listedAccount, ExitNonRetryable, outcomeDenied, AuthorizationDenied, "is not on"},
		{"missing list", enforce, nil, listedAccount, ExitNonRetryable, outcomeDenied, AuthorizationDenied, "access list is unavailable"},
		{"audit lets an unlisted account through", audit, accessList("user_2\n"), listedAccount, ExitSubmitted, outcomeSubmitted, AuthorizationAuditDenied, ""},
		{"audit lets everyone through without a list", audit, nil, listedAccount, ExitSubmitted, outcomeSubmitted, AuthorizationAuditDenied, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objs := []client.Object{envWithAccessList(tc.mode)}
			if tc.list != nil {
				objs = append(objs, tc.list)
			}
			c := newClient(objs...)
			in := input()
			in.AccountID = tc.account
			res := Run(context.Background(), c, in, []byte("eyJ.fake.jwt"), "")
			if res.ExitCode != tc.exit || res.Outcome != tc.outcome || res.Authorization != tc.authorization {
				t.Fatalf("got %+v", res)
			}
			if tc.exit == ExitSubmitted {
				if n := spawned(t, c); n != 2 {
					t.Fatalf("an allowed session must get its Secret and ClaudeRunner, found %d objects", n)
				}
				return
			}
			if res.Err == nil || !strings.Contains(res.Err.Error(), tc.message) {
				t.Fatalf("the creator must be told why: %v", res.Err)
			}
			if n := spawned(t, c); n != 0 {
				t.Fatalf("a refused session must create nothing, found %d objects", n)
			}
		})
	}
}

func TestRunAccessListAppliesToRedelivery(t *testing.T) {
	ctx := context.Background()
	env := envWithAccessList(selfhostedv1alpha1.AuthorizationEnforce)
	list := accessList("user_1\n")
	c := newClient(env, list)
	if res := Run(ctx, c, input(), []byte("j"), ""); res.ExitCode != ExitSubmitted {
		t.Fatalf("got %+v", res)
	}
	list.Data["accounts"] = "user_2\n"
	if err := c.Update(ctx, list); err != nil {
		t.Fatal(err)
	}
	res := Run(ctx, c, input(), []byte("j"), "")
	if res.ExitCode != ExitNonRetryable || res.Outcome != outcomeDenied {
		t.Fatalf("a redelivery for an account taken off the list must be refused: %+v", res)
	}
}

// unreadableList is a client whose reads of ConfigMaps fail with err.
func unreadableList(err error, objs ...client.Object) client.Client {
	return fake.NewClientBuilder().WithScheme(NewScheme()).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, w client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok {
				return err
			}
			return w.Get(ctx, key, obj, opts...)
		}}).Build()
}

func TestRunAccessListReadFailureIsRetried(t *testing.T) {
	gr := schema.GroupResource{Resource: "configmaps"}
	for name, err := range map[string]error{
		// The orchestrator Role answers Forbidden until it has caught up with a
		// change of the list's name: the request must come back, not end the session.
		"forbidden": apierrors.NewForbidden(gr, accessListName, errors.New("no")),
		"timeout":   apierrors.NewTimeoutError("slow", 1),
	} {
		t.Run(name, func(t *testing.T) {
			c := unreadableList(err, envWithAccessList(""), accessList("user_1\n"))
			res := Run(context.Background(), c, input(), []byte("j"), "")
			if res.ExitCode != ExitRetryable || res.Outcome != "error" || res.Authorization != "" {
				t.Fatalf("a list that cannot be read is a retry, never a verdict: %+v", res)
			}
			if n := spawned(t, c); n != 0 {
				t.Fatalf("a list that cannot be read must spawn nothing, found %d objects", n)
			}
		})
	}
}

func TestRunAuditModeNeverHoldsASessionBack(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, accessListName, errors.New("no"))
	c := unreadableList(forbidden, envWithAccessList(selfhostedv1alpha1.AuthorizationAudit), accessList("user_2\n"))
	res := Run(context.Background(), c, input(), []byte("j"), "")
	if res.ExitCode != ExitSubmitted || res.Authorization != "" || !strings.Contains(res.Warning, "could not read the access list") {
		t.Fatalf("audit mode must spawn and warn when the list cannot be read: %+v", res)
	}
	if n := spawned(t, c); n != 2 {
		t.Fatalf("want the Secret and the ClaudeRunner, found %d objects", n)
	}
}

func TestWriteLogRecordsTheAccessDecision(t *testing.T) {
	var buf bytes.Buffer
	in := input()
	WriteLog(&buf, in, Result{ExitCode: ExitNonRetryable, Outcome: outcomeDenied, Authorization: AuthorizationDenied, Err: errors.New("account user_1 is not on the list")})
	for _, want := range []string{`"accountID":"user_1"`, `"authorization":"denied"`, `"outcome":"denied"`} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("log misses %s: %s", want, buf.String())
		}
	}
	buf.Reset()
	const email = "creator@example.org"
	in.AccountID = email
	WriteLog(&buf, in, Result{Outcome: outcomeSubmitted})
	if strings.Contains(buf.String(), email) || strings.Contains(buf.String(), `"authorization"`) {
		t.Fatalf("an email must never be logged, and no verdict without an access list: %s", buf.String())
	}
}

const (
	reasonSessionCreated = "session_created"
	reasonRequeued       = "requeued"
	outcomeRedelivered   = "redelivered"
	inSession            = selfhostedv1alpha1.RefusalInSession
)

// envRefusingInSession enforces an access list and delivers refusals in the session.
func envRefusingInSession() *selfhostedv1alpha1.ClaudeEnvironment {
	env := envWithAccessList(selfhostedv1alpha1.AuthorizationEnforce)
	env.Spec.Authorization.Refusal = inSession
	return env
}

// activeRunner is a runner of the test environment that has not finished.
func activeRunner(name string, refused bool) *selfhostedv1alpha1.ClaudeRunner {
	return &selfhostedv1alpha1.ClaudeRunner{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS, Labels: map[string]string{selfhostedv1alpha1.LabelEnvironment: testEnvName}},
		Spec: selfhostedv1alpha1.ClaudeRunnerSpec{EnvironmentRef: selfhostedv1alpha1.LocalObjectRef{Name: testEnvName}, OrderID: name,
			Refused: refused, WorkOrderSecretRef: selfhostedv1alpha1.LocalObjectRef{Name: name + "-work-order"}},
		Status: selfhostedv1alpha1.ClaudeRunnerStatus{Phase: selfhostedv1alpha1.RunnerRunning},
	}
}

// orderRunner is the ClaudeRunner the hook created for the test order: a
// refusal runner, a standby runner or an ordinary one.
func orderRunner(t *testing.T, c client.Client) *selfhostedv1alpha1.ClaudeRunner {
	t.Helper()
	runner := &selfhostedv1alpha1.ClaudeRunner{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: builders.RunnerName(envObj(), testOrder), Namespace: testNS}, runner); err != nil {
		t.Fatal(err)
	}
	return runner
}

func TestRunRefusesInSession(t *testing.T) {
	cases := []struct {
		name, reason string
		refusal      selfhostedv1alpha1.AuthorizationRefusal
		wantRunner   bool
	}{
		{"new session", reasonSessionCreated, inSession, true},
		{"new message to a blocked session", reasonRequeued, inSession, true},
		{"new message to a paused session", "resumed", inSession, true},
		{"runner lost, as when its account left the list", "runner_lost", inSession, true},
		{"Anthropic's retry after the refusal runner reported", "runner_reported_failure", inSession, false},
		{"standby request", "prewarm", inSession, false},
		{"a reason this version does not know", "something_new", inSession, false},
		{"no reason passed", "", inSession, false},
		{"refusal at spawn", reasonSessionCreated, selfhostedv1alpha1.RefusalAtSpawn, false},
		{"refusal unset", reasonSessionCreated, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := envRefusingInSession()
			env.Spec.Authorization.Refusal = tc.refusal
			c := newClient(env, accessList("user_2\n"))
			in := input()
			in.SpawnReason = tc.reason
			res := Run(context.Background(), c, in, []byte("eyJ.fake.jwt"), "")
			if res.Authorization != AuthorizationDenied {
				t.Fatalf("the account is refused either way: %+v", res)
			}
			if !tc.wantRunner {
				if res.ExitCode != ExitNonRetryable || res.Outcome != outcomeDenied || res.Refused || res.Err == nil {
					t.Fatalf("want a refusal in the hook: %+v", res)
				}
				if n := spawned(t, c); n != 0 {
					t.Fatalf("a refusal in the hook must create nothing, found %d objects", n)
				}
				return
			}
			if res.ExitCode != ExitSubmitted || res.Outcome != outcomeSubmitted || !res.Refused || res.Err != nil {
				t.Fatalf("want a refusal runner: %+v", res)
			}
			if runner := orderRunner(t, c); !runner.Spec.Refused || runner.Spec.AccountID != listedAccount {
				t.Fatalf("the runner must be marked refused and carry the account: %+v", runner.Spec)
			}
			if n := spawned(t, c); n != 2 {
				t.Fatalf("want the work-order Secret and the refusal runner, found %d objects", n)
			}
		})
	}
}

func TestRunInSessionRefusalLeavesAllowedAndAuditedSessionsAlone(t *testing.T) {
	in := input()
	in.SpawnReason = reasonSessionCreated

	c := newClient(envRefusingInSession(), accessList("user_1\n"))
	if res := Run(context.Background(), c, in, []byte("j"), ""); res.ExitCode != ExitSubmitted || res.Refused || res.Authorization != AuthorizationAllowed {
		t.Fatalf("a listed account gets an ordinary runner: %+v", res)
	}
	if orderRunner(t, c).Spec.Refused {
		t.Fatal("a listed account's runner must not be marked refused")
	}

	audit := envRefusingInSession()
	audit.Spec.Authorization.Mode = selfhostedv1alpha1.AuthorizationAudit
	c = newClient(audit, accessList("user_2\n"))
	if res := Run(context.Background(), c, in, []byte("j"), ""); res.ExitCode != ExitSubmitted || res.Refused || res.Authorization != AuthorizationAuditDenied {
		t.Fatalf("audit mode refuses nobody, in the session or elsewhere: %+v", res)
	}
}

func TestRunRefusalRunnersHaveTheirOwnBound(t *testing.T) {
	ctx := context.Background()
	in := input()
	in.SpawnReason = reasonSessionCreated

	objs := make([]client.Object, 0, maxRefusalRunners+3)
	objs = append(objs, envRefusingInSession(), accessList("user_2\n"))
	for i := range maxRefusalRunners - 1 {
		objs = append(objs, activeRunner(fmt.Sprintf("refusal-%d", i), true))
	}
	// Neither a finished refusal runner nor an ordinary one takes a refusal slot.
	done := activeRunner("refusal-done", true)
	done.Status.Phase = selfhostedv1alpha1.RunnerFailed
	objs = append(objs, done, activeRunner("ordinary", false))
	c := newClient(objs...)
	if res := Run(ctx, c, in, []byte("j"), ""); res.ExitCode != ExitSubmitted || !res.Refused {
		t.Fatalf("the last free slot must be used: %+v", res)
	}

	in.OrderID = "order-next"
	res := Run(ctx, c, in, []byte("j"), "")
	if res.ExitCode != ExitNonRetryable || res.Outcome != outcomeDenied || res.Refused || !strings.Contains(res.Warning, "refusal runners are active") {
		t.Fatalf("with every slot taken the refusal falls back to the hook: %+v", res)
	}
	if err := c.Get(ctx, types.NamespacedName{Name: builders.RunnerName(envObj(), "order-next"), Namespace: testNS}, &selfhostedv1alpha1.ClaudeRunner{}); !apierrors.IsNotFound(err) {
		t.Fatalf("no runner may be created beyond the bound: %v", err)
	}
}

func TestRunAnswersTheLossOfARunnerOncePerSession(t *testing.T) {
	ctx := context.Background()
	in := input()
	in.SpawnReason = "runner_lost"

	// A session stopped because its account left the list: its runner was an
	// ordinary one, and so is the refusal runner of another session.
	stopped := activeRunner("stopped", false)
	stopped.Spec.SessionID, stopped.Status.Phase = testSession, selfhostedv1alpha1.RunnerFailed
	other := activeRunner("other-refusal", true)
	other.Spec.SessionID = "session_other"
	c := newClient(envRefusingInSession(), accessList("user_2\n"), stopped, other)
	if res := Run(ctx, c, in, []byte("j"), ""); res.ExitCode != ExitSubmitted || !res.Refused {
		t.Fatalf("the person must be shown why the session ended: %+v", res)
	}

	// The refusal runner itself is lost: answering that with another would repeat.
	in.OrderID = "order-after-loss"
	res := Run(ctx, c, in, []byte("j"), "")
	if res.ExitCode != ExitNonRetryable || res.Outcome != outcomeDenied || res.Refused || !strings.Contains(res.Warning, "refusal runner was lost") {
		t.Fatalf("a lost refusal runner must be answered in the hook: %+v", res)
	}

	// A new message in that session is the person acting again.
	in.OrderID, in.SpawnReason = "order-new-message", reasonRequeued
	if res := Run(ctx, c, in, []byte("j"), ""); res.ExitCode != ExitSubmitted || !res.Refused {
		t.Fatalf("a new message gets a refusal runner again: %+v", res)
	}
}

func TestRunRefusalRunnersTakeNoSlotFromAllowedSessions(t *testing.T) {
	in := input()
	in.MaxConcurrentRunners = 1
	c := newClient(envRefusingInSession(), accessList("user_1\n"), activeRunner("refusal-0", true))
	if res := Run(context.Background(), c, in, []byte("j"), ""); res.ExitCode != ExitSubmitted || res.Refused {
		t.Fatalf("a refusal runner must not count towards maxConcurrentRunners: %+v", res)
	}

	// And a refusal does not wait for capacity: it has its own bound.
	in = input()
	in.MaxConcurrentRunners, in.SpawnReason = 1, reasonSessionCreated
	c = newClient(envRefusingInSession(), accessList("user_2\n"), activeRunner("ordinary", false))
	if res := Run(context.Background(), c, in, []byte("j"), ""); res.ExitCode != ExitSubmitted || !res.Refused {
		t.Fatalf("a full environment must still refuse in the session: %+v", res)
	}
}

func TestRunRedeliveryOfARefusedOrder(t *testing.T) {
	ctx := context.Background()
	in := input()
	in.SpawnReason = reasonSessionCreated
	c := newClient(envRefusingInSession(), accessList("user_2\n"))
	if res := Run(ctx, c, in, []byte("j"), ""); res.ExitCode != ExitSubmitted || !res.Refused {
		t.Fatalf("got %+v", res)
	}
	res := Run(ctx, c, in, []byte("j"), "")
	if res.ExitCode != ExitSubmitted || res.Outcome != outcomeRedelivered || !res.Refused || res.Authorization != AuthorizationDenied {
		t.Fatalf("a redelivered refused order must find its refusal runner: %+v", res)
	}
	if n := spawned(t, c); n != 2 {
		t.Fatalf("a redelivery must not create a second runner, found %d objects", n)
	}
}

func TestRunRefusalFallsBackToTheHookWhenRunnersCannotBeCounted(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "clauderunners"}, "", errors.New("no"))
	c := fake.NewClientBuilder().WithScheme(NewScheme()).WithObjects(envRefusingInSession(), accessList("user_2\n")).
		WithInterceptorFuncs(interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return forbidden
		}}).Build()
	in := input()
	in.SpawnReason = reasonSessionCreated
	res := Run(context.Background(), c, in, []byte("j"), "")
	if res.ExitCode != ExitNonRetryable || res.Outcome != outcomeDenied || !strings.Contains(res.Warning, "could not count refusal runners") {
		t.Fatalf("the verdict stands, delivered by the hook: %+v", res)
	}
	key := types.NamespacedName{Name: builders.RunnerName(envObj(), testOrder), Namespace: testNS}
	if err := c.Get(context.Background(), key, &selfhostedv1alpha1.ClaudeRunner{}); !apierrors.IsNotFound(err) {
		t.Fatalf("no runner may be created: %v", err)
	}
}

func TestWriteLogRecordsHowARefusalWasDelivered(t *testing.T) {
	in := input()
	in.SpawnReason = reasonSessionCreated
	for want, res := range map[string]Result{
		`"refusal":"session"`: {ExitCode: ExitSubmitted, Outcome: outcomeSubmitted, Authorization: AuthorizationDenied, Refused: true},
		`"refusal":"hook"`:    {ExitCode: ExitNonRetryable, Outcome: outcomeDenied, Authorization: AuthorizationDenied, Err: errors.New("no")},
	} {
		var buf bytes.Buffer
		WriteLog(&buf, in, res)
		for _, field := range []string{want, `"spawnReason":"session_created"`, `"authorization":"denied"`} {
			if !strings.Contains(buf.String(), field) {
				t.Fatalf("log misses %s: %s", field, buf.String())
			}
		}
	}
	var buf bytes.Buffer
	WriteLog(&buf, input(), Result{ExitCode: ExitSubmitted, Outcome: outcomeSubmitted, Authorization: AuthorizationAllowed})
	if strings.Contains(buf.String(), `"refusal"`) || strings.Contains(buf.String(), `"spawnReason"`) {
		t.Fatalf("an allowed session without a reason logs neither field: %s", buf.String())
	}
}

const (
	reasonPrewarm   = "prewarm"
	exampleAccount  = "user_01EXAMPLE0000000000000001"
	unlistedAccount = "user_01EXAMPLE0000000000000002"
	exampleSession  = "cse_01EXAMPLE0000000000000001"
)

// warmPool is an environment that enforces an access list and keeps minIdle
// standby runners.
func warmPool(minIdle int32) *selfhostedv1alpha1.ClaudeEnvironment {
	env := envWithAccessList(selfhostedv1alpha1.AuthorizationEnforce)
	env.Spec.OnDemand = &selfhostedv1alpha1.OnDemandSpec{Orchestrator: selfhostedv1alpha1.OrchestratorSpec{MinIdle: minIdle}}
	return env
}

// prewarmInput is a pre-warm request: no session and no account yet.
func prewarmInput() Input {
	in := input()
	in.SessionID, in.SessionUUID, in.AccountID, in.SpawnReason = "", "", "", reasonPrewarm
	return in
}

func TestRunLetsAPrewarmRequestOfAProtectedWarmPoolThrough(t *testing.T) {
	cases := []struct {
		name    string
		env     *selfhostedv1alpha1.ClaudeEnvironment
		list    *corev1.ConfigMap
		edit    func(*Input)
		standby bool
	}{
		{"lets a pre-warm request through on a warm pool", warmPool(1), accessList(exampleAccount + "\n"), func(*Input) {}, true},
		{"does so without reading the list", warmPool(1), nil, func(*Input) {}, true},
		{"refuses an agent session as before", warmPool(1), accessList(exampleAccount + "\n"),
			func(in *Input) { in.SpawnReason = reasonSessionCreated }, false},
		{"refuses a pre-warm request without a pool", warmPool(0), accessList(exampleAccount + "\n"), func(*Input) {}, false},
		{"checks a pre-warm request that names an account", warmPool(1), accessList(exampleAccount + "\n"),
			func(in *Input) { in.AccountID = unlistedAccount }, false},
		{"checks a pre-warm request that names a session", warmPool(1), accessList(exampleAccount + "\n"),
			func(in *Input) { in.SessionID = exampleSession }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			objs := []client.Object{tc.env}
			if tc.list != nil {
				objs = append(objs, tc.list)
			}
			c := newClient(objs...)
			in := prewarmInput()
			tc.edit(&in)
			res := Run(context.Background(), c, in, []byte("eyJ.fake.jwt"), "")
			if !tc.standby {
				if res.ExitCode != ExitNonRetryable || res.Outcome != outcomeDenied || res.Authorization != AuthorizationDenied || res.Standby {
					t.Fatalf("want a refusal in the hook: %+v", res)
				}
				if n := spawned(t, c); n != 0 {
					t.Fatalf("a refused request must create nothing, found %d objects", n)
				}
				return
			}
			if res.ExitCode != ExitSubmitted || res.Outcome != outcomeSubmitted || res.Authorization != "" || !res.Standby || res.Err != nil {
				t.Fatalf("want a standby runner: %+v", res)
			}
			if runner := orderRunner(t, c); !runner.Spec.Standby || runner.Spec.Refused || runner.Spec.AccountID != "" {
				t.Fatalf("the runner must be marked standby: %+v", runner.Spec)
			}
			res = Run(context.Background(), c, in, []byte("eyJ.fake.jwt"), "")
			if res.ExitCode != ExitSubmitted || res.Outcome != outcomeRedelivered || !res.Standby {
				t.Fatalf("a redelivered pre-warm order must find its standby runner: %+v", res)
			}
		})
	}
}

func TestRunMarksNothingStandbyWithoutAnAccessList(t *testing.T) {
	env := envObj()
	env.Spec.OnDemand = &selfhostedv1alpha1.OnDemandSpec{Orchestrator: selfhostedv1alpha1.OrchestratorSpec{MinIdle: 1}}
	c := newClient(env)
	res := Run(context.Background(), c, prewarmInput(), []byte("eyJ.fake.jwt"), "")
	if res.ExitCode != ExitSubmitted || res.Standby || res.Authorization != "" {
		t.Fatalf("want an ordinary runner: %+v", res)
	}
	if orderRunner(t, c).Spec.Standby {
		t.Fatal("a pool without an access list needs no access check")
	}
}

func TestWriteLogRecordsAStandbyRequest(t *testing.T) {
	var buf bytes.Buffer
	WriteLog(&buf, prewarmInput(), Result{ExitCode: ExitSubmitted, Outcome: outcomeSubmitted, Standby: true})
	for _, want := range []string{`"standby":true`, `"spawnReason":"prewarm"`} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("log misses %s: %s", want, buf.String())
		}
	}
	buf.Reset()
	WriteLog(&buf, input(), Result{ExitCode: ExitSubmitted, Outcome: outcomeSubmitted, Authorization: AuthorizationAllowed})
	if strings.Contains(buf.String(), `"standby"`) {
		t.Fatalf("only a standby request logs the field: %s", buf.String())
	}
}

func TestRunChecksAPrewarmRequestThatCarriesASessionUUID(t *testing.T) {
	c := newClient(warmPool(1), accessList(exampleAccount+"\n"))
	in := prewarmInput()
	in.SessionUUID = "uuid-1"
	res := Run(context.Background(), c, in, []byte("eyJ.fake.jwt"), "")
	if res.ExitCode != ExitNonRetryable || res.Outcome != outcomeDenied || res.Authorization != AuthorizationDenied || res.Standby {
		t.Fatalf("want a refusal in the hook: %+v", res)
	}
	if n := spawned(t, c); n != 0 {
		t.Fatalf("a refused request must create nothing, found %d objects", n)
	}
}

// A fixed fleet with an access list has no onDemand section: a pre-warm
// request for it is checked against the list like any other, never taken for
// a standby request.
func TestRunChecksAPrewarmRequestOfAFixedFleet(t *testing.T) {
	env := envWithAccessList(selfhostedv1alpha1.AuthorizationEnforce)
	env.Spec.Fixed = &selfhostedv1alpha1.FixedFleetSpec{}
	c := newClient(env, accessList(exampleAccount+"\n"))
	res := Run(context.Background(), c, prewarmInput(), []byte("eyJ.fake.jwt"), "")
	if res.ExitCode != ExitNonRetryable || res.Outcome != outcomeDenied || res.Authorization != AuthorizationDenied || res.Standby {
		t.Fatalf("want a refusal in the hook: %+v", res)
	}
	if n := spawned(t, c); n != 0 {
		t.Fatalf("a refused request must create nothing, found %d objects", n)
	}
}
