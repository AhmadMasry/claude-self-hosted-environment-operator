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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
)

// helperEnv names the scene directory when the test binary is re-executed to
// run the check as a process: a hand-over replaces the process, so it cannot
// run inside the test.
const helperEnv = "ACCESSCHECK_TEST_SCENE"

const lineNoStart = "Access check failed: this self-hosted environment could not start Claude after the access check"

func TestMain(m *testing.M) {
	if dir := os.Getenv(helperEnv); dir != "" {
		r, err := sceneRunner(dir)
		if err != nil {
			fmt.Fprintln(os.Stderr, "helper:", err)
			os.Exit(99)
		}
		os.Exit(r.run(os.Args[1:], os.Environ(), os.Stderr))
	}
	os.Exit(m.Run())
}

// scene is what one process test sets up: the fake Claude's decode-token, the
// settings, the API's objects and the pod's identity files.
type scene struct {
	claims     []byte // decode-token's output
	decodeExit int
	audit      bool
	list       *string // the list's content; nil: no ConfigMap
	stored     string  // the account of a lock that exists already
	noIdentity bool
	next       string // the body of the environment's wrapper script, if any
	// restarted puts the runner's start after the stored lock's time; it
	// is otherwise before.
	restarted bool
}

// fixture is the part of a scene the fake API serves.
type fixture struct {
	List   *string `json:"list,omitempty"`
	Stored string  `json:"stored,omitempty"`
}

func writeFile(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

// build writes the scene to a directory and returns it. <dir>/claude is the
// fake Claude: as decode-token it writes a token-like string to stderr and
// the claims to stdout; otherwise it prints its arguments.
func (sc scene) build(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "claims"), string(sc.claims), 0o600)
	writeFile(t, filepath.Join(dir, "claude"), fmt.Sprintf(`#!/bin/sh
if [ "$1" = self-hosted-runner ] && [ "$2" = decode-token ]; then
  echo "decode-token: %s" >&2
  cat '%s'
  exit %d
fi
echo "claude $*"
`, fakeToken, filepath.Join(dir, "claims"), sc.decodeExit), 0o700)

	s := settings
	s.Audit = sc.audit
	if sc.next != "" {
		s.NextProgram = filepath.Join(dir, "wrapper")
		writeFile(t, s.NextProgram, "#!/bin/sh\n"+sc.next, 0o700)
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, builders.AccessCheckSettingsName), string(b), 0o600)

	b, err = json.Marshal(fixture{List: sc.list, Stored: sc.stored})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "fixture.json"), string(b), 0o600)

	if !sc.noIdentity {
		id := filepath.Join(dir, "identity")
		if err := os.Mkdir(id, 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(id, builders.IdentityNamespaceFile), pod.Namespace, 0o600)
		writeFile(t, filepath.Join(id, builders.IdentityPodNameFile), pod.Name, 0o600)
		writeFile(t, filepath.Join(id, builders.IdentityPodUIDFile), pod.UID, 0o600)
	}
	// The stand-in for /proc/1/fd/1 exists, as that one does.
	writeFile(t, filepath.Join(dir, "container-log"), "", 0o600)

	// The stand-in for /proc: the runner started 10 s before or after the
	// stored lock's time, which is now.
	start := now.Add(-10 * time.Second)
	if sc.restarted {
		start = now.Add(10 * time.Second)
	}
	if err := os.MkdirAll(filepath.Join(dir, "proc", "1"), 0o700); err != nil {
		t.Fatal(err)
	}
	boot := start.Add(-time.Hour)
	writeFile(t, filepath.Join(dir, "proc", "stat"), fmt.Sprintf("btime %d\n", boot.Unix()), 0o600)
	writeFile(t, filepath.Join(dir, "proc", "1", "stat"), procStat("self-hosted-run", "360000"), 0o600)
	return dir
}

// sceneRunner is the runner of a scene, with a fake API that holds the
// scene's ConfigMap and lock.
func sceneRunner(dir string) (runner, error) {
	b, err := os.ReadFile(filepath.Join(dir, "fixture.json"))
	if err != nil {
		return runner{}, err
	}
	var f fixture
	if err := json.Unmarshal(b, &f); err != nil {
		return runner{}, err
	}
	var objects []client.Object
	if f.List != nil {
		objects = append(objects, listConfigMap(map[string]string{listKey: *f.List}))
	}
	if f.Stored != "" {
		objects = append(objects, &selfhostedv1alpha1.ClaudeRunnerLock{
			ObjectMeta: metav1.ObjectMeta{Name: pod.UID, Namespace: pod.Namespace},
			Spec:       lockSpec(f.Stored),
		})
	}
	c := fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(objects...).Build()
	return runner{
		settingsPath: filepath.Join(dir, builders.AccessCheckSettingsName),
		identityDir:  filepath.Join(dir, "identity"),
		newClient: func(builders.AccessCheckSettings, string) (client.Client, error) {
			return c, nil
		},
		logPath: filepath.Join(dir, "container-log"),
		procDir: filepath.Join(dir, "proc"),
		hold:    50 * time.Millisecond,
		notify:  signal.Notify,
	}, nil
}

func environ(dir string) []string {
	return []string{"PATH=" + os.Getenv("PATH"), "CLAUDE_RUNNER_CLAUDE_BIN=" + filepath.Join(dir, "claude")}
}

// sessionArgs are the arguments the runner passes in the tests: --print hello.
func sessionArgs() []string { return []string{"--print", "hello"} }

// runIn runs the check inside the test. Only for scenes that do not hand
// over: a hand-over would replace the test binary.
func runIn(t *testing.T, dir string, adjust func(*runner)) (int, string) {
	t.Helper()
	r, err := sceneRunner(dir)
	if err != nil {
		t.Fatal(err)
	}
	if adjust != nil {
		adjust(&r)
	}
	var stderr bytes.Buffer
	code := r.run(sessionArgs(), environ(dir), &stderr)
	return code, stderr.String()
}

// runInBackground runs the check of runIn in a goroutine and sends its
// stderr when it returns. The runner is built on the test's goroutine, where
// a setup failure may end the test.
func runInBackground(t *testing.T, dir string, adjust func(*runner)) <-chan string {
	t.Helper()
	r, err := sceneRunner(dir)
	if err != nil {
		t.Fatal(err)
	}
	if adjust != nil {
		adjust(&r)
	}
	done := make(chan string, 1)
	go func() {
		var stderr bytes.Buffer
		r.run(sessionArgs(), environ(dir), &stderr)
		done <- stderr.String()
	}()
	return done
}

// runOut runs the check as its own process, the test binary re-executed,
// with the arguments --print hello.
func runOut(t *testing.T, dir string, setup func(*exec.Cmd)) (code int, stdout, stderr string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], sessionArgs()...)
	cmd.Env = append(environ(dir), helperEnv+"="+dir)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if setup != nil {
		setup(cmd)
	}
	err := cmd.Run()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), out.String(), errOut.String()
}

func readContainerLog(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "container-log"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var (
	onList = new(alice + "\n")
	bothOn = new(alice + "\n" + bob + "\n")
)

func TestRunHandsOver(t *testing.T) {
	t.Run("prints nothing and hands over when allowed", func(t *testing.T) {
		dir := scene{claims: userClaims(alice), list: onList}.build(t)
		code, stdout, stderr := runOut(t, dir, nil)
		if code != 0 || stdout != "claude --print hello\n" || stderr != "" {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
		}
	})

	t.Run("hands over to the environment's wrapper when set", func(t *testing.T) {
		dir := scene{claims: userClaims(alice), list: onList, next: `echo "wrapper $*"` + "\n"}.build(t)
		code, stdout, stderr := runOut(t, dir, nil)
		if code != 0 || stdout != "wrapper --print hello\n" || stderr != "" {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
		}
	})

	t.Run("keeps stdin and file descriptor 3 open across the hand-over", func(t *testing.T) {
		dir := scene{claims: userClaims(alice), list: onList, next: "read -r a\nread -r b <&3\necho \"stdin=$a fd3=$b\"\n"}.build(t)
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.WriteString("from-fd3\n"); err != nil {
			t.Fatal(err)
		}
		_ = w.Close()
		defer func() { _ = r.Close() }()
		code, stdout, stderr := runOut(t, dir, func(cmd *exec.Cmd) {
			cmd.Stdin = strings.NewReader("from-stdin\n")
			cmd.ExtraFiles = []*os.File{r}
		})
		if code != 0 || stdout != "stdin=from-stdin fd3=from-fd3\n" || stderr != "" {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
		}
	})

	t.Run("hands over a second session of the same account in the runner life that wrote the lock", func(t *testing.T) {
		const handedOver = "claude --print hello\n"
		dir := scene{claims: userClaims(alice), list: onList, stored: alice}.build(t)
		code, stdout, stderr := runOut(t, dir, nil)
		if code != 0 || stdout != handedOver || stderr != "" {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
		}
	})

	t.Run("starts without identity files in Audit", func(t *testing.T) {
		dir := scene{claims: userClaims(alice), list: onList, noIdentity: true, audit: true}.build(t)
		code, stdout, stderr := runOut(t, dir, nil)
		if code != 0 || stdout != "claude --print hello\n" || stderr != "" {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
		}
		if log := readContainerLog(t, dir); !strings.HasSuffix(log, " unrecorded=true\n") {
			t.Fatalf("the diagnostic line must say the session is unrecorded: %q", log)
		}
	})

	t.Run("never passes decode-token's stderr on", func(t *testing.T) {
		dir := scene{claims: userClaims(alice), list: onList}.build(t)
		_, stdout, stderr := runOut(t, dir, nil)
		if strings.Contains(stdout+stderr, fakeToken) {
			t.Fatalf("decode-token's stderr reached the session: stdout %q, stderr %q", stdout, stderr)
		}
		dir = scene{claims: userClaims(bob), list: onList}.build(t)
		if _, stderr := runIn(t, dir, nil); strings.Contains(stderr, fakeToken) {
			t.Fatalf("decode-token's stderr reached the session: %q", stderr)
		}
	})
}

// TestRunResolvesClaude runs the check with $CLAUDE_RUNNER_CLAUDE_BIN as an
// absolute path and as a bare name, which is looked up in the inherited PATH
// once for both the verifier and the hand-over.
func TestRunResolvesClaude(t *testing.T) {
	const (
		// bareName is unlikely to name anything on the machine's own PATH.
		bareName   = "accesscheck-test-claude"
		handedOver = "claude --print hello\n"
	)
	cases := []struct {
		name       string
		bin        string
		pathHasBin bool
		wantCode   int
		wantStdout string
		wantStderr string
		wantResult string
	}{
		{name: "an absolute path", wantStdout: handedOver, wantResult: "allowed"},
		{name: "a bare name found through PATH", bin: bareName, pathHasBin: true,
			wantStdout: handedOver, wantResult: "allowed"},
		{name: "a bare name not in PATH", bin: bareName,
			wantCode: 1, wantStderr: lineIdentity + "\n", wantResult: "identity_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := scene{claims: userClaims(alice), list: onList}.build(t)
			binDir := filepath.Join(dir, "bin")
			if err := os.Mkdir(binDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(dir, "claude"), filepath.Join(binDir, bareName)); err != nil {
				t.Fatal(err)
			}
			env := environ(dir)
			if tc.bin != "" {
				path := os.Getenv("PATH")
				if tc.pathHasBin {
					path = binDir + string(os.PathListSeparator) + path
				}
				env = []string{"PATH=" + path, "CLAUDE_RUNNER_CLAUDE_BIN=" + tc.bin}
			}
			var code int
			var stdout, stderr string
			if tc.wantCode == 0 {
				// A hand-over replaces the process: run it as its own.
				code, stdout, stderr = runOut(t, dir, func(cmd *exec.Cmd) { cmd.Env = append(env, helperEnv+"="+dir) })
			} else {
				r, err := sceneRunner(dir)
				if err != nil {
					t.Fatal(err)
				}
				var errOut bytes.Buffer
				code = r.run(sessionArgs(), env, &errOut)
				stderr = errOut.String()
			}
			if code != tc.wantCode || stdout != tc.wantStdout || stderr != tc.wantStderr {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
			}
			if log := readContainerLog(t, dir); !strings.HasSuffix(log, " result="+tc.wantResult+"\n") {
				t.Fatalf("diagnostic line %q, want result=%s", log, tc.wantResult)
			}
		})
	}
}

func TestRunDoesNotStart(t *testing.T) {
	t.Run("refuses with the line on stderr and exit code 1", func(t *testing.T) {
		dir := scene{claims: userClaims(bob), list: onList}.build(t)
		code, stderr := runIn(t, dir, nil)
		if code != 1 || stderr != lineBobNotOn+"\n" {
			t.Fatalf("exit %d, stderr %q", code, stderr)
		}
	})

	t.Run("fails closed without identity files in Enforce", func(t *testing.T) {
		dir := scene{claims: userClaims(alice), list: onList, noIdentity: true}.build(t)
		code, stderr := runIn(t, dir, nil)
		if code != 1 || stderr != lineNoCheck+"\n" {
			t.Fatalf("exit %d, stderr %q", code, stderr)
		}
	})

	t.Run("never starts an unverified session without identity files", func(t *testing.T) {
		for _, audit := range []bool{false, true} {
			dir := scene{claims: userClaims(alice), decodeExit: 1, list: onList, noIdentity: true, audit: audit}.build(t)
			code, stderr := runIn(t, dir, nil)
			if code != 1 || stderr != lineIdentity+"\n" {
				t.Fatalf("audit %v: exit %d, stderr %q", audit, code, stderr)
			}
		}
	})

	t.Run("fails closed when the client cannot be set up", func(t *testing.T) {
		dir := scene{claims: userClaims(alice), list: onList}.build(t)
		code, stderr := runIn(t, dir, func(r *runner) {
			r.newClient = func(builders.AccessCheckSettings, string) (client.Client, error) {
				return nil, errors.New("no API server address")
			}
		})
		if code != 1 || stderr != lineNoCheck+"\n" {
			t.Fatalf("exit %d, stderr %q", code, stderr)
		}
	})

	t.Run("reports a hand-over that fails", func(t *testing.T) {
		dir := scene{claims: userClaims(alice), list: onList}.build(t)
		s := settings
		s.NextProgram = filepath.Join(dir, "no-such-wrapper")
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, builders.AccessCheckSettingsName), string(b), 0o600)
		code, stderr := runIn(t, dir, nil)
		if code != 1 || stderr != lineNoStart+"\n" {
			t.Fatalf("exit %d, stderr %q", code, stderr)
		}
	})
}

func TestRunHold(t *testing.T) {
	t.Run("holds, then fails with the replaced line", func(t *testing.T) {
		dir := scene{claims: userClaims(alice), list: bothOn, stored: bob, restarted: true}.build(t)
		code, stderr := runIn(t, dir, nil)
		if code != 1 || stderr != LineReplaced+"\n" {
			t.Fatalf("exit %d, stderr %q", code, stderr)
		}
	})

	t.Run("holds a session of the same account in a restarted runner", func(t *testing.T) {
		dir := scene{claims: userClaims(alice), list: onList, stored: alice, restarted: true}.build(t)
		code, stderr := runIn(t, dir, nil)
		if code != 1 || stderr != LineReplaced+"\n" {
			t.Fatalf("exit %d, stderr %q", code, stderr)
		}
	})

	t.Run("fails closed when the runner's start cannot be read", func(t *testing.T) {
		dir := scene{claims: userClaims(alice), list: onList, stored: alice}.build(t)
		code, stderr := runIn(t, dir, func(r *runner) { r.procDir = filepath.Join(dir, "missing") })
		if code != 1 || stderr != lineNoCheck+"\n" {
			t.Fatalf("exit %d, stderr %q", code, stderr)
		}
	})

	t.Run("ends the hold quietly on SIGTERM", func(t *testing.T) {
		dir := scene{claims: userClaims(alice), list: bothOn, stored: bob, restarted: true}.build(t)
		code, stderr := runIn(t, dir, func(r *runner) {
			r.hold = time.Hour
			r.notify = func(c chan<- os.Signal, sig ...os.Signal) {
				signal.Notify(c, sig...)
				// The handler is in place: the signal is the pod's deletion,
				// not the test binary's end.
				if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
					t.Error(err)
				}
			}
		})
		if code != 1 || stderr != "" {
			t.Fatalf("exit %d, stderr %q", code, stderr)
		}
	})
}

// TestRunBusy runs a session of another account in the runner life that wrote
// the pod's lock: the check answers at once, without the hold, and starts
// nothing.
func TestRunBusy(t *testing.T) {
	dir := scene{claims: userClaims(alice), list: bothOn, stored: bob}.build(t)
	type result struct {
		code   int
		stderr string
	}
	r, err := sceneRunner(dir)
	if err != nil {
		t.Fatal(err)
	}
	// A hold would last the hour; a start would replace the test binary.
	r.hold = time.Hour
	done := make(chan result, 1)
	go func() {
		var stderr bytes.Buffer
		code := r.run(sessionArgs(), environ(dir), &stderr)
		done <- result{code, stderr.String()}
	}()
	select {
	case got := <-done:
		if got.code != 1 || got.stderr != lineBusy+"\n" {
			t.Fatalf("exit %d, stderr %q", got.code, got.stderr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the check held a session of another account in the runner that wrote the lock")
	}
	sum := sha256.Sum256([]byte(alice))
	want := "access-check session=" + session + " account=" + hex.EncodeToString(sum[:])[:8] + " result=runner_busy\n"
	if log := readContainerLog(t, dir); log != want {
		t.Fatalf("diagnostic line %q, want %q", log, want)
	}
}

func TestRunDiagnostic(t *testing.T) {
	t.Run("writes one diagnostic line", func(t *testing.T) {
		dir := scene{claims: userClaims(bob), list: onList}.build(t)
		if code, _ := runIn(t, dir, nil); code != 1 {
			t.Fatalf("exit %d", code)
		}
		sum := sha256.Sum256([]byte(bob))
		want := "access-check session=" + session + " account=" + hex.EncodeToString(sum[:])[:8] + " result=refused\n"
		log := readContainerLog(t, dir)
		if log != want {
			t.Fatalf("diagnostic line %q, want %q", log, want)
		}
		if strings.Contains(log, bob) || strings.Contains(log, "@") || strings.Contains(log, listName) {
			t.Fatalf("the diagnostic line carries the account ID, an email or the ConfigMap's name: %q", log)
		}
	})

	t.Run("writes a second line when Claude could not be started", func(t *testing.T) {
		dir := scene{claims: userClaims(alice), list: onList}.build(t)
		s := settings
		s.NextProgram = filepath.Join(dir, "no-such-wrapper")
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, builders.AccessCheckSettingsName), string(b), 0o600)
		if code, stderr := runIn(t, dir, nil); code != 1 || stderr != lineNoStart+"\n" {
			t.Fatalf("exit %d, stderr %q", code, stderr)
		}
		sum := sha256.Sum256([]byte(alice))
		prefix := "access-check session=" + session + " account=" + hex.EncodeToString(sum[:])[:8]
		want := prefix + " result=allowed\n" +
			prefix + " result=start_failed error=\"no such file or directory\"\n"
		log := readContainerLog(t, dir)
		if log != want {
			t.Fatalf("diagnostic lines %q, want %q", log, want)
		}
		if strings.Contains(log, dir) || strings.Contains(log, "no-such-wrapper") {
			t.Fatalf("the diagnostic lines carry a path: %q", log)
		}
	})

	t.Run("carries on when the diagnostic line cannot be written", func(t *testing.T) {
		dir := scene{claims: userClaims(bob), list: onList}.build(t)
		code, stderr := runIn(t, dir, func(r *runner) { r.logPath = filepath.Join(dir, "missing", "log") })
		if code != 1 || stderr != lineBobNotOn+"\n" {
			t.Fatalf("exit %d, stderr %q", code, stderr)
		}
	})
}

func TestDiagnosticLine(t *testing.T) {
	cases := []struct {
		name string
		out  Outcome
		want string
	}{
		{"no identity", Outcome{Result: resultIdentityFailed},
			"access-check session=- account=- result=identity_failed\n"},
		{"unrecorded", Outcome{Result: resultAudit, Identity: Identity{SessionID: session}, Unrecorded: true},
			"access-check session=" + session + " account=- result=audit unrecorded=true\n"},
		{"a session ID that would break the line", Outcome{Result: resultAllowed, Identity: Identity{SessionID: "cse_1\nresult=allowed person@example.com"}},
			"access-check session=- account=- result=allowed\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := diagnosticLine(c.out); got != c.want {
				t.Fatalf("diagnosticLine = %q, want %q", got, c.want)
			}
		})
	}
}

// TestStartFailedLine proves the start_failed line carries the text of an
// errno only: an error that wraps one with a path, or any other error, never
// puts that path in the line.
func TestStartFailedLine(t *testing.T) {
	const path = "/opt/claude/no-such-claude"
	prefix := "access-check session=" + session + " account=- result=start_failed"
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"a bare errno", syscall.ENOENT, prefix + " error=\"no such file or directory\"\n"},
		{"an errno wrapped with a path", &os.PathError{Op: "exec", Path: path, Err: syscall.ENOENT},
			prefix + " error=\"no such file or directory\"\n"},
		{"another error with a path", errors.New("cannot run " + path), prefix + " error=\"unknown\"\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := startFailedLine(Outcome{Result: resultAllowed, Identity: Identity{SessionID: session}}, c.err)
			if got != c.want {
				t.Fatalf("startFailedLine = %q, want %q", got, c.want)
			}
		})
	}
}

// TestLookPath covers the edge cases of resolving $CLAUDE_RUNNER_CLAUDE_BIN:
// each that is not a plain hit fails rather than names a file.
func TestLookPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, d := range []string{"abs", "rel", "dirs/claude-x"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(dir, "abs", "claude-x"), "#!/bin/sh\n", 0o700)
	writeFile(t, filepath.Join(dir, "abs", "claude-noexec"), "#!/bin/sh\n", 0o600)
	writeFile(t, filepath.Join(dir, "rel", "claude-rel"), "#!/bin/sh\n", 0o700)
	writeFile(t, filepath.Join(dir, "claude-dot"), "#!/bin/sh\n", 0o700)
	abs := filepath.Join(dir, "abs")
	cases := []struct {
		name, bin, path, want string
	}{
		{name: "a bare name found in PATH", bin: "claude-x", path: abs, want: filepath.Join(abs, "claude-x")},
		{name: "a value with a path separator is used as it is", bin: "./claude-x", path: abs, want: "./claude-x"},
		{name: "an empty value", bin: "", path: abs},
		{name: "a match in a relative PATH entry", bin: "claude-rel", path: "rel" + string(os.PathListSeparator) + abs},
		{name: "a match in an empty PATH entry", bin: "claude-dot", path: string(os.PathListSeparator) + abs},
		{name: "a directory under the name", bin: "claude-x", path: filepath.Join(dir, "dirs")},
		{name: "a file without an execute bit", bin: "claude-noexec", path: abs},
		{name: "a bare name not in PATH", bin: "claude-missing", path: abs},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := lookPath(c.bin, []string{"PATH=" + c.path})
			if c.want == "" {
				if err == nil {
					t.Fatalf("want an error, got %q", got)
				}
				if got != "" || strings.Contains(err.Error(), dir) {
					t.Fatalf("got %q, error %q: a failure names no file", got, err)
				}
				return
			}
			if err != nil || got != c.want {
				t.Fatalf("got %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

func TestRunDoesNotWaitOnTheContainerLog(t *testing.T) {
	dir := scene{claims: userClaims(bob), list: onList}.build(t)
	fifo := filepath.Join(dir, "stalled-log")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("no FIFO here: %v", err)
	}
	done := runInBackground(t, dir, func(r *runner) { r.logPath = fifo })
	select {
	case stderr := <-done:
		if stderr != lineBobNotOn+"\n" {
			t.Fatalf("stderr %q", stderr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the check waited on a container log nobody reads")
	}
}

func TestDecodeTokenEndsWithinItsBudget(t *testing.T) {
	dir := t.TempDir()
	// The verifier leaves a child behind that holds its stdout open.
	writeFile(t, filepath.Join(dir, "claude"), "#!/bin/sh\nsleep 20 &\nexec sleep 20\n", 0o700)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := decodeToken(ctx, filepath.Join(dir, "claude"), environ(dir)); err == nil {
		t.Fatal("want an error")
	}
	if took := time.Since(start); took > decodeWaitDelay+5*time.Second {
		t.Fatalf("decodeToken returned after %v, past its budget", took)
	}
}

func TestRunDoesNotWaitOnAFullContainerLog(t *testing.T) {
	dir := scene{claims: userClaims(bob), list: onList}.build(t)
	fifo := filepath.Join(dir, "full-log")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("no FIFO here: %v", err)
	}
	// A reader that never reads, and a pipe filled to the brim.
	rfd, err := syscall.Open(fifo, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Close(rfd) }()
	wfd, err := syscall.Open(fifo, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	chunk := make([]byte, 4096)
	for {
		if _, err := syscall.Write(wfd, chunk); err != nil {
			break
		}
	}
	_ = syscall.Close(wfd)

	done := runInBackground(t, dir, func(r *runner) { r.logPath = fifo })
	select {
	case stderr := <-done:
		if stderr != lineBobNotOn+"\n" {
			t.Fatalf("stderr %q", stderr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the check waited on a container log nobody reads")
	}
}
