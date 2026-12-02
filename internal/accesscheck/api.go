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

package accesscheck

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/authz"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
)

// ReadPodIdentity reads the pod's namespace, name and UID from the projected
// volume at dir. A missing or empty file is an error.
func ReadPodIdentity(dir string) (PodIdentity, error) {
	var id PodIdentity
	for _, f := range []struct {
		name string
		into *string
	}{
		{builders.IdentityNamespaceFile, &id.Namespace},
		{builders.IdentityPodNameFile, &id.Name},
		{builders.IdentityPodUIDFile, &id.UID},
	} {
		b, err := os.ReadFile(filepath.Join(dir, f.name))
		if err != nil {
			return PodIdentity{}, err
		}
		if *f.into = strings.TrimSpace(string(b)); *f.into == "" {
			return PodIdentity{}, fmt.Errorf("the identity file %s is empty", f.name)
		}
	}
	return id, nil
}

// RESTConfig is the pod's connection to the API server. The token is named by
// its file, not read once: client-go re-reads it, so a token the kubelet
// rotated while the pod idled is the one sent.
func RESTConfig(s builders.AccessCheckSettings, identityDir string) *rest.Config {
	return &rest.Config{
		Host:            s.APIServer,
		BearerTokenFile: filepath.Join(identityDir, builders.IdentityTokenFile),
		TLSClientConfig: rest.TLSClientConfig{CAFile: filepath.Join(identityDir, builders.IdentityCAFile)},
	}
}

// newScheme holds the only kinds the check reads or writes.
func newScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(s))
	utilruntime.Must(selfhostedv1alpha1.AddToScheme(s))
	return s
}

// newClient builds the check's client. Its REST mapper knows the two kinds
// the check touches, so it makes no discovery calls: the pod's token may read
// nothing else, and a session start costs two or three requests. Warnings
// and errors are not logged: the person sees the check's stderr.
func newClient(s builders.AccessCheckSettings, identityDir string) (client.Client, error) {
	if s.APIServer == "" {
		return nil, errors.New("the settings have no API server address")
	}
	cfg := RESTConfig(s, identityDir)
	cfg.WarningHandlerWithContext = rest.NoWarnings{}
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), meta.RESTScopeNamespace)
	mapper.Add(selfhostedv1alpha1.GroupVersion.WithKind("ClaudeRunnerLock"), meta.RESTScopeNamespace)
	return client.New(cfg, client.Options{Scheme: newScheme(), Mapper: mapper, Log: logr.Discard()})
}

// ReadList reads the access list s names from the pod's namespace. A
// ConfigMap or key that does not exist yields a list that allows nobody, with
// Missing set, in words that name neither; any other failure is returned. It
// never returns a nil list without an error.
func ReadList(ctx context.Context, r client.Reader, namespace string, s builders.AccessCheckSettings) (*authz.AccessList, error) {
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: s.ConfigMapName}, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return &authz.AccessList{Missing: "the access list's ConfigMap does not exist"}, nil
		}
		return nil, err
	}
	data, ok := cm.Data[s.ConfigMapKey]
	if !ok {
		return &authz.AccessList{Missing: "the access list's ConfigMap has no list under its key"}, nil
	}
	return authz.Parse(data), nil
}

// EnsureLock creates the pod's lock with the spec want, or, when the pod has
// one already, returns the spec stored. The lock has exactly the shape the
// admission policy lets a pod create: named after the pod's UID and owned by
// the pod alone, with controller and blockOwnerDeletion unset.
func EnsureLock(ctx context.Context, c client.Client, pod PodIdentity, environment string, want selfhostedv1alpha1.ClaudeRunnerLockSpec) (selfhostedv1alpha1.ClaudeRunnerLockSpec, error) {
	lock := &selfhostedv1alpha1.ClaudeRunnerLock{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pod.UID,
			Namespace: pod.Namespace,
			Labels:    map[string]string{selfhostedv1alpha1.LabelEnvironment: environment},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: types.UID(pod.UID),
			}},
		},
		Spec: want,
	}
	err := c.Create(ctx, lock)
	if err == nil {
		return lock.Spec, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return selfhostedv1alpha1.ClaudeRunnerLockSpec{}, err
	}
	stored := &selfhostedv1alpha1.ClaudeRunnerLock{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(lock), stored); err != nil {
		return selfhostedv1alpha1.ClaudeRunnerLockSpec{}, err
	}
	return stored.Spec, nil
}
