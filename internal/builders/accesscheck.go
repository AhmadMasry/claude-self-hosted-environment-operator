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

package builders

const (
	// AccessCheckMountPath is where the runner container finds the access
	// check its install-access-check init container wrote. It is read-only.
	AccessCheckMountPath = "/etc/claude/access-check"
	// AccessCheckInstallDir is the same volume as the init container sees it.
	AccessCheckInstallDir = "/access-check"
	// AccessCheckName, under AccessCheckMountPath, is the runner's
	// --exec-path: it is started in place of Claude and checks the session.
	AccessCheckName = "check"
	// AccessCheckSettingsName, under AccessCheckMountPath, holds the
	// AccessCheckSettings as JSON.
	AccessCheckSettingsName = "settings.json"
	// AccessCheckIdentityPath is the projected volume that tells the check
	// which pod it runs in and how to reach the API server.
	AccessCheckIdentityPath = "/etc/claude/identity"

	AccessCheckInitContainerName = "install-access-check"
)

// Files of the projected volume at AccessCheckIdentityPath.
const (
	IdentityTokenFile     = "token"
	IdentityCAFile        = "ca.crt"
	IdentityPodNameFile   = "pod-name"
	IdentityPodUIDFile    = "pod-uid"
	IdentityNamespaceFile = "namespace"
)

// AccessCheckSettings is what the access check needs to know about its
// environment. The installer writes it to AccessCheckSettingsName.
type AccessCheckSettings struct {
	// Environment is the ClaudeEnvironment's name.
	Environment string `json:"environment"`
	// ConfigMapName and ConfigMapKey locate the access list in the pod's
	// namespace. The name is never shown to the person.
	ConfigMapName string `json:"configMapName"`
	ConfigMapKey  string `json:"configMapKey"`
	// Audit starts every session and only records the verdict.
	Audit bool `json:"audit,omitempty"`
	// NextProgram is what the check hands over to. Empty means
	// $CLAUDE_RUNNER_CLAUDE_BIN.
	NextProgram string `json:"nextProgram,omitempty"`
	// APIServer is https://host:port, filled in by the installer.
	APIServer string `json:"apiServer,omitempty"`
}
