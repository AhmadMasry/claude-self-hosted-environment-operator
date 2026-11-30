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

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
)

const (
	testOperatorImage  = "example.com/operator:v1"
	testRefusalMessage = "account user_01EXAMPLE0000000000000001 is not on this self-hosted environment's access list"
	testCAMountPath    = "/usr/local/share/ca"
	testRefusalSA      = "refusal-sa"
	// testRunnerPullSecret is on both pod templates and must appear once.
	testRunnerPullSecret = "runner-regcred"
)

// busyEnv is an on-demand environment that uses everything a refusal pod leaves out or keeps.
func busyEnv() *selfhostedv1alpha1.ClaudeEnvironment {
	env := onDemandEnv()
	r := &env.Spec.Runner
	r.LifecycleHooks = &selfhostedv1alpha1.ConfigMapRef{Name: "env-hooks"}
	r.WrapperScript = &selfhostedv1alpha1.ConfigMapKeyRef{Name: "env-wrapper", Key: "wrapper.sh"}
	r.HostConfig = &selfhostedv1alpha1.ConfigMapRef{Name: "env-host-config"}
	r.Env = []corev1.EnvVar{{Name: "NO_PROXY", Value: ".svc"}}
	r.ExtraArgs = []string{"--some-flag", "--"}
	r.Env = append(r.Env, corev1.EnvVar{Name: "SELF_HOSTED_RUNNER_EXEC_PATH", Value: "/opt/other-wrapper"},
		corev1.EnvVar{Name: "SELF_HOSTED_RUNNER_HOOKS_DIR", Value: "/opt/other-hooks"})
	r.Settings.ConfigureGit, r.Settings.UseAnthropicGitProxy, r.Settings.PushOutcomeOnRelease = true, true, true
	r.Settings.GitHostRewrites = []string{"git.internal"}
	r.Settings.LogLevel = logLevelDebug
	pt := &r.PodTemplate
	pt.InitContainers = []selfhostedv1alpha1.InitContainer{
		{Name: "fetch-ca", Image: "example.com/ca:1"},
		{Name: "egress-proxy", Image: "example.com/proxy:1", RestartPolicy: new(corev1.ContainerRestartPolicyAlways)},
	}
	env.Spec.OnDemand.Orchestrator.PodTemplate.ImagePullSecrets = []corev1.LocalObjectReference{{Name: testRunnerPullSecret}, {Name: "operator-regcred"}}
	pt.AutomountServiceAccountToken = new(true)
	pt.ServiceAccountName = testRefusalSA
	pt.NodeSelector = map[string]string{"pool": "agents"}
	pt.ImagePullSecrets = []corev1.LocalObjectReference{{Name: testRunnerPullSecret}}
	pt.Volumes = []selfhostedv1alpha1.Volume{{Name: "ca", ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "ca-bundle"}}}}
	pt.VolumeMounts = []corev1.VolumeMount{{Name: "ca", MountPath: testCAMountPath, ReadOnly: true}}
	return env
}

func refusalPod(env *selfhostedv1alpha1.ClaudeEnvironment) *corev1.Pod {
	runner := testRunner()
	runner.Spec.Refused = true
	return RefusalRunnerPod(env, runner, "hash", testOperatorImage, testRefusalMessage)
}

func TestRefusalRunnerPodIsMarkedAndBounded(t *testing.T) {
	env := busyEnv()
	pod := refusalPod(env)
	if pod.Name != testOrderID || pod.Namespace != testNamespace || pod.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Fatalf("it is the runner's own single-run pod: %s/%s %s", pod.Namespace, pod.Name, pod.Spec.RestartPolicy)
	}
	want := map[string]string{
		selfhostedv1alpha1.LabelRefusal:     "true",
		selfhostedv1alpha1.LabelRole:        selfhostedv1alpha1.RoleRunner, // the egress policy selects it
		selfhostedv1alpha1.LabelEnvironment: env.Name,
	}
	for k, v := range want {
		if pod.Labels[k] != v {
			t.Errorf("label %s: got %q want %q", k, pod.Labels[k], v)
		}
	}
	if pod.Annotations[selfhostedv1alpha1.AnnotationRefusalMessage] != testRefusalMessage {
		t.Errorf("the reason must be on the pod: %v", pod.Annotations)
	}
	// The environment allows a runner pod 120 seconds to start.
	if d := pod.Spec.ActiveDeadlineSeconds; d == nil || *d != 300 || RefusalDeadlineSeconds(env) != 300 {
		t.Errorf("a refusal pod must have a deadline of the spawn time plus three minutes: %v", d)
	}
	if len(env.Spec.Runner.ExtraArgs) != 2 || len(env.Spec.Runner.Env) != 3 || env.Spec.Runner.WrapperScript == nil {
		t.Error("the environment passed in must not be changed")
	}
}

func TestRefusalRunnerPodRunsTheRefusalAndNothingOfTheEnvironment(t *testing.T) {
	c := refusalPod(busyEnv()).Spec.Containers[0]
	args := strings.Join(c.Args, " ") + " "
	for _, want := range []string{
		"--environment-secret-file /etc/claude/environment-secret ", capacityFlag + " 1 ", logLevelFlag + " " + logLevelDebug + " ",
		// The refusal's flags come before the environment's extraArgs: a "--"
		// or a value-taking flag at the end of those cannot swallow them.
		"--hooks-dir /etc/claude/refusal/hooks --exec-path /etc/claude/refusal/refuse --some-flag -- ",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("args miss %q: %s", want, args)
		}
	}
	for _, gone := range []string{HooksMountPath + " ", WrapperMountPath, "--configure-git", "--use-anthropic-git-proxy", "--push-outcome-on-release", "--git-host-rewrite"} {
		if strings.Contains(args, gone) {
			t.Errorf("args must not carry %q: %s", gone, args)
		}
	}
	if strings.Count(args, "--hooks-dir") != 1 || strings.Count(args, "--exec-path") != 1 {
		t.Errorf("the runner must have exactly one hooks dir and one wrapper, the refusal's: %s", args)
	}
	if strings.Count(args, "--some-flag") != 1 || strings.Index(args, "--some-flag") < strings.Index(args, "--exec-path") {
		t.Errorf("the environment's extraArgs must come once, after the refusal's flags: %s", args)
	}
	envNames := make([]string, 0, len(c.Env))
	for _, e := range c.Env {
		envNames = append(envNames, e.Name)
	}
	if !slices.Contains(envNames, "NO_PROXY") {
		t.Errorf("the environment's env stays (the runner may need it to reach Anthropic): %v", envNames)
	}
	for _, gone := range []string{"SELF_HOSTED_RUNNER_HOST_CONFIG_DIR", "SELF_HOSTED_RUNNER_EXEC_PATH", "SELF_HOSTED_RUNNER_HOOKS_DIR"} {
		if slices.Contains(envNames, gone) {
			t.Errorf("%s must not reach the refusal pod's runner: it names another wrapper, hooks or host config", gone)
		}
	}
}

func TestRefusalRunnerPodMounts(t *testing.T) {
	pod := refusalPod(busyEnv())
	mounts := map[string]bool{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		mounts[m.MountPath] = m.ReadOnly
	}
	if readOnly, ok := mounts[RefusalMountPath]; !ok || !readOnly {
		t.Errorf("the refusal files must be mounted read-only at %s: %v", RefusalMountPath, mounts)
	}
	if _, ok := mounts[testCAMountPath]; !ok {
		t.Errorf("user volume mounts stay (CA bundles): %v", mounts)
	}
	for _, p := range []string{HooksMountPath, WrapperMountPath, HostConfigMountPath} {
		if _, ok := mounts[p]; ok {
			t.Errorf("%s must not be mounted in a refusal pod", p)
		}
	}
	for _, v := range pod.Spec.Volumes {
		if v.ConfigMap != nil && strings.HasPrefix(v.ConfigMap.Name, "env-") {
			t.Errorf("ConfigMap %s must not be a volume of a refusal pod", v.ConfigMap.Name)
		}
	}
}

func TestRefusalRunnerPodInstaller(t *testing.T) {
	pod := refusalPod(busyEnv())
	names := make([]string, 0, len(pod.Spec.InitContainers))
	for _, c := range pod.Spec.InitContainers {
		names = append(names, c.Name)
	}
	// The environment's init containers and sidecars stay, after the
	// installer: the runner may need them to reach Anthropic.
	if !slices.Equal(names, []string{RefusalInitContainerName, "fetch-ca", "egress-proxy"}) {
		t.Fatalf("init containers: %v", names)
	}
	if rp := pod.Spec.InitContainers[2].RestartPolicy; rp == nil || *rp != corev1.ContainerRestartPolicyAlways {
		t.Fatalf("a sidecar must stay a sidecar: %v", rp)
	}
	ic := pod.Spec.InitContainers[0]
	if ic.Name != RefusalInitContainerName || ic.Image != testOperatorImage || !slices.Equal(ic.Command, []string{HookBinaryPath}) ||
		!slices.Equal(ic.Args, []string{"--install-refusal", RefusalInstallDir, testRefusalMessage}) {
		t.Fatalf("installer wrong: %+v", ic)
	}
	if ic.VolumeMounts[0].MountPath != RefusalInstallDir || ic.VolumeMounts[0].ReadOnly {
		t.Fatalf("the installer writes the refusal volume: %+v", ic.VolumeMounts)
	}
	if ic.Resources.Requests.Cpu().IsZero() || ic.Resources.Limits.Memory().IsZero() {
		t.Errorf("the installer needs resources of its own: %+v", ic.Resources)
	}

	env := onDemandEnv()
	env.Spec.OnDemand.Orchestrator.HookInstaller = &selfhostedv1alpha1.HookInstallerSpec{Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}}}
	if got := refusalPod(env).Spec.InitContainers[0].Resources.Requests.Cpu().String(); got != "100m" {
		t.Fatalf("the installer must use onDemand.orchestrator.hookInstaller.resources, as install-hook does: %s", got)
	}
}

func TestRefusalRunnerPodIsRestrictedAndKeepsScheduling(t *testing.T) {
	ps := refusalPod(busyEnv()).Spec
	for _, ctr := range []corev1.Container{ps.Containers[0], ps.InitContainers[0]} {
		sc := ctr.SecurityContext
		restricted := sc != nil && sc.AllowPrivilegeEscalation != nil && !*sc.AllowPrivilegeEscalation &&
			sc.ReadOnlyRootFilesystem != nil && *sc.ReadOnlyRootFilesystem &&
			sc.Capabilities != nil && slices.Contains(sc.Capabilities.Drop, capabilityAll)
		if !restricted {
			t.Errorf("container %s must satisfy the Restricted profile: %+v", ctr.Name, sc)
		}
	}
	psc := ps.SecurityContext
	if psc == nil || psc.RunAsNonRoot == nil || !*psc.RunAsNonRoot || psc.SeccompProfile == nil || psc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("pod security context must satisfy the Restricted profile: %+v", psc)
	}
	if ps.ServiceAccountName != testRefusalSA || ps.AutomountServiceAccountToken == nil || !*ps.AutomountServiceAccountToken || ps.NodeSelector["pool"] != "agents" {
		t.Errorf("identity and scheduling stay as the environment sets them, for its init containers and sidecars: %+v", ps)
	}
	// The installer's image is the operator's: the orchestrator's pull secrets are added to the runner's.
	if want := []corev1.LocalObjectReference{{Name: testRunnerPullSecret}, {Name: "operator-regcred"}}; !slices.Equal(ps.ImagePullSecrets, want) {
		t.Errorf("image pull secrets: got %v want %v", ps.ImagePullSecrets, want)
	}
}
