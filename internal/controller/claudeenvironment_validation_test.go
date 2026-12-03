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

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
)

func baseEnv(name string) *selfhostedv1alpha1.ClaudeEnvironment {
	return &selfhostedv1alpha1.ClaudeEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: selfhostedv1alpha1.ClaudeEnvironmentSpec{
			EnvironmentSecretRef: selfhostedv1alpha1.SecretKeyRef{Name: envSecretName},
			Runner:               selfhostedv1alpha1.RunnerSpec{Image: "registry.local:5000/runner:2.1.280"},
			Fixed:                &selfhostedv1alpha1.FixedFleetSpec{Replicas: ptr.To[int32](1)},
		},
	}
}

const (
	exampleLockAccount        = "user_01EXAMPLE0000000000000001"
	lockWithAccessListMessage = "authorization cannot be combined with --lock-to-account"
)

// withOnDemandAccessList makes e an on-demand environment with an access list
// naming ConfigMap "allowed", key "accounts".
func withOnDemandAccessList(e *selfhostedv1alpha1.ClaudeEnvironment) {
	e.Spec.Fixed = nil
	e.Spec.OnDemand = &selfhostedv1alpha1.OnDemandSpec{}
	e.Spec.Authorization = &selfhostedv1alpha1.AuthorizationSpec{AllowedAccountsFrom: selfhostedv1alpha1.AccountListSource{
		ConfigMapKeyRef: selfhostedv1alpha1.ConfigMapKeyRef{Name: "allowed", Key: "accounts"}}}
}

const (
	accessListRefPath    = "spec.authorization.allowedAccountsFrom.configMapKeyRef"
	wrapperRefPath       = "spec.runner.wrapperScript"
	wrapperName          = "wrapper"
	wrapperKey           = "wrap.sh"
	configMapNameMessage = "name must be a ConfigMap name: lower-case letters, digits, '-' and '.', " +
		"each part between dots starting and ending with a letter or digit"
	configMapKeyMessage = "key must be a ConfigMap key: letters, digits, '-', '_' and '.'; it must not be '.' and must not start with '..'"
)

// withConfigMapRefs gives e, a fixed fleet, an access list in ConfigMap name
// under key.
func withConfigMapRefs(e *selfhostedv1alpha1.ClaudeEnvironment, name, key string) {
	e.Spec.Authorization = &selfhostedv1alpha1.AuthorizationSpec{AllowedAccountsFrom: selfhostedv1alpha1.AccountListSource{
		ConfigMapKeyRef: selfhostedv1alpha1.ConfigMapKeyRef{Name: name, Key: key}}}
}

var _ = Describe("ClaudeEnvironment CEL validation", func() {
	ctx := context.Background()

	DescribeTable("rejects invalid specs",
		func(mutate func(*selfhostedv1alpha1.ClaudeEnvironment), substrs ...string) {
			env := baseEnv("invalid")
			mutate(env)
			err := k8sClient.Create(ctx, env)
			if err == nil {
				// Every entry uses the name "invalid": remove an object accepted
				// by mistake so that it does not fail the entries after this one.
				Expect(k8sClient.Delete(ctx, env)).To(Succeed())
			}
			Expect(err).To(HaveOccurred())
			for _, substr := range substrs {
				Expect(err.Error()).To(ContainSubstring(substr))
			}
		},
		Entry("both modes", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.OnDemand = &selfhostedv1alpha1.OnDemandSpec{}
		}, "exactly one of spec.fixed or spec.onDemand"),
		Entry("no mode", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Fixed = nil
		}, "exactly one of spec.fixed or spec.onDemand"),
		Entry("onDemand with capacity 2", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Fixed = nil
			e.Spec.OnDemand = &selfhostedv1alpha1.OnDemandSpec{}
			e.Spec.Runner.Capacity = 2
		}, "onDemand requires runner.capacity == 1"),
		Entry("git proxy with capacity 2", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.Capacity = 2
			e.Spec.Runner.Settings.UseAnthropicGitProxy = true
		}, "useAnthropicGitProxy requires runner.capacity == 1"),
		Entry("persistent workspace without lock", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Fixed.PersistentWorkspace = &selfhostedv1alpha1.PersistentWorkspaceSpec{}
		}, "requires runner.settings.lockToAccount"),
		Entry("persistent workspace with empty lock", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Fixed.PersistentWorkspace = &selfhostedv1alpha1.PersistentWorkspaceSpec{}
			e.Spec.Runner.Settings.LockToAccount = ""
		}, "requires runner.settings.lockToAccount"),
		Entry("latest tag", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.Image = "registry.local/runner:latest"
		}, "must not use :latest"),
		Entry("registry port but no tag", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.Image = "registry.local:5000/runner"
		}, "must carry a tag or digest"),
		Entry("empty tag", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.Image = "registry.local/runner:"
		}, "must carry a tag or digest"),
		Entry("empty digest", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.Image = "registry.local/runner@sha256:"
		}, "must carry a tag or digest"),
		Entry("baseDir on a reserved path", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.BaseDir = "/tmp"
		}, "baseDir must not be /etc/claude, /home/runner or /tmp"),
		Entry("user mount on a reserved path", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.PodTemplate.Volumes = []selfhostedv1alpha1.Volume{{Name: "x", EmptyDir: &corev1.EmptyDirVolumeSource{}}}
			e.Spec.Runner.PodTemplate.VolumeMounts = []corev1.VolumeMount{{Name: "x", MountPath: "/etc/claude/hooks"}}
		}, "volumeMounts must not target /etc/claude, /home/runner or /tmp"),
		Entry("user env var with an operator-owned name", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.Env = []corev1.EnvVar{{Name: "SELF_HOSTED_RUNNER_HOST_CONFIG_DIR", Value: "/x"}}
		}, "env may not set operator-owned variables"),
		Entry("volume with two sources", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.PodTemplate.Volumes = []selfhostedv1alpha1.Volume{{Name: "x",
				EmptyDir: &corev1.EmptyDirVolumeSource{}, ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "c"}}}}
		}, "exactly one volume source must be set"),
		Entry("operator-owned flag in extraArgs", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.ExtraArgs = []string{"--capacity=4"}
		}, "operator-owned flags"),
		Entry("egress CIDR out of IPv4 CIDR syntax", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.NetworkPolicy = &selfhostedv1alpha1.NetworkPolicySpec{Enabled: true, EgressCIDRs: []string{testEgressCIDR, "not-a-cidr"}}
		}, "egressCIDRs must be IPv4 CIDRs"),
		Entry("egress CIDR with an octet above 255", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.NetworkPolicy = &selfhostedv1alpha1.NetworkPolicySpec{Enabled: true, EgressCIDRs: []string{"999.1.1.1/8"}}
		}, "egressCIDRs must be IPv4 CIDRs"),
		Entry("orchestrator env over 64 entries", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Fixed = nil
			env := make([]corev1.EnvVar, 65)
			for i := range env {
				env[i] = corev1.EnvVar{Name: fmt.Sprintf("VAR_%d", i), Value: "x"}
			}
			e.Spec.OnDemand = &selfhostedv1alpha1.OnDemandSpec{Orchestrator: selfhostedv1alpha1.OrchestratorSpec{Env: env}}
		}, "must have at most 64 items"),
		Entry("orchestrator env var with an operator-owned name", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Fixed = nil
			e.Spec.OnDemand = &selfhostedv1alpha1.OnDemandSpec{Orchestrator: selfhostedv1alpha1.OrchestratorSpec{
				Env: []corev1.EnvVar{{Name: selfhostedv1alpha1.EnvHookMaxConcurrentRunners, Value: "100"}}}}
		}, "orchestrator.env may not set operator-owned variables"),
		Entry("hook timeout too close to spawn lease", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Fixed = nil
			e.Spec.OnDemand = &selfhostedv1alpha1.OnDemandSpec{Orchestrator: selfhostedv1alpha1.OrchestratorSpec{
				ExpectedSpawnSeconds: 60, HookTimeoutSeconds: 60}}
		}, "hookTimeoutSeconds + 5 must be below"),
		Entry("fixed fleet with an access list and a persistent workspace", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization = accessListSpec(selfhostedv1alpha1.AuthorizationEnforce)
			e.Spec.Fixed.PersistentWorkspace = &selfhostedv1alpha1.PersistentWorkspaceSpec{}
		}, "authorization cannot be combined with fixed.persistentWorkspace"),
		Entry("fixed fleet with an access list and lockToAccount", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization = accessListSpec(selfhostedv1alpha1.AuthorizationEnforce)
			e.Spec.Runner.Settings.LockToAccount = exampleLockAccount
		}, lockWithAccessListMessage),
		Entry("warm pool with an access list and lockToAccount", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			withOnDemandAccessList(e)
			e.Spec.OnDemand.Orchestrator.MinIdle = 1
			e.Spec.Runner.Settings.LockToAccount = exampleLockAccount
		}, lockWithAccessListMessage),
		Entry("access list mode outside Enforce and Audit", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Fixed = nil
			e.Spec.OnDemand = &selfhostedv1alpha1.OnDemandSpec{}
			e.Spec.Authorization = accessListSpec("Deny")
		}, "spec.authorization.mode"),
		Entry("access list refusal outside AtSpawn and InSession", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Fixed = nil
			e.Spec.OnDemand = &selfhostedv1alpha1.OnDemandSpec{}
			e.Spec.Authorization = accessListSpec(selfhostedv1alpha1.AuthorizationEnforce)
			e.Spec.Authorization.Refusal = "InPod"
		}, "spec.authorization.refusal"),
		Entry("access list without a ConfigMap name", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Fixed = nil
			e.Spec.OnDemand = &selfhostedv1alpha1.OnDemandSpec{}
			e.Spec.Authorization = accessListSpec(selfhostedv1alpha1.AuthorizationEnforce)
			e.Spec.Authorization.AllowedAccountsFrom.ConfigMapKeyRef.Name = ""
		}, "spec.authorization.allowedAccountsFrom.configMapKeyRef.name"),
		Entry("access list ConfigMap name of one space", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			withConfigMapRefs(e, " ", "accounts")
		}, accessListRefPath+".name", configMapNameMessage),
		Entry("access list ConfigMap name with an inner space", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			withConfigMapRefs(e, "platform access", "accounts")
		}, accessListRefPath+".name", configMapNameMessage),
		Entry("wrapper script ConfigMap name in upper case", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.WrapperScript = &selfhostedv1alpha1.ConfigMapKeyRef{Name: "Platform-Access", Key: wrapperKey}
		}, wrapperRefPath+".name", configMapNameMessage),
		Entry("access list ConfigMap name over 253 characters", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			withConfigMapRefs(e, strings.Repeat("a", 254), "accounts")
		}, accessListRefPath+".name", "Too long", "253"),
		Entry("wrapper script key of one space", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.WrapperScript = &selfhostedv1alpha1.ConfigMapKeyRef{Name: wrapperName, Key: " "}
		}, wrapperRefPath+".key", configMapKeyMessage),
		Entry("access list key with an inner space", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			withConfigMapRefs(e, "platform-access", "my key")
		}, accessListRefPath+".key", configMapKeyMessage),
		Entry("wrapper script key starting with two dots", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.WrapperScript = &selfhostedv1alpha1.ConfigMapKeyRef{Name: wrapperName, Key: ".." + wrapperKey}
		}, wrapperRefPath+".key", configMapKeyMessage),
		Entry("access list with settings.lockToAccount", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			withOnDemandAccessList(e)
			e.Spec.Runner.Settings.LockToAccount = exampleLockAccount
		}, lockWithAccessListMessage),
		Entry("access list with --lock-to-account in extraArgs", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			withOnDemandAccessList(e)
			e.Spec.Runner.ExtraArgs = []string{"--lock-to-account", exampleLockAccount}
		}, lockWithAccessListMessage),
		Entry("access list with --lock-to-account=value in extraArgs", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			withOnDemandAccessList(e)
			e.Spec.Runner.ExtraArgs = []string{"--lock-to-account=" + exampleLockAccount}
		}, lockWithAccessListMessage),
		Entry("access list with the lock variable in env", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			withOnDemandAccessList(e)
			e.Spec.Runner.Env = []corev1.EnvVar{{Name: "SELF_HOSTED_RUNNER_LOCK_TO_ACCOUNT", Value: exampleLockAccount}}
		}, lockWithAccessListMessage),
	)

	DescribeTable("rejects every operator-owned runner env name",
		func(name string) {
			env := baseEnv("owned-env")
			env.Spec.Runner.Env = []corev1.EnvVar{{Name: name, Value: "x"}}
			err := k8sClient.Create(ctx, env)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("env may not set operator-owned variables"))
		},
		Entry(nil, "SELF_HOSTED_RUNNER_HOST_CONFIG_DIR"),
		Entry(nil, "SELF_HOSTED_RUNNER_CLIENT_LABEL"),
		Entry(nil, "SELF_HOSTED_RUNNER_ENVIRONMENT_SECRET"),
	)

	It("rejects forbidden pod fields at the schema level", func() {
		for _, field := range []string{"hostNetwork", "hostPID", "privileged"} {
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(selfhostedv1alpha1.GroupVersion.WithKind("ClaudeEnvironment"))
			obj.SetName("forbidden-" + strings.ToLower(field))
			obj.SetNamespace("default")
			Expect(unstructured.SetNestedField(obj.Object, "r:1", "spec", "runner", "image")).To(Succeed())
			Expect(unstructured.SetNestedField(obj.Object, map[string]any{"name": "s"}, "spec", "environmentSecretRef")).To(Succeed())
			Expect(unstructured.SetNestedField(obj.Object, map[string]any{}, "spec", "fixed")).To(Succeed())
			Expect(unstructured.SetNestedField(obj.Object, true, "spec", "runner", "podTemplate", field)).To(Succeed())
			err := k8sClient.Create(ctx, obj, client.FieldValidation(metav1.FieldValidationStrict))
			Expect(err).To(HaveOccurred(), field)
			Expect(err.Error()).To(ContainSubstring("unknown field"), field)
		}
	})

	It("refuses an object without a spec with the API server's own message", func() {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(selfhostedv1alpha1.GroupVersion.WithKind("ClaudeEnvironment"))
		// Longer than 45 and with a dot: were the name rules evaluated, the guards of the
		// persistentWorkspace rules would keep them from failing on the missing spec.
		obj.SetName("team." + nameOfLength(maxStatefulEnvName+1))
		obj.SetNamespace("default")
		err := k8sClient.Create(ctx, obj)
		if err == nil {
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, obj) })
		}
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec: Required value"))
		Expect(err.Error()).NotTo(ContainSubstring("no such key"))
	})

	It("handles an environment stored with a ConfigMap reference the new rules refuse", func() {
		// Store the environment as an earlier CRD would have: without the rules on
		// the access list's ConfigMap name and the wrapper script's key.
		crdKey := types.NamespacedName{Name: "claudeenvironments." + selfhostedv1alpha1.GroupVersion.Group}
		crdKind := schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}
		fields := [][]string{
			strings.Split(accessListRefPath+".name", "."),
			strings.Split(wrapperRefPath+".key", "."),
		}
		// setRules sets the x-kubernetes-validations and maxLength of each field to
		// the values in rules; a missing value removes them.
		setRules := func(rules []map[string]any) {
			EventuallyWithOffset(1, func() error {
				crd := &unstructured.Unstructured{}
				crd.SetGroupVersionKind(crdKind)
				if err := k8sClient.Get(ctx, crdKey, crd); err != nil {
					return err
				}
				versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
				for i, path := range fields {
					node := versions[0].(map[string]any)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
					for _, p := range path {
						node = node["properties"].(map[string]any)[p].(map[string]any)
					}
					for _, k := range []string{"x-kubernetes-validations", "maxLength"} {
						if v, ok := rules[i][k]; ok {
							node[k] = v
						} else {
							delete(node, k)
						}
					}
				}
				if err := unstructured.SetNestedSlice(crd.Object, versions, "spec", "versions"); err != nil {
					return err
				}
				return k8sClient.Update(ctx, crd)
			}, timeout, interval).Should(Succeed())
		}
		crd := &unstructured.Unstructured{}
		crd.SetGroupVersionKind(crdKind)
		Expect(k8sClient.Get(ctx, crdKey, crd)).To(Succeed())
		versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
		saved := make([]map[string]any, len(fields))
		for i, path := range fields {
			node := versions[0].(map[string]any)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
			for _, p := range path {
				node = node["properties"].(map[string]any)[p].(map[string]any)
			}
			saved[i] = map[string]any{"x-kubernetes-validations": node["x-kubernetes-validations"], "maxLength": node["maxLength"]}
			Expect(saved[i]["x-kubernetes-validations"]).NotTo(BeNil(), strings.Join(path, "."))
		}
		setRules([]map[string]any{{}, {}})
		DeferCleanup(func() {
			setRules(saved)
			// Wait until the API server enforces the rules again, as the passing path does.
			Eventually(func() error {
				probe := fixedEnv("default")
				probe.Name = "probe"
				withConfigMapRefs(probe, "Platform-Access", "accounts")
				return k8sClient.Create(ctx, probe, client.DryRunAll)
			}, timeout, interval).Should(MatchError(ContainSubstring(configMapNameMessage)))
		})

		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, envSecret(ns, "environment-secret"))).To(Succeed())
		env := fixedEnv(ns)
		withConfigMapRefs(env, "Platform-Access", "accounts")
		env.Spec.Runner.WrapperScript = &selfhostedv1alpha1.ConfigMapKeyRef{Name: wrapperName, Key: "wrap sh"}
		Eventually(func() error { return k8sClient.Create(ctx, env.DeepCopy()) }, timeout, interval).Should(Succeed())
		key := client.ObjectKeyFromObject(env)

		By("upgrading the CRD to one with the rules")
		setRules(saved)
		Eventually(func() error {
			// A dry run: the probe is never stored, whether or not the rules are in force yet.
			probe := fixedEnv(ns)
			probe.Name = "probe"
			withConfigMapRefs(probe, "Platform-Access", "accounts")
			return k8sClient.Create(ctx, probe, client.DryRunAll)
		}, timeout, interval).Should(MatchError(ContainSubstring(configMapNameMessage)))

		// Kubernetes 1.33 is the first release whose API server ratchets these rules
		// on the status subresource; earlier ones refuse every status update.
		info, err := discovery.NewDiscoveryClientForConfigOrDie(cfg).ServerVersion()
		Expect(err).NotTo(HaveOccurred())
		statusRatchets := version.MustParseGeneric(info.GitVersion).AtLeast(version.MajorMinor(1, 33))
		observedGeneration := func() (int64, error) {
			e := &selfhostedv1alpha1.ClaudeEnvironment{}
			err := k8sClient.Get(ctx, key, e)
			return e.Status.ObservedGeneration, err
		}
		got := &selfhostedv1alpha1.ClaudeEnvironment{}

		By(fmt.Sprintf("applying the rules to a status update on Kubernetes %s only before 1.33", info.GitVersion))
		err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, key, got); err != nil {
				return err
			}
			apimeta.SetStatusCondition(&got.Status.Conditions, metav1.Condition{Type: "ProbeRef", Status: metav1.ConditionTrue, Reason: "ProbeRef"})
			return k8sClient.Status().Update(ctx, got)
		})
		if statusRatchets {
			Expect(err).NotTo(HaveOccurred())
		} else {
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(And(ContainSubstring(accessListRefPath+".name"), ContainSubstring(configMapNameMessage),
				ContainSubstring(wrapperRefPath+".key"), ContainSubstring(configMapKeyMessage)))
		}

		By("accepting an edit that leaves the references as they are")
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.Runner.Image = "registry.local/runner:2.1.281" })
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		if statusRatchets {
			Eventually(observedGeneration, timeout, interval).Should(Equal(got.Generation))
			Eventually(condition(ctx, key, selfhostedv1alpha1.ConditionDegraded), timeout, interval).Should(
				haveReason(metav1.ConditionTrue, selfhostedv1alpha1.ReasonAccessListMissing))
		} else {
			Consistently(observedGeneration, 2*time.Second, interval).Should(BeNumerically("<", got.Generation),
				"the operator's status update is refused")
		}

		By("refusing an edit that changes a reference to another value the rules refuse")
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		got.Spec.Runner.WrapperScript.Key = "wrap  sh"
		err = k8sClient.Update(ctx, got)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(And(ContainSubstring(wrapperRefPath+".key"), ContainSubstring(configMapKeyMessage)))

		By("accepting an edit that corrects the references, after which the operator's status updates again")
		updateEnv(ctx, key, func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization.AllowedAccountsFrom.ConfigMapKeyRef.Name = "platform-access"
			e.Spec.Runner.WrapperScript.Key = wrapperKey
		})
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Eventually(observedGeneration, timeout, interval).Should(Equal(got.Generation))
	})

	DescribeTable("accepts valid specs and applies defaults",
		func(mutate func(*selfhostedv1alpha1.ClaudeEnvironment)) {
			env := baseEnv("valid")
			mutate(env)
			customCapacity := env.Spec.Runner.Capacity != 0
			Expect(k8sClient.Create(ctx, env)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, env) })
			if !customCapacity {
				Expect(env.Spec.Runner.Capacity).To(Equal(int32(1)))
			}
			Expect(env.Spec.Runner.BaseDir).To(Equal("/workspace"))
			Expect(*env.Spec.Runner.Settings.HealthPort).To(Equal(int32(8080)))
			Expect(*env.Spec.Runner.Settings.SessionStopGraceSeconds).To(Equal(int32(5)))
			Expect(env.Spec.EnvironmentSecretRef.Key).To(Equal("environment-secret"))
		},
		Entry("tag on registry with port", func(e *selfhostedv1alpha1.ClaudeEnvironment) {}),
		Entry("digest", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.Image = "registry.local/runner@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		}),
		Entry("fixed fleet with capacity 4 and no git proxy", func(e *selfhostedv1alpha1.ClaudeEnvironment) { e.Spec.Runner.Capacity = 4 }),
		Entry("onDemand defaults", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Fixed = nil
			e.Spec.OnDemand = &selfhostedv1alpha1.OnDemandSpec{}
		}),
		Entry("egress CIDR with valid octets", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.NetworkPolicy = &selfhostedv1alpha1.NetworkPolicySpec{Enabled: true, EgressCIDRs: []string{"10.0.0.0/8", "255.255.255.255/32"}}
		}),
		Entry("access list without --lock-to-account", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			withOnDemandAccessList(e)
		}),
		Entry("an access list on a warm pool", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			withOnDemandAccessList(e)
			e.Spec.OnDemand.Orchestrator.MinIdle = 1
		}),
		Entry("accepts an access list on a fixed fleet", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Authorization = accessListSpec(selfhostedv1alpha1.AuthorizationEnforce)
		}),
		Entry("lockToAccount without an access list", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Fixed = nil
			e.Spec.OnDemand = &selfhostedv1alpha1.OnDemandSpec{}
			e.Spec.Runner.Settings.LockToAccount = exampleLockAccount
		}),
		Entry("access list in ConfigMap platform-access, key accounts", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			withConfigMapRefs(e, "platform-access", "accounts")
		}),
		Entry("access list under a dotted ConfigMap name and the key my_key", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			withConfigMapRefs(e, "team.platform-access", "my_key")
		}),
		Entry("access list under a ConfigMap name of 253 characters and the key Accounts", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			withConfigMapRefs(e, strings.Repeat("a", 253), "Accounts")
		}),
		Entry("wrapper script under a dotted ConfigMap name and the key wrap.sh", func(e *selfhostedv1alpha1.ClaudeEnvironment) {
			e.Spec.Runner.WrapperScript = &selfhostedv1alpha1.ConfigMapKeyRef{Name: "team." + wrapperName, Key: wrapperKey}
		}),
	)
})
