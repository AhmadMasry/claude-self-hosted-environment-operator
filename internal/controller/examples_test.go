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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// exampleDoc is one YAML document of an example file.
type exampleDoc struct {
	file  string
	index int
	obj   *unstructured.Unstructured
}

// exampleDocs reads every YAML document of the repository's examples and
// samples. A file that cannot be read or decoded is returned as an error.
func exampleDocs() ([]exampleDoc, error) {
	var files []string
	for _, pattern := range []string{
		filepath.Join("..", "..", "examples", "*.yaml"),
		filepath.Join("..", "..", "config", "samples", "claude_*.yaml"),
	} {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return nil, err
		}
		files = append(files, matches...)
	}
	if len(files) == 0 {
		return nil, errors.New("no example files found")
	}
	var docs []exampleDoc
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
		for i := 1; ; i++ {
			obj := map[string]any{}
			if err := dec.Decode(&obj); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return nil, fmt.Errorf("%s document %d: %w", f, i, err)
			}
			if len(obj) == 0 {
				continue
			}
			docs = append(docs, exampleDoc{file: strings.TrimPrefix(filepath.ToSlash(f), "../../"), index: i,
				obj: &unstructured.Unstructured{Object: obj}})
		}
	}
	return docs, nil
}

// Every document of examples/*.yaml and config/samples/claude_*.yaml must be
// accepted by the API server with the repository's CRDs: a server-side dry run
// with strict field validation, so an unknown or misspelt field fails too.
var _ = Describe("Examples", Ordered, ContinueOnFailure, func() {
	docs, readErr := exampleDocs()

	BeforeAll(func(ctx context.Context) {
		Expect(readErr).NotTo(HaveOccurred())
		created := map[string]bool{}
		for _, d := range docs {
			ns := d.obj.GetNamespace()
			if ns == "" || created[ns] || d.obj.GetKind() == "Namespace" {
				continue
			}
			err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
			Expect(client.IgnoreAlreadyExists(err)).To(Succeed())
			created[ns] = true
		}
	})

	It("reads the example files", func() {
		Expect(readErr).NotTo(HaveOccurred())
		Expect(docs).NotTo(BeEmpty())
	})

	for _, d := range docs {
		if d.obj.GetKind() == "Namespace" {
			continue
		}
		It(fmt.Sprintf("accepts %s document %d (%s %s)", d.file, d.index, d.obj.GetKind(), d.obj.GetName()), func(ctx context.Context) {
			obj := d.obj.DeepCopy()
			if obj.GetNamespace() == "" {
				obj.SetNamespace("default")
			}
			err := k8sClient.Create(ctx, obj, client.DryRunAll, client.FieldValidation(metav1.FieldValidationStrict))
			Expect(err).NotTo(HaveOccurred(), "%s document %d", d.file, d.index)
		})
	}
})
