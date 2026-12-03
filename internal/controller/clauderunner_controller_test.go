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
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/metrics"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/metrics/metricstest"
)

func onDemandEnvObj(ns string) *selfhostedv1alpha1.ClaudeEnvironment {
	env := fixedEnv(ns)
	env.Spec.Fixed = nil
	env.Spec.OnDemand = &selfhostedv1alpha1.OnDemandSpec{RunnerTTLSecondsAfterFinished: ptr.To[int32](300)}
	return env
}

func workOrderSecret(ns, order string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: order + "-work-order", Namespace: ns},
		Data: map[string][]byte{selfhostedv1alpha1.WorkOrderSecretKey: []byte("eyJ.work.order")}}
}

func runnerObj(ns, order string) *selfhostedv1alpha1.ClaudeRunner {
	return &selfhostedv1alpha1.ClaudeRunner{
		ObjectMeta: metav1.ObjectMeta{Name: order, Namespace: ns, Labels: map[string]string{selfhostedv1alpha1.LabelEnvironment: envName, selfhostedv1alpha1.LabelOrderID: order}},
		Spec: selfhostedv1alpha1.ClaudeRunnerSpec{EnvironmentRef: selfhostedv1alpha1.LocalObjectRef{Name: envName}, OrderID: order,
			SessionID: "session_" + order, WorkOrderSecretRef: selfhostedv1alpha1.LocalObjectRef{Name: order + "-work-order"}},
	}
}

// hookWorkOrder is the work-order Secret as the hook creates it: both
// operator labels, type Opaque and the environment as controller owner.
func hookWorkOrder(env *selfhostedv1alpha1.ClaudeEnvironment, order string) *corev1.Secret {
	s := workOrderSecret(env.Namespace, order)
	s.Type = corev1.SecretTypeOpaque
	s.Labels = map[string]string{selfhostedv1alpha1.LabelEnvironment: env.Name, selfhostedv1alpha1.LabelOrderID: order}
	s.OwnerReferences = []metav1.OwnerReference{controllerRefTo(env, "ClaudeEnvironment")}
	return s
}

// controllerRefTo is a controller owner reference without blockOwnerDeletion, as the hook sets it.
func controllerRefTo(owner metav1.Object, kind string) metav1.OwnerReference {
	ref := metav1.NewControllerRef(owner, selfhostedv1alpha1.GroupVersion.WithKind(kind))
	ref.BlockOwnerDeletion = nil
	return *ref
}

// ownedBy makes the created environment the runner's controller owner, as the hook does.
func ownedBy(r *selfhostedv1alpha1.ClaudeRunner, env *selfhostedv1alpha1.ClaudeEnvironment) *selfhostedv1alpha1.ClaudeRunner {
	r.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(env, selfhostedv1alpha1.GroupVersion.WithKind("ClaudeEnvironment"))}
	return r
}

func runnerPhase(ctx context.Context, key types.NamespacedName) func() (selfhostedv1alpha1.RunnerPhase, error) {
	return func() (selfhostedv1alpha1.RunnerPhase, error) {
		r := &selfhostedv1alpha1.ClaudeRunner{}
		if err := k8sClient.Get(ctx, key, r); err != nil {
			return "", err
		}
		return r.Status.Phase, nil
	}
}

func setPodPhase(ctx context.Context, key types.NamespacedName, phase corev1.PodPhase, term *corev1.ContainerStateTerminated) {
	pod := &corev1.Pod{}
	ExpectWithOffset(1, k8sClient.Get(ctx, key, pod)).To(Succeed())
	now := metav1.Now()
	pod.Status.Phase = phase
	pod.Status.StartTime = &now
	state := corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: now}}
	if term != nil {
		state = corev1.ContainerState{Terminated: term}
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "runner", State: state}}
	ExpectWithOffset(1, k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

// holdDeletion makes pod behave as it would on a node, which envtest has not:
// bound, so a delete keeps its grace period, and held by a finalizer, so it
// stays visible with a deletionTimestamp, as until the kubelet has stopped it.
func holdDeletion(ctx context.Context, pod *corev1.Pod) {
	ExpectWithOffset(1, k8sClient.Patch(ctx, pod, client.RawPatch(types.MergePatchType,
		[]byte(`{"metadata":{"finalizers":["example.com/keep"]}}`)))).To(Succeed())
	DeferCleanup(func(ctx context.Context) {
		Expect(client.IgnoreNotFound(k8sClient.Patch(ctx, pod, client.RawPatch(types.MergePatchType,
			[]byte(`{"metadata":{"finalizers":null}}`))))).To(Succeed())
	})
	ExpectWithOffset(1, k8sClient.SubResource("binding").Create(ctx, pod, &corev1.Binding{
		ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace},
		Target:     corev1.ObjectReference{Kind: "Node", Name: "node-a"}})).To(Succeed())
}

var _ = Describe("ClaudeRunner controller", func() {
	ctx := context.Background()

	It("creates a single-session pod from the work order and follows it to Running", func() {
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Expect(k8sClient.Create(ctx, hookWorkOrder(env, "order-1"))).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-1"), env)
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)

		pod := &corev1.Pod{}
		Eventually(func() error { return k8sClient.Get(ctx, key, pod) }, timeout, interval).Should(Succeed())
		Expect(pod.Spec.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
		Expect(pod.OwnerReferences[0].Kind).To(Equal("ClaudeRunner"))
		Expect(pod.Spec.Volumes[0].Secret.SecretName).To(Equal("order-1-work-order"))
		Expect(pod.Labels[selfhostedv1alpha1.LabelSessionID]).To(Equal("session_order-1"))
		Expect(pod.Spec.Containers[0].Args).To(ContainElements("--capacity", "1"))

		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerPending))
		Eventually(func() []string {
			got := &selfhostedv1alpha1.ClaudeRunner{}
			_ = k8sClient.Get(ctx, key, got)
			return got.Finalizers
		}, timeout, interval).Should(ContainElement(selfhostedv1alpha1.RunnerFinalizer))

		setPodPhase(ctx, key, corev1.PodRunning, nil)
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.PodName).To(Equal("order-1"))
		Expect(got.Status.StartedAt).NotTo(BeNil())
		Expect(got.Status.Conditions).To(ContainElement(HaveField("Type", selfhostedv1alpha1.ConditionRunnerReady)))
	})

	It("mounts each host-config key as a plain file in the runner pod", func() {
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		env.Spec.Runner.HostConfig = &selfhostedv1alpha1.ConfigMapRef{Name: hostConfigName}
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: hostConfigName, Namespace: ns},
			Data: map[string]string{settingsKey: "{}", "capture-reply.sh": "exit 0"}})).To(Succeed())
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Expect(k8sClient.Create(ctx, hookWorkOrder(env, "order-cfg"))).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-cfg"), env)
		Expect(k8sClient.Create(ctx, r)).To(Succeed())

		pod := &corev1.Pod{}
		Eventually(func() error { return k8sClient.Get(ctx, client.ObjectKeyFromObject(r), pod) }, timeout, interval).Should(Succeed())
		Expect(pod.Spec.Containers[0].VolumeMounts).To(ContainElements(
			corev1.VolumeMount{Name: hostConfigVolume, MountPath: builders.HostConfigMountPath + "/capture-reply.sh", SubPath: "capture-reply.sh", ReadOnly: true},
			corev1.VolumeMount{Name: hostConfigVolume, MountPath: builders.HostConfigMountPath + "/" + settingsKey, SubPath: settingsKey, ReadOnly: true},
		))
		Expect(pod.Spec.Containers[0].VolumeMounts).NotTo(ContainElement(HaveField("MountPath", builders.HostConfigMountPath)))
	})

	It("records Succeeded then garbage-collects the runner, pod and secret after the TTL", func() {
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		env.Spec.OnDemand.RunnerTTLSecondsAfterFinished = ptr.To[int32](3)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Expect(k8sClient.Create(ctx, hookWorkOrder(env, "order-2"))).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-2"), env)
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)
		Eventually(func() error { return k8sClient.Get(ctx, key, &corev1.Pod{}) }, timeout, interval).Should(Succeed())

		setPodPhase(ctx, key, corev1.PodSucceeded, &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: metav1.Now()})
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerSucceeded))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.FinishedAt).NotTo(BeNil())

		Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, &selfhostedv1alpha1.ClaudeRunner{})) }, 20*time.Second, interval).Should(BeTrue())
		Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Pod{})) }, timeout, interval).Should(BeTrue())
	})

	It("records Failed with a redacted exit message", func() {
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Expect(k8sClient.Create(ctx, hookWorkOrder(env, "order-3"))).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-3"), env)
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)
		Eventually(func() error { return k8sClient.Get(ctx, key, &corev1.Pod{}) }, timeout, interval).Should(Succeed())
		setPodPhase(ctx, key, corev1.PodFailed, &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error", FinishedAt: metav1.Now(),
			Message: "[runner:fatal] RegisterRunner auth failed for someone@example.com"})
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonPodFailed))
		Expect(got.Status.Message).To(ContainSubstring("exit code 1"))
		Expect(got.Status.Message).NotTo(ContainSubstring("example.com"))
	})

	It("marks a pod that never starts within expectedSpawnSeconds as SpawnTimeout and deletes it", func() {
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		env.Spec.OnDemand.Orchestrator.ExpectedSpawnSeconds = 30
		env.Spec.OnDemand.Orchestrator.HookTimeoutSeconds = 15 // the CRD requires hookTimeoutSeconds >= 15 and hookTimeoutSeconds + 5 < expectedSpawnSeconds
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Expect(k8sClient.Create(ctx, hookWorkOrder(env, "order-4"))).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-4"), env)
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerPending))

		clock.Shift(2 * time.Minute)
		DeferCleanup(func() { clock.Shift(0) })
		Expect(k8sClient.Get(ctx, key, r)).To(Succeed())
		r.Annotations = map[string]string{"test/poke": "1"}
		Expect(k8sClient.Update(ctx, r)).To(Succeed())

		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonSpawnTimeout))
		Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Pod{})) }, timeout, interval).Should(BeTrue())
	})

	It("fails cleanly when the work-order Secret is still missing at the spawn deadline", func() {
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		env.Spec.OnDemand.Orchestrator.ExpectedSpawnSeconds = 21
		env.Spec.OnDemand.Orchestrator.HookTimeoutSeconds = 15 // the CRD requires hookTimeoutSeconds >= 15 and hookTimeoutSeconds + 5 < expectedSpawnSeconds
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-5"), env)
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerPending))
		Eventually(runnerPhase(ctx, key), 40*time.Second, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonWorkOrderMissing))
		Consistently(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Pod{})) }, 2*time.Second, interval).Should(BeTrue())
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeFailed)).To(Equal(1.0))
	})

	It("waits for a work-order Secret that lands after the ClaudeRunner", func() {
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-9"), env)
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)
		Eventually(func() string {
			got := &selfhostedv1alpha1.ClaudeRunner{}
			_ = k8sClient.Get(ctx, key, got)
			return string(got.Status.Phase) + "/" + got.Status.Reason
		}, timeout, interval).Should(Equal(string(selfhostedv1alpha1.RunnerPending) + "/" + selfhostedv1alpha1.ReasonWorkOrderMissing))
		Expect(k8sClient.Create(ctx, hookWorkOrder(env, "order-9"))).To(Succeed())

		Eventually(func() error { return k8sClient.Get(ctx, key, &corev1.Pod{}) }, timeout, interval).Should(Succeed())
		Eventually(func() string {
			got := &selfhostedv1alpha1.ClaudeRunner{}
			_ = k8sClient.Get(ctx, key, got)
			return got.Status.PodName
		}, timeout, interval).Should(Equal("order-9"))
		Expect(runnerPhase(ctx, key)()).To(Equal(selfhostedv1alpha1.RunnerPending))
	})

	It("fails a runner whose pod disappears instead of starting a second pod", func() {
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Expect(k8sClient.Create(ctx, hookWorkOrder(env, "order-10"))).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-10"), env)
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)
		Eventually(func() error { return k8sClient.Get(ctx, key, &corev1.Pod{}) }, timeout, interval).Should(Succeed())
		setPodPhase(ctx, key, corev1.PodRunning, nil)
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))

		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, key, pod)).To(Succeed())
		Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonPodLost))
		Consistently(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Pod{})) }, 3*time.Second, interval).Should(BeTrue())
	})

	It("fails a runner whose pod is deleted while it runs, whatever the runner reports afterwards", func() {
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Expect(k8sClient.Create(ctx, hookWorkOrder(env, "order-deleted"))).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-deleted"), env)
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)
		pod := &corev1.Pod{}
		Eventually(func() error { return k8sClient.Get(ctx, key, pod) }, timeout, interval).Should(Succeed())
		holdDeletion(ctx, pod)
		setPodPhase(ctx, key, corev1.PodRunning, nil)
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))

		Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(30))).To(Succeed())
		Expect(k8sClient.Get(ctx, key, pod)).To(Succeed())
		Expect(pod.DeletionGracePeriodSeconds).To(HaveValue(Equal(int64(30))), "the bound pod keeps its grace period")
		want := "runner pod " + pod.Name + " was deleted before it finished"
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonPodLost))
		Expect(got.Status.Message).To(Equal(want))
		Eventually(eventMessages(ctx, ns, selfhostedv1alpha1.ReasonPodLost), timeout, interval).Should(ConsistOf(want))

		By("keeping the outcome when the runner then hands the session back and exits 0")
		setPodPhase(ctx, key, corev1.PodSucceeded, &corev1.ContainerStateTerminated{ExitCode: 0, FinishedAt: metav1.Now()})
		Consistently(func() string {
			cur := &selfhostedv1alpha1.ClaudeRunner{}
			_ = k8sClient.Get(ctx, key, cur)
			return string(cur.Status.Phase) + "/" + cur.Status.Reason
		}, "2s", interval).Should(Equal(string(selfhostedv1alpha1.RunnerFailed) + "/" + selfhostedv1alpha1.ReasonPodLost))
	})

	It("refuses a runner whose controller owner is not the environment it names", func() {
		ns := newNamespace(ctx)
		owner := onDemandEnvObj(ns)
		Expect(k8sClient.Create(ctx, owner)).To(Succeed())
		named := onDemandEnvObj(ns)
		named.Name = "other"
		Expect(k8sClient.Create(ctx, named)).To(Succeed())
		Expect(k8sClient.Create(ctx, hookWorkOrder(named, "order-11"))).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-11"), owner)
		r.Spec.EnvironmentRef.Name = named.Name
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)

		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonEnvironmentMismatch))
		Consistently(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Pod{})) }, 2*time.Second, interval).Should(BeTrue())
	})

	It("refuses a runner whose controller owner has the environment's name but another UID", func() {
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Expect(k8sClient.Create(ctx, hookWorkOrder(env, "order-12"))).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-12"), env)
		r.OwnerReferences[0].UID = types.UID("00000000-0000-0000-0000-000000000000")
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)

		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonEnvironmentMismatch))
		Expect(got.Status.Message).To(ContainSubstring("UID"))
		Consistently(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Pod{})) }, 2*time.Second, interval).Should(BeTrue())
	})

	It("adopts a pod it controls that already exists without counting or announcing a second creation", func() {
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-13"), env)
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)
		// Without its work order the runner waits, so the pod below is there first.
		Eventually(func() string {
			got := &selfhostedv1alpha1.ClaudeRunner{}
			_ = k8sClient.Get(ctx, key, got)
			return got.Status.Reason
		}, timeout, interval).Should(Equal(selfhostedv1alpha1.ReasonWorkOrderMissing))
		Expect(k8sClient.Get(ctx, key, r)).To(Succeed())
		// No role label, so the manager's pod cache never sees it and the
		// create runs into AlreadyExists.
		Expect(k8sClient.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "order-13", Namespace: ns,
			OwnerReferences: []metav1.OwnerReference{controllerRefTo(r, "ClaudeRunner")}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "runner", Image: runnerImage}}}})).To(Succeed())
		Expect(k8sClient.Create(ctx, hookWorkOrder(env, "order-13"))).To(Succeed())

		Eventually(func() string {
			got := &selfhostedv1alpha1.ClaudeRunner{}
			_ = k8sClient.Get(ctx, key, got)
			return got.Status.PodName
		}, timeout, interval).Should(Equal("order-13"))
		Expect(runnerPhase(ctx, key)()).To(Equal(selfhostedv1alpha1.RunnerPending))
		Consistently(eventCount(ctx, ns, "PodCreated"), 2*time.Second, interval).Should(Equal(int32(0)))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeCreated)).To(Equal(0.0))
	})

	DescribeTable("never adopts a pod with the runner's name that it does not control, and leaves that pod alone",
		func(podLabels map[string]string) {
			ns := newNamespace(ctx)
			env := onDemandEnvObj(ns)
			env.Spec.OnDemand.RunnerTTLSecondsAfterFinished = ptr.To[int32](3)
			Expect(k8sClient.Create(ctx, env)).To(Succeed())
			Expect(k8sClient.Create(ctx, hookWorkOrder(env, "order-16"))).To(Succeed())
			foreign := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "order-16", Namespace: ns, Labels: podLabels},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: runnerImage}}}}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
			r := ownedBy(runnerObj(ns, "order-16"), env)
			Expect(k8sClient.Create(ctx, r)).To(Succeed())
			key := client.ObjectKeyFromObject(r)

			Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
			got := &selfhostedv1alpha1.ClaudeRunner{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonPodMismatch))
			Expect(got.Status.PodName).To(BeEmpty())
			Expect(eventCount(ctx, ns, selfhostedv1alpha1.ReasonPodMismatch)()).To(Equal(int32(1)))
			Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeFailed)).To(Equal(1.0))

			By("deleting the runner after its TTL without touching the foreign pod")
			Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, &selfhostedv1alpha1.ClaudeRunner{})) }, 20*time.Second, interval).Should(BeTrue())
			pod := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, key, pod)).To(Succeed())
			Expect(pod.UID).To(Equal(foreign.UID))
			Expect(pod.DeletionTimestamp).To(BeNil())
			Expect(pod.OwnerReferences).To(BeEmpty())
			Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeFailed)).To(Equal(1.0))
		},
		Entry("a pod the manager's cache holds", map[string]string{selfhostedv1alpha1.LabelRole: selfhostedv1alpha1.RoleRunner}),
		Entry("a pod only the API server knows", nil),
	)

	DescribeTable("refuses a work-order Secret that does not belong to the runner's environment",
		func(mutate func(s *corev1.Secret)) {
			ns := newNamespace(ctx)
			env := onDemandEnvObj(ns)
			Expect(k8sClient.Create(ctx, env)).To(Succeed())
			s := hookWorkOrder(env, "order-17")
			mutate(s)
			Expect(k8sClient.Create(ctx, s)).To(Succeed())
			r := ownedBy(runnerObj(ns, "order-17"), env)
			Expect(k8sClient.Create(ctx, r)).To(Succeed())
			key := client.ObjectKeyFromObject(r)

			Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
			got := &selfhostedv1alpha1.ClaudeRunner{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonWorkOrderMismatch))
			Expect(got.Status.Message).To(ContainSubstring("order-17-work-order"))
			Consistently(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Pod{})) }, 2*time.Second, interval).Should(BeTrue())
			Expect(eventCount(ctx, ns, selfhostedv1alpha1.ReasonWorkOrderMismatch)()).To(Equal(int32(1)))
			Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeFailed)).To(Equal(1.0))
		},
		Entry("labelled for another environment", func(s *corev1.Secret) {
			s.Labels[selfhostedv1alpha1.LabelEnvironment] = "other-environment"
		}),
		Entry("without the environment label", func(s *corev1.Secret) {
			delete(s.Labels, selfhostedv1alpha1.LabelEnvironment)
		}),
		Entry("controlled by another ClaudeEnvironment UID", func(s *corev1.Secret) {
			s.OwnerReferences[0].UID = types.UID("00000000-0000-0000-0000-000000000000")
		}),
		Entry("without a controller owner", func(s *corev1.Secret) {
			s.OwnerReferences = nil
		}),
		Entry("controlled by a ClaudeRunner with a foreign UID", func(s *corev1.Secret) {
			s.OwnerReferences[0].Kind = "ClaudeRunner"
			s.OwnerReferences[0].Name = "order-17"
			s.OwnerReferences[0].UID = types.UID("00000000-0000-0000-0000-000000000000")
		}),
	)

	It("accepts a work order already handed to the ClaudeRunner", func() {
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-18"), env)
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)
		Eventually(func() string {
			got := &selfhostedv1alpha1.ClaudeRunner{}
			_ = k8sClient.Get(ctx, key, got)
			return got.Status.Reason
		}, timeout, interval).Should(Equal(selfhostedv1alpha1.ReasonWorkOrderMissing))
		Expect(k8sClient.Get(ctx, key, r)).To(Succeed())
		// The hook's merge patch replaces the owner references with the runner alone.
		s := hookWorkOrder(env, "order-18")
		s.OwnerReferences = []metav1.OwnerReference{controllerRefTo(r, "ClaudeRunner")}
		Expect(k8sClient.Create(ctx, s)).To(Succeed())

		Eventually(func() error { return k8sClient.Get(ctx, key, &corev1.Pod{}) }, timeout, interval).Should(Succeed())
		Eventually(func() (string, error) {
			got := &selfhostedv1alpha1.ClaudeRunner{}
			return got.Status.PodName, k8sClient.Get(ctx, key, got)
		}, timeout, interval).Should(Equal("order-18"))
		Consistently(runnerPhase(ctx, key), "2s", interval).ShouldNot(Equal(selfhostedv1alpha1.RunnerFailed))
	})

	It("counts a spawn timeout once when the status update after the pod delete conflicts", func() {
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		env.Spec.OnDemand.Orchestrator.ExpectedSpawnSeconds = 30
		env.Spec.OnDemand.Orchestrator.HookTimeoutSeconds = 15
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Expect(k8sClient.Create(ctx, hookWorkOrder(env, "order-15"))).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-15"), env)
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerPending))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeFailed)).To(Equal(0.0))

		// The first status update the reconciler sends once the pod is gone
		// loses to a concurrent write of the runner, a genuine conflict.
		var raced atomic.Bool
		runnerClient.onStatusUpdate(func(obj client.Object) {
			if obj.GetNamespace() != ns || obj.GetName() != key.Name || raced.Load() {
				return
			}
			if !apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Pod{})) {
				return
			}
			raced.Store(true)
			_ = retry.RetryOnConflict(retry.DefaultRetry, func() error {
				cur := &selfhostedv1alpha1.ClaudeRunner{}
				if err := k8sClient.Get(ctx, key, cur); err != nil {
					return err
				}
				cur.Annotations = map[string]string{"test/race": "1"}
				return k8sClient.Update(ctx, cur)
			})
		})
		clock.Shift(2 * time.Minute)
		DeferCleanup(func() { clock.Shift(0) })
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			cur := &selfhostedv1alpha1.ClaudeRunner{}
			if err := k8sClient.Get(ctx, key, cur); err != nil {
				return err
			}
			cur.Annotations = map[string]string{"test/timeout": "1"}
			return k8sClient.Update(ctx, cur)
		})).To(Succeed())

		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
		Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Pod{})) }, timeout, interval).Should(BeTrue())
		Eventually(raced.Load, timeout, interval).Should(BeTrue(), "the race must have run")
		Consistently(func() float64 { return metricstest.RunnersTotal(ns, envName, metrics.OutcomeFailed) }, 3*time.Second, interval).Should(Equal(1.0))
		Expect(metricstest.RunnersTotal(ns, envName, metrics.OutcomeSpawnTimeout)).To(Equal(1.0))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonSpawnTimeout))
	})

	It("fails cleanly when the environment is missing", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, workOrderSecret(ns, "order-6"))).To(Succeed())
		r := runnerObj(ns, "order-6")
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonEnvironmentMissing))
	})

	It("starts a runner whose environment the cache has not seen yet", func() {
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		// The informer can lag behind an environment created moments before its
		// runner: the cached read says NotFound while the API server has it.
		runnerClient.hideEnvironment(client.ObjectKeyFromObject(env))
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Expect(k8sClient.Create(ctx, hookWorkOrder(env, "order-19"))).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-19"), env)
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)
		Eventually(func() error { return k8sClient.Get(ctx, key, &corev1.Pod{}) }, timeout, interval).Should(Succeed())
		Eventually(func() (string, error) {
			got := &selfhostedv1alpha1.ClaudeRunner{}
			return got.Status.PodName, k8sClient.Get(ctx, key, got)
		}, timeout, interval).Should(Equal("order-19"))
		Consistently(func() (*selfhostedv1alpha1.ClaudeRunnerStatus, error) {
			got := &selfhostedv1alpha1.ClaudeRunner{}
			return &got.Status, k8sClient.Get(ctx, key, got)
		}, "2s", interval).Should(And(
			WithTransform(func(s *selfhostedv1alpha1.ClaudeRunnerStatus) bool { return s.Phase.IsTerminal() }, BeFalse()),
			HaveField("Reason", Not(Equal(selfhostedv1alpha1.ReasonEnvironmentMissing)))))
	})

	It("deletes the pod before the runner object disappears", func() {
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Expect(k8sClient.Create(ctx, hookWorkOrder(env, "order-7"))).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-7"), env)
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)
		Eventually(func() error { return k8sClient.Get(ctx, key, &corev1.Pod{}) }, timeout, interval).Should(Succeed())
		setPodPhase(ctx, key, corev1.PodRunning, nil)
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))

		Expect(k8sClient.Delete(ctx, r)).To(Succeed())
		Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Pod{})) }, timeout, interval).Should(BeTrue(),
			fmt.Sprintf("pod %s should be deleted by the finalizer", key))
		Eventually(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, &selfhostedv1alpha1.ClaudeRunner{})) }, timeout, interval).Should(BeTrue())
	})

	It("continues the trace the hook started", func() {
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		Expect(k8sClient.Create(ctx, hookWorkOrder(env, "order-8"))).To(Succeed())
		r := ownedBy(runnerObj(ns, "order-8"), env)
		r.Annotations = map[string]string{selfhostedv1alpha1.AnnotationTraceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		Eventually(runnerPhase(ctx, client.ObjectKeyFromObject(r)), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerPending))
		Eventually(func() bool {
			for _, s := range spanExporter.GetSpans() {
				if s.Name == "clauderunner.reconcile" && s.SpanContext.TraceID().String() == "4bf92f3577b34da6a3ce929d0e0e4736" {
					return true
				}
			}
			return false
		}, timeout, interval).Should(BeTrue())
	})

	It("stops continuing the hook's trace once the runner is terminal", func() {
		const traceID = "5bf92f3577b34da6a3ce929d0e0e4737"
		ns := newNamespace(ctx)
		env := onDemandEnvObj(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		// No work-order Secret and a clock past the spawn deadline: the runner fails at once.
		clock.Shift(5 * time.Minute)
		DeferCleanup(func() { clock.Shift(0) })
		r := ownedBy(runnerObj(ns, "order-14"), env)
		r.Annotations = map[string]string{selfhostedv1alpha1.AnnotationTraceparent: "00-" + traceID + "-00f067aa0ba902b7-01"}
		Expect(k8sClient.Create(ctx, r)).To(Succeed())
		key := client.ObjectKeyFromObject(r)
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))

		// spans counts this runner's reconcile spans, or only those in the hook's trace.
		spans := func(inTrace bool) int {
			n := 0
			for _, s := range spanExporter.GetSpans() {
				if s.Name != "clauderunner.reconcile" || (inTrace && s.SpanContext.TraceID().String() != traceID) {
					continue
				}
				for _, a := range s.Attributes {
					if a.Key == "order_id" && a.Value.AsString() == "order-14" {
						n++
					}
				}
			}
			return n
		}
		// Let the reconciles of the transition itself settle.
		Eventually(func() bool {
			a := spans(false)
			time.Sleep(time.Second)
			return spans(false) == a
		}, timeout, interval).Should(BeTrue())
		allBefore, tracedBefore := spans(false), spans(true)

		Expect(k8sClient.Get(ctx, key, r)).To(Succeed())
		r.Annotations["test/poke"] = "1"
		Expect(k8sClient.Update(ctx, r)).To(Succeed())
		Eventually(func() int { return spans(false) }, timeout, interval).Should(BeNumerically(">", allBefore))
		Expect(spans(true)).To(Equal(tracedBefore))
	})
})

// protectedPool is a warm pool (minIdle 1) with an enforced access list.
func protectedPool(ns string) *selfhostedv1alpha1.ClaudeEnvironment {
	env := restrictedEnv(ns, selfhostedv1alpha1.AuthorizationEnforce)
	env.Spec.OnDemand.Orchestrator.MinIdle = 1
	return env
}

// startStandby creates the work order and the standby runner the hook would
// for a pre-warm request: no session and no account.
func startStandby(ctx context.Context, env *selfhostedv1alpha1.ClaudeEnvironment, order string) types.NamespacedName {
	ExpectWithOffset(1, k8sClient.Create(ctx, hookWorkOrder(env, order))).To(Succeed())
	r := ownedBy(runnerObj(env.Namespace, order), env)
	r.Spec.SessionID, r.Spec.Standby = "", true
	ExpectWithOffset(1, k8sClient.Create(ctx, r)).To(Succeed())
	return client.ObjectKeyFromObject(r)
}

func initContainerNames(pod *corev1.Pod) []string {
	names := make([]string, 0, len(pod.Spec.InitContainers))
	for _, c := range pod.Spec.InitContainers {
		names = append(names, c.Name)
	}
	return names
}

var _ = Describe("ClaudeRunner controller on a protected warm pool", func() {
	ctx := context.Background()
	checkPath := builders.AccessCheckMountPath + "/" + builders.AccessCheckName

	It("gives a standby runner of a protected pool a pod that runs the check", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := protectedPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := startStandby(ctx, env, "order-standby")

		pod := &corev1.Pod{}
		Eventually(func() error { return k8sClient.Get(ctx, key, pod) }, timeout, interval).Should(Succeed())
		Expect(pod.Labels).To(HaveKeyWithValue(selfhostedv1alpha1.LabelAccessCheck, "true"))
		Expect(pod.Spec.InitContainers[0].Name).To(Equal(builders.AccessCheckInitContainerName))
		Expect(pod.Spec.InitContainers[0].Image).To(Equal(testHookImage))
		Expect(pod.Spec.Containers[0].Args).To(ContainElements("--exec-path", checkPath))
		Expect(pod.Spec.ServiceAccountName).To(Equal(envName + "-runner"))

		By("leaving the runner alone while its pod runs: it has no account until a session reaches the check")
		setPodPhase(ctx, key, corev1.PodRunning, nil)
		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))
		Consistently(runnerPhase(ctx, key), "2s", interval).Should(Equal(selfhostedv1alpha1.RunnerRunning))
	})

	It("gives a session-bound runner of a protected pool an ordinary pod", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		env := protectedPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := startRunner(ctx, env, "order-session", alice)

		pod := &corev1.Pod{}
		Eventually(func() error { return k8sClient.Get(ctx, key, pod) }, timeout, interval).Should(Succeed())
		Expect(pod.Labels).NotTo(HaveKey(selfhostedv1alpha1.LabelAccessCheck))
		Expect(initContainerNames(pod)).NotTo(ContainElement(builders.AccessCheckInitContainerName))
		Expect(pod.Spec.Containers[0].Args).NotTo(ContainElement(checkPath))

		By("checking its account against the list as on any on-demand environment")
		Expect(expectStopped(ctx, startRunner(ctx, env, "order-session-denied", bob))).To(ContainSubstring("account " + bob + " is not on"))
	})

	It("fails a standby runner when the operator has no image of its own", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, alice))).To(Succeed())
		runnerReconciler.SetHookImage("")
		DeferCleanup(func() { runnerReconciler.SetHookImage(testHookImage) })
		env := protectedPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := startStandby(ctx, env, "order-no-image")

		Eventually(runnerPhase(ctx, key), timeout, interval).Should(Equal(selfhostedv1alpha1.RunnerFailed))
		got := &selfhostedv1alpha1.ClaudeRunner{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Reason).To(Equal(selfhostedv1alpha1.ReasonUnauthorized))
		Expect(got.Status.Message).To(ContainSubstring("--hook-image"))
		Consistently(func() bool { return apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Pod{})) }, "2s", interval).Should(BeTrue())
	})

	It("does not check a standby runner against the list before its pod exists", func() {
		ns := newNamespace(ctx)
		Expect(k8sClient.Create(ctx, accessList(ns, "# nobody"))).To(Succeed())
		env := protectedPool(ns)
		Expect(k8sClient.Create(ctx, env)).To(Succeed())
		key := startStandby(ctx, env, "order-empty-list")

		pod := &corev1.Pod{}
		Eventually(func() error { return k8sClient.Get(ctx, key, pod) }, timeout, interval).Should(Succeed())
		Expect(pod.Labels).To(HaveKeyWithValue(selfhostedv1alpha1.LabelAccessCheck, "true"))
		Consistently(runnerPhase(ctx, key), "2s", interval).ShouldNot(Equal(selfhostedv1alpha1.RunnerFailed))
	})
})
