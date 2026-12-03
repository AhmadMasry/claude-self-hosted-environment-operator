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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ClaudeRunnerLockSpec is written once by a runner pod and never changes.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type ClaudeRunnerLockSpec struct {
	// PodName is the runner pod that wrote the lock.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	PodName string `json:"podName"`
	// AccountID is the tagged account ID the pod serves. Never an email.
	// Empty for an agent session.
	// +kubebuilder:validation:Pattern=`^user_[A-Za-z0-9_-]{1,128}$`
	// +optional
	AccountID string `json:"accountID,omitempty"`
	// SessionID is the first session the pod served, for reference only.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	SessionID string `json:"sessionID,omitempty"`
	// Refused records that the pod turned a session away.
	// +optional
	Refused bool `json:"refused,omitempty"`
	// CheckedAt is the pod's own clock when the check wrote the lock.
	CheckedAt metav1.Time `json:"checkedAt"`
	// RunnerStartTicks is when the container's first process, the runner
	// that wrote the lock, was started: clock ticks since the node booted,
	// field 22 of /proc/1/stat. The check compares it to tell a runner life
	// from the next. Absent when the check could not read it.
	// +kubebuilder:validation:Minimum=1
	// +optional
	RunnerStartTicks *int64 `json:"runnerStartTicks,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:shortName=crlock
// +kubebuilder:printcolumn:name="Pod",type=string,JSONPath=`.spec.podName`
// +kubebuilder:printcolumn:name="Account",type=string,JSONPath=`.spec.accountID`
// +kubebuilder:printcolumn:name="Refused",type=boolean,JSONPath=`.spec.refused`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ClaudeRunnerLock records which account a runner pod serves. There is one
// per pod, named after the pod's UID; the pod creates it, never users, and it
// never changes.
type ClaudeRunnerLock struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +required
	Spec ClaudeRunnerLockSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// ClaudeRunnerLockList contains a list of ClaudeRunnerLock.
type ClaudeRunnerLockList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClaudeRunnerLock `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ClaudeRunnerLock{}, &ClaudeRunnerLockList{})
		return nil
	})
}
