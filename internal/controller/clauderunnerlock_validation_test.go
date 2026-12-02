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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
)

var _ = Describe("ClaudeRunnerLock validation", func() {
	ctx := context.Background()

	valid := func(name string) *selfhostedv1alpha1.ClaudeRunnerLock {
		return &selfhostedv1alpha1.ClaudeRunnerLock{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: newNamespace(ctx)},
			Spec: selfhostedv1alpha1.ClaudeRunnerLockSpec{
				PodName:   "prod-runner-abc",
				AccountID: "user_01EXAMPLE0000000000000001",
				SessionID: "cse_01EXAMPLE0000000000000001",
				CheckedAt: metav1.Now(),
			},
		}
	}

	It("accepts a lock", func() {
		Expect(k8sClient.Create(ctx, valid("prod-runner-abc"))).To(Succeed())
	})

	It("accepts a lock without an account", func() {
		lock := valid("prod-runner-abc")
		lock.Spec.AccountID = ""
		lock.Spec.Refused = true
		Expect(k8sClient.Create(ctx, lock)).To(Succeed())
	})

	It("rejects an account that is not an account ID", func() {
		lock := valid("prod-runner-abc")
		lock.Spec.AccountID = "person@example.com"
		err := k8sClient.Create(ctx, lock)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.accountID"))
	})

	It("rejects a lock without a pod name", func() {
		lock := valid("prod-runner-abc")
		lock.Spec.PodName = ""
		err := k8sClient.Create(ctx, lock)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec.podName"))
	})

	It("rejects a lock without a spec", func() {
		lock := &unstructured.Unstructured{}
		lock.SetGroupVersionKind(selfhostedv1alpha1.GroupVersion.WithKind("ClaudeRunnerLock"))
		lock.SetName("prod-runner-abc")
		lock.SetNamespace(newNamespace(ctx))
		err := k8sClient.Create(ctx, lock)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("spec"))
	})

	DescribeTable("rejects any change to spec",
		func(mutate func(*selfhostedv1alpha1.ClaudeRunnerLockSpec)) {
			lock := valid("prod-runner-abc")
			Expect(k8sClient.Create(ctx, lock)).To(Succeed())

			latest := &selfhostedv1alpha1.ClaudeRunnerLock{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(lock), latest)).To(Succeed())
			mutate(&latest.Spec)
			err := k8sClient.Update(ctx, latest)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec is immutable"))
		},
		Entry("podName", func(s *selfhostedv1alpha1.ClaudeRunnerLockSpec) { s.PodName = "prod-runner-def" }),
		Entry("accountID", func(s *selfhostedv1alpha1.ClaudeRunnerLockSpec) {
			s.AccountID = "user_01EXAMPLE0000000000000002"
		}),
		Entry("sessionID", func(s *selfhostedv1alpha1.ClaudeRunnerLockSpec) { s.SessionID = "" }),
		Entry("refused", func(s *selfhostedv1alpha1.ClaudeRunnerLockSpec) { s.Refused = true }),
		Entry("checkedAt", func(s *selfhostedv1alpha1.ClaudeRunnerLockSpec) {
			s.CheckedAt = metav1.NewTime(s.CheckedAt.Add(time.Minute))
		}),
	)
})
