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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallRefusalAndRefuse(t *testing.T) {
	dir := t.TempDir()
	const reason = "account user_01EXAMPLE0000000000000001 is not on this self-hosted environment's access list"
	if err := InstallRefusal(dir, reason); err != nil {
		t.Fatal(err)
	}
	wrapper, checkout := filepath.Join(dir, "refuse"), filepath.Join(dir, "hooks", "checkout")
	for _, p := range []string{wrapper, checkout} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o555 || st.Size() == 0 {
			t.Fatalf("%s: mode %o size %d, want an executable copy of the binary", p, st.Mode().Perm(), st.Size())
		}
		if !IsRefusalCommand(p) {
			t.Fatalf("%s must be recognised as a refusal command", p)
		}
		var out bytes.Buffer
		if code := Refuse(&out, p); code == 0 {
			t.Fatalf("%s: a refusal must never exit 0", p)
		}
		if got, want := out.String(), "Access denied: "+reason+"\n"; got != want {
			t.Fatalf("%s reported %q, want %q", p, got, want)
		}
	}
	a, _ := os.Stat(wrapper)
	b, _ := os.Stat(checkout)
	if !os.SameFile(a, b) {
		t.Fatal("the checkout hook must be a hard link to the wrapper, not a second copy: the installer has little memory")
	}
	if IsRefusalCommand("/hooks/spawn-runner") || IsRefusalCommand("spawn-runner") {
		t.Fatal("the hook's own name must not refuse")
	}
	// Re-running must replace, not fail: an init container can be restarted.
	if err := InstallRefusal(dir, reason); err != nil {
		t.Fatal(err)
	}
}

func TestRefuseReportsOneLineAndNeverSucceeds(t *testing.T) {
	dir := t.TempDir()
	if err := InstallRefusal(dir, "first line\n  second line\n"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := Refuse(&out, filepath.Join(dir, "refuse")); code == 0 || out.String() != "Access denied: first line second line\n" {
		t.Fatalf("the reason must be folded into one line: %d %q", code, out.String())
	}

	// Without a readable reason the session is still refused.
	for name, self := range map[string]string{
		"no message file": filepath.Join(t.TempDir(), "refuse"),
		"checkout alone":  filepath.Join(t.TempDir(), "hooks", "checkout"),
	} {
		out.Reset()
		if code := Refuse(&out, self); code == 0 || !strings.HasPrefix(out.String(), "Access denied: ") || strings.Count(out.String(), "\n") != 1 {
			t.Fatalf("%s: got %d %q", name, code, out.String())
		}
	}
}

func TestInstallRefusalCreatesItsDirectoriesAndFailsOnAFile(t *testing.T) {
	// The hooks directory, and any missing parent, is created under the volume.
	if err := InstallRefusal(filepath.Join(t.TempDir(), "missing", "deeper"), "x"); err != nil {
		t.Fatalf("a nested directory must be created: %v", err)
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := InstallRefusal(file, "x"); err == nil {
		t.Fatal("installing into a path that is a file must fail")
	}
}
