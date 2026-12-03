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
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
)

// installSettings is what the operator passes the installer: no API server.
var installSettings = builders.AccessCheckSettings{
	Environment: "prod", ConfigMapName: "prod-access", ConfigMapKey: "allowed", Audit: true,
}

func asJSON(t *testing.T, s builders.AccessCheckSettings) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func clusterEnv(host, port string) func(string) string {
	return func(k string) string {
		switch k {
		case "KUBERNETES_SERVICE_HOST":
			return host
		case "KUBERNETES_SERVICE_PORT":
			return port
		}
		return ""
	}
}

func readInstalledSettings(t *testing.T, dir string) builders.AccessCheckSettings {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, builders.AccessCheckSettingsName))
	if err != nil {
		t.Fatal(err)
	}
	var s builders.AccessCheckSettings
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatalf("settings.json does not decode: %v", err)
	}
	return s
}

func TestInstallAccessCheck(t *testing.T) {
	t.Run("installs the binary as check and writes settings.json", func(t *testing.T) {
		dir := t.TempDir()
		if err := InstallAccessCheck(dir, asJSON(t, installSettings), clusterEnv("10.0.0.1", "443")); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(filepath.Join(dir, builders.AccessCheckName))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o555 || st.Size() == 0 {
			t.Fatalf("check: mode %o size %d, want an executable copy of the binary", st.Mode().Perm(), st.Size())
		}
		st, err = os.Stat(filepath.Join(dir, builders.AccessCheckSettingsName))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o444 {
			t.Fatalf("settings.json: mode %o, want 0444", st.Mode().Perm())
		}
		want := installSettings
		want.APIServer = "https://10.0.0.1:443"
		if got := readInstalledSettings(t, dir); got != want {
			t.Fatalf("settings %+v, want %+v", got, want)
		}
		if left, _ := filepath.Glob(filepath.Join(dir, ".*")); len(left) != 0 {
			t.Fatalf("temp files left behind: %v", left)
		}
	})

	t.Run("fills in the API server from the environment", func(t *testing.T) {
		for _, c := range []struct{ host, port, want string }{
			{"10.0.0.1", "443", "https://10.0.0.1:443"},
			{"fd00::1", "6443", "https://[fd00::1]:6443"},
		} {
			dir := t.TempDir()
			given := installSettings
			given.APIServer = "https://elsewhere.example:1"
			if err := InstallAccessCheck(dir, asJSON(t, given), clusterEnv(c.host, c.port)); err != nil {
				t.Fatal(err)
			}
			if got := readInstalledSettings(t, dir).APIServer; got != c.want {
				t.Fatalf("host %s port %s: API server %q, want %q", c.host, c.port, got, c.want)
			}
		}
	})

	t.Run("can run twice", func(t *testing.T) {
		// An init container can be restarted, and the first run's files are read-only.
		dir := t.TempDir()
		for i := range 2 {
			if err := InstallAccessCheck(dir, asJSON(t, installSettings), clusterEnv("10.0.0.1", "443")); err != nil {
				t.Fatalf("run %d: %v", i+1, err)
			}
		}
		if got := readInstalledSettings(t, dir).Environment; got != installSettings.Environment {
			t.Fatalf("environment %q after the second run", got)
		}
	})

	assertNothingInstalled := func(t *testing.T, dir string) {
		t.Helper()
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Fatalf("a failed install must leave nothing behind, found %d entries", len(entries))
		}
	}

	t.Run("rejects settings without an environment, a ConfigMap name or a key", func(t *testing.T) {
		noEnvironment, noName, noKey := installSettings, installSettings, installSettings
		noEnvironment.Environment, noName.ConfigMapName, noKey.ConfigMapKey = "", "", ""
		for name, given := range map[string]string{
			"no environment":    asJSON(t, noEnvironment),
			"no ConfigMap name": asJSON(t, noName),
			"no ConfigMap key":  asJSON(t, noKey),
			"an empty object":   `{}`,
		} {
			dir := t.TempDir()
			if err := InstallAccessCheck(dir, given, clusterEnv("10.0.0.1", "443")); err == nil {
				t.Fatalf("%s: settings must be rejected", name)
			}
			assertNothingInstalled(t, dir)
		}
	})

	t.Run("rejects text that is not JSON", func(t *testing.T) {
		for _, given := range []string{"", "environment=prod", asJSON(t, installSettings) + "}"} {
			dir := t.TempDir()
			if err := InstallAccessCheck(dir, given, clusterEnv("10.0.0.1", "443")); err == nil {
				t.Fatalf("%q must be rejected", given)
			}
			assertNothingInstalled(t, dir)
		}
	})

	t.Run("fails without KUBERNETES_SERVICE_HOST", func(t *testing.T) {
		for name, env := range map[string]func(string) string{
			"no host": clusterEnv("", "443"),
			"no port": clusterEnv("10.0.0.1", ""),
		} {
			dir := t.TempDir()
			if err := InstallAccessCheck(dir, asJSON(t, installSettings), env); err == nil {
				t.Fatalf("%s: the install must fail", name)
			}
			assertNothingInstalled(t, dir)
		}
	})

	t.Run("leaves no check without its settings", func(t *testing.T) {
		dir := t.TempDir()
		// A directory where settings.json goes makes writing the settings fail.
		if err := os.Mkdir(filepath.Join(dir, builders.AccessCheckSettingsName), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := InstallAccessCheck(dir, asJSON(t, installSettings), clusterEnv("10.0.0.1", "443")); err == nil {
			t.Fatal("the install must fail when the settings cannot be written")
		}
		if _, err := os.Stat(filepath.Join(dir, builders.AccessCheckName)); !os.IsNotExist(err) {
			t.Fatalf("check exists without its settings (stat: %v)", err)
		}
	})

	t.Run("IsAccessCheckCommand", func(t *testing.T) {
		if !IsAccessCheckCommand("/etc/claude/access-check/check") {
			t.Fatal("the installed check must be recognised")
		}
		for _, argv0 := range []string{"refuse", "checkout", "spawn-runner", "/hooks/spawn-runner"} {
			if IsAccessCheckCommand(argv0) {
				t.Fatalf("%s must not start the check", argv0)
			}
		}
	})
}
