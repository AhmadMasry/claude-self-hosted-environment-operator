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

	corev1 "k8s.io/api/core/v1"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
)

const (
	// RefusalMountPath is where a refusal pod's runner finds the files its
	// install-refusal init container wrote.
	RefusalMountPath = "/etc/claude/refusal"
	// RefusalInstallDir is the same volume as the init container sees it.
	RefusalInstallDir = "/refusal"
	// RefusalWrapperName, under RefusalMountPath, is the runner's --exec-path:
	// it is started in place of Claude and refuses.
	RefusalWrapperName = "refuse"
	// RefusalHooksDirName, under RefusalMountPath, is the runner's --hooks-dir.
	// Its checkout hook refuses before any repository is cloned.
	RefusalHooksDirName = "hooks"
	RefusalCheckoutName = "checkout"
	// RefusalMessageName, under RefusalMountPath, holds the reason to report.
	RefusalMessageName = "message"

	RefusalInitContainerName = "install-refusal"
	volRefusal               = "claude-operator-refusal"

	// refusalWorkSeconds is how long a refusal pod may live once it has had
	// the time a runner pod is given to start. Its work takes seconds.
	refusalWorkSeconds = int64(180)
)

// RefusalDeadlineSeconds bounds the life of a refusal pod: the time the
// environment allows a runner pod to start, plus refusalWorkSeconds. The
// deadline keeps a pod whose session never arrives from holding a refusal slot.
func RefusalDeadlineSeconds(env *selfhostedv1alpha1.ClaudeEnvironment) int64 {
	spawn := int64(120)
	if env.Spec.OnDemand != nil && env.Spec.OnDemand.Orchestrator.ExpectedSpawnSeconds > 0 {
		spawn = int64(env.Spec.OnDemand.Orchestrator.ExpectedSpawnSeconds)
	}
	return spawn + refusalWorkSeconds
}

// RefusalRunnerPod builds the pod for a ClaudeRunner the access list refused
// when the environment delivers refusals in the session. It is the
// environment's runner pod for that one session with the two places the
// runner calls before Claude taken over by the operator's own binary: the
// checkout hook and the wrapper. Both report message to the session and fail,
// so the session ends with the reason before any repository is cloned and
// without Claude ever starting.
//
// The environment's wrapper, lifecycle hooks and host config are left out, and
// so are the git transport settings, because nothing is cloned. Everything
// else stays as in a runner pod, init containers and sidecars included: the
// runner may need any of it to reach Anthropic at all (proxy settings, CA
// bundles), and none of it is under the session creator's control.
//
// The refusal's flags come before the environment's extraArgs, so nothing at
// the end of those can swallow them, and the two variables that name a wrapper
// or a hooks directory are dropped from the env. The caller sets the owner
// reference.
func RefusalRunnerPod(env *selfhostedv1alpha1.ClaudeEnvironment, runner *selfhostedv1alpha1.ClaudeRunner, hash, hookImage, message string) *corev1.Pod {
	refusal := env.DeepCopy()
	r := &refusal.Spec.Runner
	r.LifecycleHooks, r.WrapperScript, r.HostConfig = nil, nil, nil
	r.ExtraArgs = nil
	r.Env = slices.DeleteFunc(r.Env, func(e corev1.EnvVar) bool {
		return e.Name == "SELF_HOSTED_RUNNER_EXEC_PATH" || e.Name == "SELF_HOSTED_RUNNER_HOOKS_DIR"
	})
	s := &r.Settings
	s.ConfigureGit, s.UseAnthropicGitProxy, s.PushOutcomeOnRelease = false, false, false
	s.GitHostRewrites, s.GitSSHRewrites = nil, nil

	pod := OnDemandRunnerPod(refusal, runner, hash, nil)
	pod.Labels[selfhostedv1alpha1.LabelRefusal] = "true"
	pod.Annotations[selfhostedv1alpha1.AnnotationRefusalMessage] = message
	pod.Spec.ActiveDeadlineSeconds = new(RefusalDeadlineSeconds(env))
	pod.Spec.Volumes = append(pod.Spec.Volumes,
		corev1.Volume{Name: volRefusal, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})

	// The installer comes from the operator's image, which the orchestrator
	// pulls with its own pull secrets: the refusal pod gets those too.
	var installer *selfhostedv1alpha1.HookInstallerSpec
	if env.Spec.OnDemand != nil {
		installer = env.Spec.OnDemand.Orchestrator.HookInstaller
		for _, ref := range env.Spec.OnDemand.Orchestrator.PodTemplate.ImagePullSecrets {
			if !slices.Contains(pod.Spec.ImagePullSecrets, ref) {
				pod.Spec.ImagePullSecrets = append(pod.Spec.ImagePullSecrets, ref)
			}
		}
	}
	pod.Spec.InitContainers = append([]corev1.Container{{
		Name:            RefusalInitContainerName,
		Image:           hookImage,
		Command:         []string{HookBinaryPath},
		Args:            []string{"--install-refusal", RefusalInstallDir, message},
		VolumeMounts:    []corev1.VolumeMount{{Name: volRefusal, MountPath: RefusalInstallDir}},
		Resources:       hookInstallerResources(installer),
		SecurityContext: restrictedContainerSecurityContext(),
	}}, pod.Spec.InitContainers...)

	c := &pod.Spec.Containers[0]
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: volRefusal, MountPath: RefusalMountPath, ReadOnly: true})
	c.Args = append(c.Args,
		"--hooks-dir", RefusalMountPath+"/"+RefusalHooksDirName,
		"--exec-path", RefusalMountPath+"/"+RefusalWrapperName)
	c.Args = append(c.Args, env.Spec.Runner.ExtraArgs...)
	return pod
}
