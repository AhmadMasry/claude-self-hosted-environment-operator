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
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/authz"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
)

const (
	lineNotStarted = "Access check failed: this self-hosted environment could not start Claude after the access check"

	// checkBudget covers every step before the hand-over: decode, list, lock.
	checkBudget = 30 * time.Second
	// holdDuration is how long a pod that is being replaced waits to be
	// deleted before it fails the session.
	holdDuration = 60 * time.Second
	// decodeWaitDelay is how long the verifier's output may stay open after
	// the budget has killed it, for instance by a child it left behind.
	decodeWaitDelay = 2 * time.Second
	// diagnosticWriteTimeout bounds the write of the diagnostic line.
	diagnosticWriteTimeout = time.Second
	// containerLog is the runner's stdout, which is the container's log.
	containerLog = "/proc/1/fd/1"

	claudeBinEnv = "CLAUDE_RUNNER_CLAUDE_BIN"

	// resultStartFailed is the result of a second diagnostic line, written
	// when the hand-over to a session the check let start fails.
	resultStartFailed = "start_failed"
)

// diagnosticSessionID is what a session ID may look like in the diagnostic
// line; anything else is printed as "-", so the line stays one line.
var diagnosticSessionID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,253}$`)

// runner is Run with its surroundings as fields, so that tests can replace
// them.
type runner struct {
	settingsPath string
	identityDir  string
	newClient    func(s builders.AccessCheckSettings, identityDir string) (client.Client, error)
	logPath      string
	procDir      string
	hold         time.Duration
	notify       func(c chan<- os.Signal, sig ...os.Signal)
}

// Run is the access check's entry point. Anthropic's runner starts it in
// place of Claude with Claude's arguments. When the session may start it
// does not return: the process becomes the next program, with the same
// arguments, environment and file descriptors. Otherwise it writes one line
// to stderr, which the person sees, and returns the exit code.
func Run(args, environ []string, stderr io.Writer) int {
	// Nothing but the check's one line may reach stderr.
	klog.SetLogger(logr.Discard())
	ctrllog.SetLogger(logr.Discard())

	r := runner{
		identityDir: builders.AccessCheckIdentityPath,
		newClient:   newClient,
		logPath:     containerLog,
		procDir:     procRoot,
		hold:        holdDuration,
		notify:      signal.Notify,
	}
	if self, err := os.Executable(); err == nil {
		r.settingsPath = filepath.Join(filepath.Dir(self), builders.AccessCheckSettingsName)
	}
	return r.run(args, environ, stderr)
}

func (r runner) run(args, environ []string, stderr io.Writer) int {
	// A setup step that fails makes the list read and the lock write fail, not
	// the check: the token is still verified first, and Check then decides by
	// the mode. Settings that cannot be read leave the zero settings, which
	// are Enforce mode, so that check never starts a session and never needs
	// the NextProgram they would have named. A pod identity or API client
	// that cannot be set up starts the session only in Audit mode, unrecorded.
	s, setupErr := readSettings(r.settingsPath)
	var pod PodIdentity
	var c client.Client
	if setupErr == nil {
		pod, setupErr = ReadPodIdentity(r.identityDir)
	}
	if setupErr == nil {
		c, setupErr = r.newClient(s, r.identityDir)
	}

	// Claude is resolved once, for the verifier and for the hand-over. When
	// it cannot be, the identity cannot be verified and nothing starts.
	claude, claudeErr := lookPath(lookupEnv(environ, claudeBinEnv), environ)

	ctx, cancel := context.WithTimeout(context.Background(), checkBudget)
	out := Check(ctx, s, pod, Deps{
		Decode: func(ctx context.Context) ([]byte, error) {
			if claudeErr != nil {
				return nil, claudeErr
			}
			return decodeToken(ctx, claude, environ)
		},
		ReadList: func(ctx context.Context) (*authz.AccessList, error) {
			if setupErr != nil {
				return nil, setupErr
			}
			return ReadList(ctx, c, pod.Namespace, s)
		},
		EnsureLock: func(ctx context.Context, want selfhostedv1alpha1.ClaudeRunnerLockSpec) (selfhostedv1alpha1.ClaudeRunnerLockSpec, error) {
			if setupErr != nil {
				return selfhostedv1alpha1.ClaudeRunnerLockSpec{}, setupErr
			}
			return EnsureLock(ctx, c, pod, s.Environment, want)
		},
		Now: time.Now,
		// PID 1 is the runner, or the init that started it: either way it
		// started when the container did.
		RunnerStart:      func() (time.Time, error) { return runnerStart(r.procDir) },
		RunnerStartTicks: func() (int64, error) { return runnerStartTicks(r.procDir) },
	})
	cancel()

	r.writeDiagnostic(diagnosticLine(out))
	switch out.Action {
	case Start:
		next := s.NextProgram
		if next == "" {
			next = claude
		}
		// On success this does not return. Go opens its own files
		// close-on-exec, so only the inherited descriptors reach Claude.
		err := syscall.Exec(next, append([]string{next}, args...), environ)
		r.writeDiagnostic(startFailedLine(out, err))
		_, _ = fmt.Fprintln(stderr, lineNotStarted)
		return 1
	case Hold:
		return r.holdUntilReplaced(stderr)
	default:
		_, _ = fmt.Fprintln(stderr, out.Line)
		return 1
	}
}

// holdUntilReplaced waits for the pod to be deleted, without starting Claude.
// A SIGTERM or SIGINT is that deletion: the check ends quietly and the runner
// hands the session back. If the pod is still there after the hold, the
// session fails.
func (r runner) holdUntilReplaced(stderr io.Writer) int {
	sig := make(chan os.Signal, 1)
	r.notify(sig, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sig)
	timer := time.NewTimer(r.hold)
	defer timer.Stop()
	select {
	case <-sig:
	case <-timer.C:
		_, _ = fmt.Fprintln(stderr, LineReplaced)
	}
	return 1
}

func readSettings(path string) (builders.AccessCheckSettings, error) {
	var s builders.AccessCheckSettings
	b, err := os.ReadFile(path)
	if err != nil {
		return builders.AccessCheckSettings{}, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return builders.AccessCheckSettings{}, err
	}
	return s, nil
}

// decodeToken runs Anthropic's verifier, the Claude binary at claude, on the
// session token, which it finds in the inherited environment, and returns the
// claims it prints. Its stderr is discarded and its stdin is empty: neither
// the token nor Claude's input passes through the check.
func decodeToken(ctx context.Context, claude string, environ []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, claude, "self-hosted-runner", "decode-token")
	cmd.Env = environ
	cmd.WaitDelay = decodeWaitDelay
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// lookPath resolves a command name as exec does, but with the PATH of environ:
// a name with a path separator is used as it is, and a bare name is looked up
// in PATH, where a match in a relative directory is refused, as exec refuses
// it. The errors name no path.
func lookPath(name string, environ []string) (string, error) {
	if name == "" {
		return "", errors.New("no command name")
	}
	if strings.ContainsRune(name, os.PathSeparator) {
		return name, nil
	}
	for _, dir := range filepath.SplitList(lookupEnv(environ, "PATH")) {
		if dir == "" {
			dir = "."
		}
		path := filepath.Join(dir, name)
		if !isExecutable(path) {
			continue
		}
		if !filepath.IsAbs(path) {
			return "", errors.New("the command was found in a relative directory of PATH")
		}
		return path, nil
	}
	return "", errors.New("the command was not found in PATH")
}

// isExecutable reports whether path is a file that is not a directory and has
// an execute bit for anyone. Unlike exec, it does not check that this user may
// execute it, and so does not go on to a later PATH entry for such a file;
// that is safe, as running a file this user cannot execute fails the verifier
// call, and the session then fails without anything being started.
func isExecutable(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0
}

// lookupEnv returns the value of key in environ, the last one when it is set
// twice, as exec does.
func lookupEnv(environ []string, key string) string {
	var v string
	for _, kv := range environ {
		if k, val, ok := strings.Cut(kv, "="); ok && k == key {
			v = val
		}
	}
	return v
}

// writeDiagnostic writes a diagnostic line, the decision or a hand-over that
// failed, to the container's log. A log that cannot be written does not change
// the decision, and one that nobody reads does not hold the session up: the
// log is opened without blocking, and a write to a full pipe gives up after
// diagnosticWriteTimeout (where Go polls the pipe; elsewhere the write fails
// at once).
func (r runner) writeDiagnostic(line string) {
	f, err := os.OpenFile(r.logPath, os.O_WRONLY|os.O_APPEND|syscall.O_NONBLOCK, 0)
	if err != nil {
		return
	}
	_ = f.SetWriteDeadline(time.Now().Add(diagnosticWriteTimeout))
	_, _ = io.WriteString(f, line)
	_ = f.Close()
}

// diagnosticLine is one line: the session ID, the first 8 hex digits of the
// SHA-256 of the account ID, and the result. It never carries the account ID
// itself, an email, the token or the list's ConfigMap.
func diagnosticLine(out Outcome) string {
	session, account := "-", "-"
	if diagnosticSessionID.MatchString(out.Identity.SessionID) {
		session = out.Identity.SessionID
	}
	if out.Identity.AccountID != "" {
		sum := sha256.Sum256([]byte(out.Identity.AccountID))
		account = hex.EncodeToString(sum[:4])
	}
	line := fmt.Sprintf("access-check session=%s account=%s result=%s", session, account, out.Result)
	if out.Unrecorded {
		line += " unrecorded=true"
	}
	return line + "\n"
}

// startFailedLine is the diagnostic line of a session the check let start but
// could not hand over: the line of out with the result start_failed and the
// text of the errno in err, which is the operating system's alone and names no
// path. An error without an errno is written as "unknown", so that a wrapped
// error's path or argument never reaches the log.
func startFailedLine(out Outcome, err error) string {
	text := "unknown"
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		text = errno.Error()
	}
	out.Result = resultStartFailed
	return strings.TrimSuffix(diagnosticLine(out), "\n") + fmt.Sprintf(" error=%q\n", text)
}
