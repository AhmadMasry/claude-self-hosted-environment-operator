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
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
)

// refusalFallback is reported when the reason cannot be read.
const refusalFallback = "this self-hosted environment refused this session"

// InstallRefusal fills dir for a refusal pod: the running binary as
// <dir>/refuse, the runner's wrapper, and as <dir>/hooks/checkout, its
// checkout hook, with message in <dir>/message. Started under either name the
// binary reports the message and fails (see Refuse). An init container runs
// this from the operator's distroless image, which has no shell.
//
// The binary is copied once and the second name is a hard link to it: the
// installer runs under a small memory limit, and a second copy of a binary
// larger than that limit got it killed.
func InstallRefusal(dir, message string) error {
	hooks := filepath.Join(dir, builders.RefusalHooksDirName)
	if err := os.MkdirAll(hooks, 0o755); err != nil { //nolint:gosec // read and entered by the runner container's user
		return err
	}
	if err := installSelf(dir, builders.RefusalWrapperName); err != nil {
		return err
	}
	checkout := filepath.Join(hooks, builders.RefusalCheckoutName)
	if err := os.Remove(checkout); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Link(filepath.Join(dir, builders.RefusalWrapperName), checkout); err != nil {
		return fmt.Errorf("link the checkout hook to the wrapper: %w", err)
	}
	return writeMessage(dir, message)
}

// writeMessage puts message in <dir>/message, mode 0444, replacing an earlier
// one by rename: an init container can run twice, and a second run could not
// write over the read-only file of the first.
func writeMessage(dir, message string) error {
	tmp, err := os.CreateTemp(dir, "."+builders.RefusalMessageName+"-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	_, err = tmp.WriteString(message + "\n")
	if err == nil {
		// Read by the runner container's user, which may differ from the installer's.
		err = tmp.Chmod(0o444)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(dir, builders.RefusalMessageName))
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// IsRefusalCommand reports whether the binary was started under one of the
// names InstallRefusal gives it.
func IsRefusalCommand(argv0 string) bool {
	base := filepath.Base(argv0)
	return base == builders.RefusalWrapperName || base == builders.RefusalCheckoutName
}

// Refuse writes the refusal installed near self to w, as one line, and
// returns the exit code. self is the binary's own path: the wrapper sits in
// the directory InstallRefusal filled, the checkout hook one level below it,
// so the message is looked for next to self and then one directory up.
// It never returns zero: whatever goes wrong, the session does not start.
func Refuse(w io.Writer, self string) int {
	text := refusalFallback
	dir := filepath.Dir(self)
	for _, d := range []string{dir, filepath.Dir(dir)} {
		b, err := os.ReadFile(filepath.Join(d, builders.RefusalMessageName))
		if line := strings.Join(strings.Fields(string(b)), " "); err == nil && line != "" {
			text = line
			break
		}
	}
	_, _ = fmt.Fprintln(w, "Access denied: "+text)
	return 1
}
