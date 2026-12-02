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
	"encoding/json"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
)

const (
	testListConfigMap      = "platform-access"
	testListKey            = "accounts"
	testRunnerSA           = testEnvName + "-runner"
	testInitContainer      = "fetch-ca"
	testOperatorPull       = "operator-regcred"
	testInstallerCPU       = "100m"
	defaultInstallCPU      = "10m"
	defaultInstallMemLimit = "32Mi"
)

func protect(env *selfhostedv1alpha1.ClaudeEnvironment, mode selfhostedv1alpha1.AuthorizationMode) *selfhostedv1alpha1.ClaudeEnvironment {
	env.Spec.Authorization = &selfhostedv1alpha1.AuthorizationSpec{Mode: mode, AllowedAccountsFrom: selfhostedv1alpha1.AccountListSource{
		ConfigMapKeyRef: selfhostedv1alpha1.ConfigMapKeyRef{Name: testListConfigMap, Key: testListKey}}}
	return env
}

func protectedFleet() *selfhostedv1alpha1.ClaudeEnvironment {
	env := protect(testEnv(), selfhostedv1alpha1.AuthorizationEnforce)
	env.Spec.Runner.ExtraArgs = []string{"--some-flag", "--"}
	env.Spec.Runner.PodTemplate.InitContainers = []selfhostedv1alpha1.InitContainer{{Name: testInitContainer, Image: "example.com/ca:1"}}
	return env
}

func protectedPool() *selfhostedv1alpha1.ClaudeEnvironment {
	env := protect(onDemandEnv(), selfhostedv1alpha1.AuthorizationEnforce)
	env.Spec.OnDemand.Orchestrator.MinIdle = 1
	env.Spec.OnDemand.Orchestrator.HookInstaller = &selfhostedv1alpha1.HookInstallerSpec{Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(testInstallerCPU)}}}
	env.Spec.OnDemand.Orchestrator.PodTemplate.ImagePullSecrets = []corev1.LocalObjectReference{{Name: testRunnerPullSecret}, {Name: testOperatorPull}}
	env.Spec.Runner.PodTemplate.ImagePullSecrets = []corev1.LocalObjectReference{{Name: testRunnerPullSecret}}
	return env
}

// checkedFleetPod is the fleet's Deployment pod template after WithAccessCheck.
func checkedFleetPod(t *testing.T, env *selfhostedv1alpha1.ClaudeEnvironment) (metav1.ObjectMeta, corev1.PodSpec) {
	t.Helper()
	tmpl := FixedDeployment(env, "hash", nil).Spec.Template
	if err := WithAccessCheck(&tmpl.ObjectMeta, &tmpl.Spec, env, testOperatorImage); err != nil {
		t.Fatalf("WithAccessCheck: %v", err)
	}
	return tmpl.ObjectMeta, tmpl.Spec
}

func checkedPoolPod(t *testing.T, env *selfhostedv1alpha1.ClaudeEnvironment) (metav1.ObjectMeta, corev1.PodSpec) {
	t.Helper()
	pod := OnDemandRunnerPod(env, testRunner(), "hash", nil)
	if err := WithAccessCheck(&pod.ObjectMeta, &pod.Spec, env, testOperatorImage); err != nil {
		t.Fatalf("WithAccessCheck: %v", err)
	}
	return pod.ObjectMeta, pod.Spec
}

// both runs fn on a protected fleet's pod and on a protected pool's pod.
func both(t *testing.T, fn func(t *testing.T, env *selfhostedv1alpha1.ClaudeEnvironment, meta metav1.ObjectMeta, spec corev1.PodSpec)) {
	t.Helper()
	t.Run("fleet", func(t *testing.T) {
		env := protectedFleet()
		meta, spec := checkedFleetPod(t, env)
		fn(t, env, meta, spec)
	})
	t.Run("pool", func(t *testing.T) {
		env := protectedPool()
		meta, spec := checkedPoolPod(t, env)
		fn(t, env, meta, spec)
	})
}

func runnerContainer(t *testing.T, spec corev1.PodSpec) corev1.Container {
	t.Helper()
	for _, c := range spec.Containers {
		if c.Name == RunnerContainerName {
			return c
		}
	}
	t.Fatalf("no runner container: %+v", spec.Containers)
	return corev1.Container{}
}

func settingsOf(t *testing.T, spec corev1.PodSpec) AccessCheckSettings {
	t.Helper()
	ic := spec.InitContainers[0]
	var s AccessCheckSettings
	if err := json.Unmarshal([]byte(ic.Args[len(ic.Args)-1]), &s); err != nil {
		t.Fatalf("settings are not JSON: %v", err)
	}
	return s
}

func TestRunsAccessCheck(t *testing.T) {
	pool := protectedPool()
	onDemand := protectedPool()
	onDemand.Spec.OnDemand.Orchestrator.MinIdle = 0
	unprotectedFleet := testEnv()
	unprotectedPool := onDemandEnv()
	unprotectedPool.Spec.OnDemand.Orchestrator.MinIdle = 1
	for name, c := range map[string]struct {
		env  *selfhostedv1alpha1.ClaudeEnvironment
		want bool
	}{
		"protected fleet":       {protectedFleet(), true},
		"protected warm pool":   {pool, true},
		"protected on-demand":   {onDemand, false},
		"unprotected fleet":     {unprotectedFleet, false},
		"unprotected warm pool": {unprotectedPool, false},
	} {
		if got := RunsAccessCheck(c.env); got != c.want {
			t.Errorf("%s: got %v want %v", name, got, c.want)
		}
	}
}

func TestWithAccessCheckAddsTheLabel(t *testing.T) {
	both(t, func(t *testing.T, env *selfhostedv1alpha1.ClaudeEnvironment, meta metav1.ObjectMeta, _ corev1.PodSpec) {
		if meta.Labels[selfhostedv1alpha1.LabelAccessCheck] != labelTrue {
			t.Errorf("labels: %v", meta.Labels)
		}
		if meta.Labels[selfhostedv1alpha1.LabelEnvironment] != env.Name || meta.Labels[selfhostedv1alpha1.LabelRole] != selfhostedv1alpha1.RoleRunner {
			t.Errorf("the runner's own labels stay: %v", meta.Labels)
		}
	})
}

func TestWithAccessCheckPutsInstallAccessCheckFirst(t *testing.T) {
	t.Run("fleet", func(t *testing.T) {
		_, spec := checkedFleetPod(t, protectedFleet())
		names := make([]string, 0, len(spec.InitContainers))
		for _, c := range spec.InitContainers {
			names = append(names, c.Name)
		}
		if !slices.Equal(names, []string{AccessCheckInitContainerName, testInitContainer}) {
			t.Fatalf("init containers: %v", names)
		}
	})
	both(t, func(t *testing.T, _ *selfhostedv1alpha1.ClaudeEnvironment, _ metav1.ObjectMeta, spec corev1.PodSpec) {
		ic := spec.InitContainers[0]
		if ic.Name != AccessCheckInitContainerName || ic.Image != testOperatorImage || !slices.Equal(ic.Command, []string{HookBinaryPath}) ||
			len(ic.Args) != 3 || ic.Args[0] != "--install-access-check" || ic.Args[1] != AccessCheckInstallDir {
			t.Fatalf("installer wrong: %+v", ic)
		}
		if len(ic.VolumeMounts) != 1 || ic.VolumeMounts[0].MountPath != AccessCheckInstallDir || ic.VolumeMounts[0].ReadOnly {
			t.Fatalf("the installer writes the check's volume: %+v", ic.VolumeMounts)
		}
	})
}

func TestWithAccessCheckPassesTheSettings(t *testing.T) {
	both(t, func(t *testing.T, env *selfhostedv1alpha1.ClaudeEnvironment, _ metav1.ObjectMeta, spec corev1.PodSpec) {
		want := AccessCheckSettings{Environment: env.Name, ConfigMapName: testListConfigMap, ConfigMapKey: testListKey}
		if got := settingsOf(t, spec); got != want {
			t.Errorf("settings: got %+v want %+v", got, want)
		}
	})
	audit := protect(protectedFleet(), selfhostedv1alpha1.AuthorizationAudit)
	_, spec := checkedFleetPod(t, audit)
	if s := settingsOf(t, spec); !s.Audit || s.APIServer != "" {
		t.Errorf("Audit mode must reach the check, and the API server is the installer's to fill: %+v", s)
	}
	defaulted := protect(protectedFleet(), "")
	_, spec = checkedFleetPod(t, defaulted)
	if settingsOf(t, spec).Audit {
		t.Error("an unset mode is Enforce")
	}
	// The settings are part of the Deployment's pod template: the same
	// environment must give the same string, or the fleet rolls for nothing.
	_, again := checkedFleetPod(t, defaulted)
	if spec.InitContainers[0].Args[2] != again.InitContainers[0].Args[2] {
		t.Error("the settings must be stable")
	}
}

func TestWithAccessCheckKeepsTheInstallerUnderTheRestrictedProfile(t *testing.T) {
	both(t, func(t *testing.T, _ *selfhostedv1alpha1.ClaudeEnvironment, _ metav1.ObjectMeta, spec corev1.PodSpec) {
		for _, ctr := range []corev1.Container{runnerContainer(t, spec), spec.InitContainers[0]} {
			sc := ctr.SecurityContext
			restricted := sc != nil && sc.AllowPrivilegeEscalation != nil && !*sc.AllowPrivilegeEscalation &&
				sc.ReadOnlyRootFilesystem != nil && *sc.ReadOnlyRootFilesystem &&
				sc.Capabilities != nil && slices.Contains(sc.Capabilities.Drop, capabilityAll)
			if !restricted {
				t.Errorf("container %s must satisfy the Restricted profile: %+v", ctr.Name, sc)
			}
		}
		psc := spec.SecurityContext
		if psc == nil || psc.RunAsNonRoot == nil || !*psc.RunAsNonRoot || psc.SeccompProfile == nil || psc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
			t.Errorf("pod security context must satisfy the Restricted profile: %+v", psc)
		}
	})
}

func TestWithAccessCheckInstallerResources(t *testing.T) {
	_, spec := checkedPoolPod(t, protectedPool())
	if got := spec.InitContainers[0].Resources.Requests.Cpu().String(); got != testInstallerCPU {
		t.Errorf("a pool's installer uses onDemand.orchestrator.hookInstaller.resources: %s", got)
	}
	_, spec = checkedFleetPod(t, protectedFleet())
	r := spec.InitContainers[0].Resources
	if r.Requests.Cpu().String() != defaultInstallCPU || r.Requests.Memory().String() != "16Mi" || r.Limits.Cpu().String() != "50m" || r.Limits.Memory().String() != defaultInstallMemLimit {
		t.Errorf("a fleet's installer uses the defaults: %+v", r)
	}
}

// withFleetInstaller sets fixed.accessCheckInstaller's CPU request on env.
func withFleetInstaller(env *selfhostedv1alpha1.ClaudeEnvironment) *selfhostedv1alpha1.ClaudeEnvironment {
	env.Spec.Fixed.AccessCheckInstaller = &selfhostedv1alpha1.HookInstallerSpec{Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(testInstallerCPU)}}}
	return env
}

func TestWithAccessCheckUsesTheFleetsInstallerResources(t *testing.T) {
	_, spec := checkedFleetPod(t, withFleetInstaller(protectedFleet()))
	r := spec.InitContainers[0].Resources
	if r.Requests.Cpu().String() != testInstallerCPU || len(r.Requests) != 1 || len(r.Limits) != 0 {
		t.Errorf("a fleet's installer uses fixed.accessCheckInstaller.resources in place of the defaults: %+v", r)
	}

	// A fleet without the access check has no installer: the field changes nothing.
	plain := FixedDeployment(testEnv(), "hash", nil).Spec.Template
	set := FixedDeployment(withFleetInstaller(testEnv()), "hash", nil).Spec.Template
	if !reflect.DeepEqual(plain, set) {
		t.Errorf("an unprotected fleet's pod template must not change:\n%+v\n%+v", plain, set)
	}

	// A warm pool keeps the orchestrator's hookInstaller.
	_, spec = checkedPoolPod(t, protectedPool())
	if got := spec.InitContainers[0].Resources.Requests.Cpu().String(); got != testInstallerCPU || len(spec.InitContainers[0].Resources.Limits) != 0 {
		t.Errorf("a pool's installer: %+v", spec.InitContainers[0].Resources)
	}
}

func TestWithAccessCheckMountsTheCheckReadOnly(t *testing.T) {
	both(t, func(t *testing.T, _ *selfhostedv1alpha1.ClaudeEnvironment, _ metav1.ObjectMeta, spec corev1.PodSpec) {
		installer := spec.InitContainers[0].VolumeMounts[0].Name
		var mount *corev1.VolumeMount
		for _, m := range runnerContainer(t, spec).VolumeMounts {
			if m.MountPath == AccessCheckMountPath {
				mount = &m
			}
		}
		if mount == nil || !mount.ReadOnly || mount.Name != installer {
			t.Fatalf("the runner must mount the installer's volume read-only at %s: %+v", AccessCheckMountPath, mount)
		}
		for _, v := range spec.Volumes {
			if v.Name == installer && v.EmptyDir == nil {
				t.Errorf("the check's volume is an emptyDir: %+v", v)
			}
		}
	})
}

func TestWithAccessCheckProjectsThePodsIdentity(t *testing.T) {
	both(t, func(t *testing.T, _ *selfhostedv1alpha1.ClaudeEnvironment, _ metav1.ObjectMeta, spec corev1.PodSpec) {
		var mount *corev1.VolumeMount
		for _, m := range runnerContainer(t, spec).VolumeMounts {
			if m.MountPath == AccessCheckIdentityPath {
				mount = &m
			}
		}
		if mount == nil || !mount.ReadOnly {
			t.Fatalf("the identity must be mounted read-only at %s: %+v", AccessCheckIdentityPath, mount)
		}
		var p *corev1.ProjectedVolumeSource
		for _, v := range spec.Volumes {
			if v.Name == mount.Name {
				p = v.Projected
			}
		}
		if p == nil || p.DefaultMode == nil || *p.DefaultMode != 0o444 || len(p.Sources) != 3 {
			t.Fatalf("projected volume wrong: %+v", p)
		}
		tok := p.Sources[0].ServiceAccountToken
		if tok == nil || tok.Path != IdentityTokenFile || tok.ExpirationSeconds == nil || *tok.ExpirationSeconds != 600 || tok.Audience != "" {
			t.Errorf("token wrong: %+v", tok)
		}
		ca := p.Sources[1].ConfigMap
		if ca == nil || ca.Name != "kube-root-ca.crt" || !slices.Equal(ca.Items, []corev1.KeyToPath{{Key: "ca.crt", Path: IdentityCAFile}}) {
			t.Errorf("CA wrong: %+v", ca)
		}
		d := p.Sources[2].DownwardAPI
		if d == nil || len(d.Items) != 3 {
			t.Fatalf("downward API wrong: %+v", d)
		}
		for i, want := range [][2]string{{IdentityPodNameFile, "metadata.name"}, {IdentityPodUIDFile, "metadata.uid"}, {IdentityNamespaceFile, "metadata.namespace"}} {
			if d.Items[i].Path != want[0] || d.Items[i].FieldRef == nil || d.Items[i].FieldRef.FieldPath != want[1] {
				t.Errorf("downward API item %d: got %+v want %v", i, d.Items[i], want)
			}
		}
	})
}

func TestWithAccessCheckLeavesAutomountAsTheEnvironmentSetsIt(t *testing.T) {
	both(t, func(t *testing.T, _ *selfhostedv1alpha1.ClaudeEnvironment, _ metav1.ObjectMeta, spec corev1.PodSpec) {
		if a := spec.AutomountServiceAccountToken; a == nil || *a {
			t.Errorf("automount stays off by default: %v", a)
		}
	})
	env := protectedFleet()
	env.Spec.Runner.PodTemplate.AutomountServiceAccountToken = new(true)
	if _, spec := checkedFleetPod(t, env); !*spec.AutomountServiceAccountToken {
		t.Error("automount stays on when the environment turns it on")
	}
}

func TestWithAccessCheckSetsExecPathBeforeExtraArgs(t *testing.T) {
	both(t, func(t *testing.T, env *selfhostedv1alpha1.ClaudeEnvironment, _ metav1.ObjectMeta, spec corev1.PodSpec) {
		args := runnerContainer(t, spec).Args
		check := AccessCheckMountPath + "/" + AccessCheckName
		want := append([]string{"--exec-path", check}, env.Spec.Runner.ExtraArgs...)
		if len(args) < len(want) || !slices.Equal(args[len(args)-len(want):], want) {
			t.Errorf("args must end with --exec-path %s then the extraArgs: %v", check, args)
		}
		if strings.Count(strings.Join(args, " "), "--exec-path") != 1 {
			t.Errorf("one --exec-path: %v", args)
		}
	})
}

func TestWithAccessCheckReplacesTheWrapper(t *testing.T) {
	env := protectedFleet()
	env.Spec.Runner.WrapperScript = &selfhostedv1alpha1.ConfigMapKeyRef{Name: "env-wrapper", Key: "wrapper.sh"}
	_, spec := checkedFleetPod(t, env)
	c := runnerContainer(t, spec)
	joined := strings.Join(c.Args, " ")
	if strings.Count(joined, "--exec-path") != 1 || strings.Contains(joined, WrapperMountPath) ||
		!strings.HasSuffix(joined, "--exec-path "+AccessCheckMountPath+"/"+AccessCheckName+" --some-flag --") {
		t.Errorf("the check takes the wrapper's place: %v", c.Args)
	}
	if s := settingsOf(t, spec); s.NextProgram != WrapperMountPath+"/wrapper.sh" {
		t.Errorf("the check hands over to the wrapper: %+v", s)
	}
	mounted := false
	for _, m := range c.VolumeMounts {
		mounted = mounted || m.MountPath == WrapperMountPath
	}
	if !mounted {
		t.Error("the wrapper stays mounted")
	}
}

func TestWithAccessCheckUsesTheRunnerServiceAccount(t *testing.T) {
	both(t, func(t *testing.T, _ *selfhostedv1alpha1.ClaudeEnvironment, _ metav1.ObjectMeta, spec corev1.PodSpec) {
		if spec.ServiceAccountName != testRunnerSA {
			t.Errorf("service account: %q", spec.ServiceAccountName)
		}
		if spec.DeprecatedServiceAccount != testRunnerSA { //nolint:staticcheck // the alias must follow the name
			t.Errorf("service account alias: %q", spec.DeprecatedServiceAccount) //nolint:staticcheck // as above
		}
	})
	env := protectedFleet()
	env.Spec.Runner.PodTemplate.ServiceAccountName = testRefusalSA
	if _, spec := checkedFleetPod(t, env); spec.ServiceAccountName != testRefusalSA {
		t.Errorf("the pod template's ServiceAccount stays: %q", spec.ServiceAccountName)
	}
}

func TestWithAccessCheckAddsTheOrchestratorsPullSecretsOnAPool(t *testing.T) {
	_, spec := checkedPoolPod(t, protectedPool())
	if want := []corev1.LocalObjectReference{{Name: testRunnerPullSecret}, {Name: testOperatorPull}}; !slices.Equal(spec.ImagePullSecrets, want) {
		t.Errorf("image pull secrets: got %v want %v", spec.ImagePullSecrets, want)
	}
	_, spec = checkedFleetPod(t, protectedFleet())
	if len(spec.ImagePullSecrets) != 0 {
		t.Errorf("a fleet has no orchestrator: %v", spec.ImagePullSecrets)
	}
}

func TestWithAccessCheckDoesNotChangeTheEnvironment(t *testing.T) {
	env := protectedFleet()
	before := env.DeepCopy()
	checkedFleetPod(t, env)
	if !reflect.DeepEqual(env, before) {
		t.Error("the environment passed in must not be changed")
	}
}

func TestRunnerRole(t *testing.T) {
	role := RunnerRole(protectedFleet())
	if role.Name != testRunnerSA || role.Namespace != testNamespace || role.Kind != kindRole {
		t.Fatalf("identity wrong: %+v", role.ObjectMeta)
	}
	want := []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{verbGet}, ResourceNames: []string{testListConfigMap}},
		{APIGroups: []string{testAPIGroup}, Resources: []string{"clauderunnerlocks"}, Verbs: []string{verbCreate, verbGet}},
	}
	if !reflect.DeepEqual(role.Rules, want) {
		t.Errorf("rules: got %+v want %+v", role.Rules, want)
	}
}

func TestRunnerRoleBinding(t *testing.T) {
	env := protectedFleet()
	sa := RunnerServiceAccount(env)
	if sa == nil || sa.Name != testRunnerSA || sa.Namespace != testNamespace || sa.Kind != kindSA {
		t.Fatalf("the operator creates %s: %+v", testRunnerSA, sa)
	}
	rb := RunnerRoleBinding(env)
	if rb.Name != testRunnerSA || rb.Namespace != testNamespace || rb.RoleRef != (rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kindRole, Name: testRunnerSA}) {
		t.Fatalf("binding wrong: %+v", rb)
	}
	if want := []rbacv1.Subject{{Kind: kindSA, Name: testRunnerSA, Namespace: testNamespace}}; !slices.Equal(rb.Subjects, want) {
		t.Errorf("subjects: %+v", rb.Subjects)
	}

	env.Spec.Runner.PodTemplate.ServiceAccountName = testRefusalSA
	if sa := RunnerServiceAccount(env); sa != nil {
		t.Errorf("no ServiceAccount when the pod template names one: %+v", sa)
	}
	if want := []rbacv1.Subject{{Kind: kindSA, Name: testRefusalSA, Namespace: testNamespace}}; !slices.Equal(RunnerRoleBinding(env).Subjects, want) {
		t.Errorf("the pod template's ServiceAccount is bound: %+v", RunnerRoleBinding(env).Subjects)
	}
}

func TestRunnerRBACCarriesPartOf(t *testing.T) {
	env := protectedFleet()
	for name, labels := range map[string]map[string]string{
		kindSA:        RunnerServiceAccount(env).Labels,
		kindRole:      RunnerRole(env).Labels,
		"RoleBinding": RunnerRoleBinding(env).Labels,
	} {
		if labels[selfhostedv1alpha1.LabelPartOf] != selfhostedv1alpha1.PartOfValue || labels[selfhostedv1alpha1.LabelEnvironment] != testEnvName {
			t.Errorf("%s labels: %v", name, labels)
		}
	}
}

func TestAccessCheckNetworkPolicy(t *testing.T) {
	env := protectedFleet()
	apiServer := APIServerNetworkPolicyFromAddrPorts(env, []netip.AddrPort{netip.MustParseAddrPort("172.18.0.2:6443")})
	np := AccessCheckNetworkPolicy(env, apiServer)
	if np.Name != testEnvName+"-egress-apiserver-check" || np.Name != AccessCheckNetworkPolicyName(env) || np.Namespace != testNamespace || np.Kind != kindNetworkPolicy {
		t.Fatalf("identity wrong: %+v", np.ObjectMeta)
	}
	if len(np.Labels) != 2 || np.Labels[selfhostedv1alpha1.LabelEnvironment] != testEnvName || np.Labels[selfhostedv1alpha1.LabelPartOf] != selfhostedv1alpha1.PartOfValue {
		t.Fatalf("labels wrong: %v", np.Labels)
	}
	wantSel := map[string]string{
		selfhostedv1alpha1.LabelEnvironment: testEnvName,
		selfhostedv1alpha1.LabelRole:        selfhostedv1alpha1.RoleRunner,
		selfhostedv1alpha1.LabelAccessCheck: labelTrue,
	}
	if !reflect.DeepEqual(np.Spec.PodSelector.MatchLabels, wantSel) {
		t.Fatalf("must select only the pods that run the check: %v", np.Spec.PodSelector.MatchLabels)
	}
	if !slices.Equal(np.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}) || !reflect.DeepEqual(np.Spec.Egress, apiServer.Spec.Egress) {
		t.Fatalf("must copy the API server egress rule: %+v", np.Spec)
	}
	np.Spec.Egress[0].To[0].IPBlock.CIDR = "10.0.0.1/32"
	if apiServer.Spec.Egress[0].To[0].IPBlock.CIDR != "172.18.0.2/32" {
		t.Error("the copy must not share the API server policy's rule")
	}
}

func TestRunnerRBACTreatsATemplateThatNamesDefaultAsNamingNone(t *testing.T) {
	for _, name := range []string{"", defaultServiceAccount} {
		env := protectedFleet()
		env.Spec.Runner.PodTemplate.ServiceAccountName = name
		if got := RunnerServiceAccountName(env); got != testRunnerSA {
			t.Errorf("%q: service account name %q", name, got)
		}
		if sa := RunnerServiceAccount(env); sa == nil || sa.Name != testRunnerSA {
			t.Errorf("%q: the operator creates %s: %+v", name, testRunnerSA, sa)
		}
		if want := []rbacv1.Subject{{Kind: kindSA, Name: testRunnerSA, Namespace: testNamespace}}; !slices.Equal(RunnerRoleBinding(env).Subjects, want) {
			t.Errorf("%q: subjects %+v", name, RunnerRoleBinding(env).Subjects)
		}
		if _, spec := checkedFleetPod(t, env); spec.ServiceAccountName != testRunnerSA {
			t.Errorf("%q: the pod runs as %q", name, spec.ServiceAccountName)
		}
	}
}

func TestRunnerRoleBindingNeverBindsDefault(t *testing.T) {
	for _, name := range []string{"", defaultServiceAccount, testRefusalSA} {
		for _, env := range []*selfhostedv1alpha1.ClaudeEnvironment{protectedFleet(), protectedPool()} {
			env.Spec.Runner.PodTemplate.ServiceAccountName = name
			for _, s := range RunnerRoleBinding(env).Subjects {
				if s.Name == defaultServiceAccount {
					t.Errorf("%q: the default ServiceAccount must never be bound: %+v", name, s)
				}
			}
		}
	}
}

func TestRunsCurrentAccessCheck(t *testing.T) {
	both(t, func(t *testing.T, env *selfhostedv1alpha1.ClaudeEnvironment, meta metav1.ObjectMeta, spec corev1.PodSpec) {
		pod := &corev1.Pod{ObjectMeta: meta, Spec: spec}
		if !RunsCurrentAccessCheck(pod, env) {
			t.Fatal("a pod built from the current settings runs the current check")
		}
		for name, edit := range map[string]func(e *selfhostedv1alpha1.ClaudeEnvironment){
			"mode": func(e *selfhostedv1alpha1.ClaudeEnvironment) {
				e.Spec.Authorization.Mode = selfhostedv1alpha1.AuthorizationAudit
			},
			"ConfigMap name": func(e *selfhostedv1alpha1.ClaudeEnvironment) {
				e.Spec.Authorization.AllowedAccountsFrom.ConfigMapKeyRef.Name = "renamed-list"
			},
			"ConfigMap key": func(e *selfhostedv1alpha1.ClaudeEnvironment) {
				e.Spec.Authorization.AllowedAccountsFrom.ConfigMapKeyRef.Key = "renamed-key"
			},
		} {
			changed := env.DeepCopy()
			edit(changed)
			if RunsCurrentAccessCheck(pod, changed) {
				t.Errorf("a pod built before the %s changed does not run the current check", name)
			}
		}
		unlabelled := pod.DeepCopy()
		delete(unlabelled.Labels, selfhostedv1alpha1.LabelAccessCheck)
		if RunsCurrentAccessCheck(unlabelled, env) {
			t.Error("a pod without the label does not run the check")
		}
		noInstaller := pod.DeepCopy()
		noInstaller.Spec.InitContainers = noInstaller.Spec.InitContainers[1:]
		if RunsCurrentAccessCheck(noInstaller, env) {
			t.Error("a pod without the installer does not run the check")
		}
	})
}

func TestRunsAccessCheckInAuditMode(t *testing.T) {
	_, audit := checkedPoolPod(t, protect(protectedPool(), selfhostedv1alpha1.AuthorizationAudit))
	if !RunsAccessCheckInAuditMode(&corev1.Pod{Spec: audit}) {
		t.Error("a pod built for an Audit environment runs the check in Audit mode")
	}
	_, enforce := checkedPoolPod(t, protectedPool())
	if RunsAccessCheckInAuditMode(&corev1.Pod{Spec: enforce}) {
		t.Error("a pod built for an Enforce environment does not run the check in Audit mode")
	}
	noInstaller := audit.DeepCopy()
	noInstaller.InitContainers = noInstaller.InitContainers[1:]
	if RunsAccessCheckInAuditMode(&corev1.Pod{Spec: *noInstaller}) {
		t.Error("a pod without the installer does not run the check in Audit mode")
	}
	notJSON := audit.DeepCopy()
	args := notJSON.InitContainers[0].Args
	args[len(args)-1] = "audit"
	if RunsAccessCheckInAuditMode(&corev1.Pod{Spec: *notJSON}) {
		t.Error("a pod whose settings are not JSON does not run the check in Audit mode")
	}
}

// withWrapper gives env a wrapper script.
func withWrapper(env *selfhostedv1alpha1.ClaudeEnvironment) *selfhostedv1alpha1.ClaudeEnvironment {
	env.Spec.Runner.WrapperScript = &selfhostedv1alpha1.ConfigMapKeyRef{Name: "check-wrapper", Key: "around-claude.sh"}
	return env
}

func TestWithAccessCheckReplacesTheWrapperOnAPoolWithExtraArgs(t *testing.T) {
	env := withWrapper(protectedPool())
	env.Spec.Runner.ExtraArgs = protectedFleet().Spec.Runner.ExtraArgs
	_, spec := checkedPoolPod(t, env)
	joined := strings.Join(runnerContainer(t, spec).Args, " ")
	if strings.Count(joined, "--exec-path") != 1 || strings.Contains(joined, WrapperMountPath) ||
		!strings.HasSuffix(joined, "--exec-path "+AccessCheckMountPath+"/"+AccessCheckName+" --some-flag --") {
		t.Errorf("the check takes the wrapper's place, before the extraArgs: %s", joined)
	}
	if s := settingsOf(t, spec); s.NextProgram != WrapperMountPath+"/"+env.Spec.Runner.WrapperScript.Key {
		t.Errorf("the check hands over to the wrapper: %+v", s)
	}
}

func TestWithAccessCheckRefusesArgsItDoesNotExpect(t *testing.T) {
	const secretArg = "--token=s3cr3t-value"
	for name, edit := range map[string]func(c *corev1.Container){
		"no wrapper --exec-path before the extraArgs": func(c *corev1.Container) {
			c.Args = slices.Delete(c.Args, len(c.Args)-5, len(c.Args)-3)
		},
		"extraArgs not at the end": func(c *corev1.Container) { c.Args = append(c.Args, "--late") },
	} {
		t.Run(name, func(t *testing.T) {
			env := withWrapper(protectedFleet())
			env.Spec.Runner.ExtraArgs = append(env.Spec.Runner.ExtraArgs, secretArg)
			tmpl := FixedDeployment(env, "hash", nil).Spec.Template
			for i := range tmpl.Spec.Containers {
				if tmpl.Spec.Containers[i].Name == RunnerContainerName {
					edit(&tmpl.Spec.Containers[i])
				}
			}
			err := WithAccessCheck(&tmpl.ObjectMeta, &tmpl.Spec, env, testOperatorImage)
			if err == nil {
				t.Fatalf("want an error, got args %v", runnerContainer(t, tmpl.Spec).Args)
			}
			if !strings.Contains(err.Error(), "do not end with the wrapper's --exec-path and the extraArgs") {
				t.Errorf("the error must say why: %v", err)
			}
			if strings.Contains(err.Error(), secretArg) || strings.Contains(err.Error(), "--some-flag") {
				t.Errorf("the error must not include the runner's arguments: %v", err)
			}
		})
	}
}

func TestWithAccessCheckReturnsNoErrorForTheArgsRunnerArgsBuilds(t *testing.T) {
	for name, env := range map[string]*selfhostedv1alpha1.ClaudeEnvironment{
		"protected fleet":              protectedFleet(),
		"protected fleet with wrapper": withWrapper(protectedFleet()),
		"protected pool":               protectedPool(),
		"protected pool with wrapper":  withWrapper(protectedPool()),
	} {
		t.Run(name, func(t *testing.T) {
			// checkedFleetPod and checkedPoolPod fail the test on an error.
			var spec corev1.PodSpec
			if env.Spec.OnDemand != nil {
				_, spec = checkedPoolPod(t, env)
			} else {
				_, spec = checkedFleetPod(t, env)
			}
			want := append([]string{AccessCheckMountPath + "/" + AccessCheckName}, env.Spec.Runner.ExtraArgs...)
			if args := runnerContainer(t, spec).Args; len(args) <= len(want) || !slices.Equal(args[len(args)-len(want):], want) {
				t.Errorf("the check's path, then the extraArgs: %v", args)
			}
		})
	}
}

func TestRunnerServiceAccountAndItsNameAgree(t *testing.T) {
	for _, sa := range []string{"", "default", "team-runner"} {
		env := protectedFleet()
		env.Spec.Runner.PodTemplate.ServiceAccountName = sa
		created := RunnerServiceAccount(env)
		name := RunnerServiceAccountName(env)
		if (created != nil) != (name == RunnerRBACName(env)) || (created != nil && created.Name != name) {
			t.Errorf("template %q: the operator creates %v and the pods run as %q", sa, created, name)
		}
	}
}

func TestRunnerServiceAccountMountsNoTokenByItself(t *testing.T) {
	sa := RunnerServiceAccount(protectedFleet())
	if a := sa.AutomountServiceAccountToken; a == nil || *a {
		t.Errorf("a pod that names the runner ServiceAccount must get no token unless it asks: %v", a)
	}
	// The pods the operator builds with it set the field themselves, so the
	// ServiceAccount's setting does not change them.
	both(t, func(t *testing.T, _ *selfhostedv1alpha1.ClaudeEnvironment, _ metav1.ObjectMeta, spec corev1.PodSpec) {
		if spec.ServiceAccountName != sa.Name || spec.AutomountServiceAccountToken == nil {
			t.Errorf("pod: service account %q, automount %v", spec.ServiceAccountName, spec.AutomountServiceAccountToken)
		}
	})
}

// probeTiming is the timing of a probe: initial delay, period, failure threshold.
func probeTiming(p *corev1.Probe) [3]int32 {
	return [3]int32{p.InitialDelaySeconds, p.PeriodSeconds, p.FailureThreshold}
}

func TestWithAccessCheckProbesAFleetRunnersReadinessSooner(t *testing.T) {
	plain := runnerContainer(t, FixedDeployment(testEnv(), "hash", nil).Spec.Template.Spec)
	_, spec := checkedFleetPod(t, protectedFleet())
	c := runnerContainer(t, spec)
	if got, want := probeTiming(c.ReadinessProbe), [3]int32{1, 2, 15}; got != want {
		t.Errorf("readiness timing: got %v want %v", got, want)
	}
	// Only the timing changes: path, port, timeout and success threshold stay.
	ready := c.ReadinessProbe.DeepCopy()
	ready.InitialDelaySeconds, ready.PeriodSeconds, ready.FailureThreshold = plain.ReadinessProbe.InitialDelaySeconds, plain.ReadinessProbe.PeriodSeconds, plain.ReadinessProbe.FailureThreshold
	if !reflect.DeepEqual(ready, plain.ReadinessProbe) {
		t.Errorf("readiness probe: got %+v want %+v apart from its timing", c.ReadinessProbe, plain.ReadinessProbe)
	}
	if !reflect.DeepEqual(c.LivenessProbe, plain.LivenessProbe) {
		t.Errorf("liveness probe: got %+v want %+v", c.LivenessProbe, plain.LivenessProbe)
	}

	// Every other runner pod keeps 5 and 10 and the default threshold.
	unchanged := [3]int32{5, 10, 0}
	_, standby := checkedPoolPod(t, protectedPool())
	for name, s := range map[string]corev1.PodSpec{
		"unprotected fleet": FixedDeployment(testEnv(), "hash", nil).Spec.Template.Spec,
		"on-demand runner":  OnDemandRunnerPod(onDemandEnv(), testRunner(), "hash", nil).Spec,
		"warm pool standby": standby,
	} {
		if got := probeTiming(runnerContainer(t, s).ReadinessProbe); got != unchanged {
			t.Errorf("%s: readiness timing %v want %v", name, got, unchanged)
		}
	}
}
