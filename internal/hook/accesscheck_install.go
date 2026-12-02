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
	"errors"
	"fmt"
	"net"
	"path/filepath"

	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
)

// InstallAccessCheck fills dir for the access check: the running binary as
// <dir>/check, which the runner starts in place of Claude, and the settings
// as <dir>/settings.json, with the API server's address taken from
// KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT. An init container runs
// this from the operator's distroless image, which has no shell.
//
// The check treats settings it cannot read as Enforce mode, so bad settings
// are rejected here, before anything is written. The settings are written
// before the check, so that the directory never holds a check without its
// settings: a failed second write leaves at most settings, which nothing
// runs. Errors never name the settings' ConfigMap.
func InstallAccessCheck(dir, settingsJSON string, getenv func(string) string) error {
	var s builders.AccessCheckSettings
	if err := json.Unmarshal([]byte(settingsJSON), &s); err != nil {
		return fmt.Errorf("the access check's settings are not JSON: %w", err)
	}
	if s.Environment == "" || s.ConfigMapName == "" || s.ConfigMapKey == "" {
		return errors.New("the access check's settings need an environment, a ConfigMap name and a key")
	}
	host, port := getenv("KUBERNETES_SERVICE_HOST"), getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return errors.New("KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT must both be set")
	}
	s.APIServer = "https://" + net.JoinHostPort(host, port)
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := writeFile(dir, builders.AccessCheckSettingsName, string(b)+"\n"); err != nil {
		return err
	}
	return installSelf(dir, builders.AccessCheckName)
}

// IsAccessCheckCommand reports whether the binary was started under the name
// InstallAccessCheck gives it.
func IsAccessCheckCommand(argv0 string) bool {
	return filepath.Base(argv0) == builders.AccessCheckName
}
