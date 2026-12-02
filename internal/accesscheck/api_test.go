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
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	selfhostedv1alpha1 "github.com/AhmadMasry/claude-self-hosted-environment-operator/api/v1alpha1"
	"github.com/AhmadMasry/claude-self-hosted-environment-operator/internal/builders"
)

const (
	listKey = "accounts"
	envName = "prod"
)

var settings = builders.AccessCheckSettings{
	Environment:   envName,
	ConfigMapName: listName,
	ConfigMapKey:  listKey,
	APIServer:     "https://kubernetes.example:6443",
}

func listConfigMap(data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: listName, Namespace: pod.Namespace}, Data: data}
}

func failingGet(err error) interceptor.Funcs {
	return interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return err
	}}
}

func TestReadList(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, listName, errors.New("denied"))
	serverErr := apierrors.NewInternalError(errors.New("etcd is unavailable"))
	cases := []struct {
		name    string
		objects []client.Object
		funcs   interceptor.Funcs
		len     int
		missing bool
		err     error
	}{
		{name: "reads and parses the key", len: 2, objects: []client.Object{listConfigMap(map[string]string{
			listKey: "# production access\n" + alice + "\n" + bob + "\n",
		})}},
		{name: "reports a missing ConfigMap as Missing", missing: true},
		{name: "reports a missing key as Missing", missing: true, objects: []client.Object{listConfigMap(map[string]string{"other": alice})}},
		{name: "returns Forbidden as an error", funcs: failingGet(forbidden), err: forbidden},
		{name: "returns a server error as an error", funcs: failingGet(serverErr), err: serverErr},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(c.objects...).WithInterceptorFuncs(c.funcs).Build()
			l, err := ReadList(context.Background(), r, pod.Namespace, settings)
			if c.err != nil {
				if !errors.Is(err, c.err) || l != nil {
					t.Fatalf("want the error %v and no list, got %+v, %v", c.err, l, err)
				}
				return
			}
			if err != nil || l == nil {
				t.Fatalf("want a list, got %+v, %v", l, err)
			}
			if got := l.Missing != ""; got != c.missing {
				t.Fatalf("Missing = %q, want set: %v", l.Missing, c.missing)
			}
			if strings.Contains(l.Missing, listName) || strings.Contains(l.Missing, listKey) {
				t.Fatalf("Missing names the ConfigMap or its key: %q", l.Missing)
			}
			if l.Len() != c.len {
				t.Fatalf("Len() = %d, want %d", l.Len(), c.len)
			}
		})
	}
}

func lockSpec(account string) selfhostedv1alpha1.ClaudeRunnerLockSpec {
	return selfhostedv1alpha1.ClaudeRunnerLockSpec{
		PodName: pod.Name, AccountID: account, SessionID: session, CheckedAt: metav1.NewTime(now),
	}
}

func TestEnsureLock(t *testing.T) {
	ctx := context.Background()
	key := client.ObjectKey{Namespace: pod.Namespace, Name: pod.UID}

	t.Run("creates the lock", func(t *testing.T) {
		c := fake.NewClientBuilder().WithScheme(newScheme()).Build()
		want := lockSpec(alice)
		stored, err := EnsureLock(ctx, c, pod, envName, want)
		if err != nil || !stored.CheckedAt.Equal(&want.CheckedAt) || stored.AccountID != alice || stored.PodName != pod.Name {
			t.Fatalf("EnsureLock = %+v, %v; want %+v", stored, err, want)
		}
		got := &selfhostedv1alpha1.ClaudeRunnerLock{}
		if err := c.Get(ctx, key, got); err != nil {
			t.Fatalf("the lock was not created under the pod's UID: %v", err)
		}
		if got.Labels[selfhostedv1alpha1.LabelEnvironment] != envName {
			t.Fatalf("labels = %v", got.Labels)
		}
		// The admission policy accepts exactly this owner reference.
		owners := []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: "00000000-0000-4000-8000-000000000001"}}
		if !reflect.DeepEqual(got.OwnerReferences, owners) {
			t.Fatalf("owner references = %+v, want %+v", got.OwnerReferences, owners)
		}
		if got.Spec.AccountID != alice || got.Spec.SessionID != session || got.Spec.PodName != pod.Name {
			t.Fatalf("spec = %+v", got.Spec)
		}
	})

	t.Run("returns the stored lock when one exists", func(t *testing.T) {
		other := lockSpec(bob)
		other.SessionID = "cse_01EXAMPLE0000000000000002"
		existing := &selfhostedv1alpha1.ClaudeRunnerLock{
			ObjectMeta: metav1.ObjectMeta{Name: pod.UID, Namespace: pod.Namespace},
			Spec:       other,
		}
		c := fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(existing).Build()
		stored, err := EnsureLock(ctx, c, pod, envName, lockSpec(alice))
		if err != nil || stored.AccountID != bob || stored.SessionID != other.SessionID {
			t.Fatalf("want the other session's lock, got %+v, %v", stored, err)
		}
	})

	t.Run("returns any other create error", func(t *testing.T) {
		forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "clauderunnerlocks"}, pod.UID, errors.New("denied"))
		c := fake.NewClientBuilder().WithScheme(newScheme()).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return forbidden },
		}).Build()
		if _, err := EnsureLock(ctx, c, pod, envName, lockSpec(alice)); !errors.Is(err, forbidden) {
			t.Fatalf("want the create error, got %v", err)
		}
	})
}

func TestRESTConfig(t *testing.T) {
	t.Run("reads the token from the file on every request", func(t *testing.T) {
		cfg := RESTConfig(settings, "/etc/claude/identity")
		if cfg.Host != settings.APIServer {
			t.Fatalf("Host = %q", cfg.Host)
		}
		if cfg.BearerToken != "" || cfg.BearerTokenFile != "/etc/claude/identity/token" {
			t.Fatalf("the token must come from the file, which the kubelet rotates: %q, %q", cfg.BearerToken, cfg.BearerTokenFile)
		}
		if cfg.CAFile != "/etc/claude/identity/ca.crt" {
			t.Fatalf("CAFile = %q", cfg.CAFile)
		}
	})
}

func TestReadPodIdentity(t *testing.T) {
	write := func(t *testing.T, files map[string]string) string {
		dir := t.TempDir()
		for name, data := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	all := map[string]string{
		builders.IdentityNamespaceFile: pod.Namespace,
		builders.IdentityPodNameFile:   pod.Name,
		builders.IdentityPodUIDFile:    pod.UID,
	}
	if got, err := ReadPodIdentity(write(t, all)); err != nil || got != pod {
		t.Fatalf("ReadPodIdentity = %+v, %v", got, err)
	}
	for name := range all {
		files := map[string]string{}
		maps.Copy(files, all)
		files[name] = ""
		if _, err := ReadPodIdentity(write(t, files)); err == nil {
			t.Fatalf("an empty %s must be an error", name)
		}
		delete(files, name)
		if _, err := ReadPodIdentity(write(t, files)); err == nil {
			t.Fatalf("a missing %s must be an error", name)
		}
	}
}

// fakeAPIServer answers the two requests a session start makes and records
// every request, so a discovery call or a list would show.
type fakeAPIServer struct {
	mu       sync.Mutex
	requests []string
	tokens   []string
}

func (f *fakeAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	f.tokens = append(f.tokens, r.Header.Get("Authorization"))
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.Method + " " + r.URL.Path {
	case "GET /api/v1/namespaces/claude/configmaps/" + listName:
		cm := listConfigMap(map[string]string{listKey: alice})
		cm.APIVersion, cm.Kind = "v1", "ConfigMap"
		_ = json.NewEncoder(w).Encode(cm)
	case "POST /apis/claude.cloudeng.ps/v1alpha1/namespaces/claude/clauderunnerlocks":
		w.WriteHeader(http.StatusCreated)
		_, _ = io.Copy(w, r.Body)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestNewClient(t *testing.T) {
	t.Run("makes only the two requests of a session start", func(t *testing.T) {
		api := &fakeAPIServer{}
		srv := httptest.NewTLSServer(api)
		t.Cleanup(srv.Close)
		dir := t.TempDir()
		ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
		for name, data := range map[string][]byte{builders.IdentityCAFile: ca, builders.IdentityTokenFile: []byte("FAKE-POD-TOKEN")} {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		s := settings
		s.APIServer = srv.URL
		c, err := newClient(s, dir)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		if l, err := ReadList(ctx, c, pod.Namespace, s); err != nil || l.Len() != 1 {
			t.Fatalf("ReadList = %+v, %v", l, err)
		}
		if _, err := EnsureLock(ctx, c, pod, s.Environment, lockSpec(alice)); err != nil {
			t.Fatalf("EnsureLock: %v", err)
		}
		api.mu.Lock()
		defer api.mu.Unlock()
		want := []string{
			"GET /api/v1/namespaces/claude/configmaps/" + listName,
			"POST /apis/claude.cloudeng.ps/v1alpha1/namespaces/claude/clauderunnerlocks",
		}
		if !reflect.DeepEqual(api.requests, want) {
			t.Fatalf("requests = %q, want %q", api.requests, want)
		}
		for _, tok := range api.tokens {
			if tok != "Bearer FAKE-POD-TOKEN" {
				t.Fatalf("Authorization = %q, want the token from the file", tok)
			}
		}
	})

	t.Run("needs the API server's address", func(t *testing.T) {
		s := settings
		s.APIServer = ""
		if _, err := newClient(s, t.TempDir()); err == nil {
			t.Fatal("without an address the client would call localhost")
		}
	})
}
