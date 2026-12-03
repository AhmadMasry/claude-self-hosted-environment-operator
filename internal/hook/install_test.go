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

package hook

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestInstallCopiesExecutable(t *testing.T) {
	dir := t.TempDir()
	if err := Install(dir); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, "spawn-runner"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o555 {
		t.Fatalf("mode %o, want 0555", st.Mode().Perm())
	}
	self, _ := os.Executable()
	want, _ := os.ReadFile(self)
	got, _ := os.ReadFile(filepath.Join(dir, "spawn-runner"))
	if len(got) == 0 || len(got) != len(want) {
		t.Fatalf("copied %d bytes, want %d", len(got), len(want))
	}
	// Re-running must replace atomically, not fail.
	if err := Install(dir); err != nil {
		t.Fatal(err)
	}
}

func TestInstallLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	if err := Install(dir); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".spawn-runner-*")); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

func TestInstallMissingDirFails(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	if err := Install(dir); err == nil {
		t.Fatal("Install into a missing directory must fail")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("Install must not create the directory: %v", err)
	}
}

// syncCounter records how many bytes were written between two syncs at most.
type syncCounter struct {
	bytes.Buffer
	unsynced, maxUnsynced, syncs int
}

func (s *syncCounter) Write(p []byte) (int, error) {
	s.unsynced += len(p)
	s.maxUnsynced = max(s.maxUnsynced, s.unsynced)
	return s.Buffer.Write(p)
}

func (s *syncCounter) Sync() error {
	s.unsynced = 0
	s.syncs++
	return nil
}

func TestCopySyncedNeverLeavesMoreThanOneChunkUnsynced(t *testing.T) {
	const chunk = 16
	src := make([]byte, 10*chunk+3)
	for i := range src {
		src[i] = byte(i)
	}
	var dst syncCounter
	if err := copySynced(&dst, bytes.NewReader(src), chunk); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(dst.Bytes(), src) {
		t.Fatal("the copy differs from the source")
	}
	if dst.maxUnsynced > chunk {
		t.Fatalf("%d bytes were unsynced at once, want at most %d", dst.maxUnsynced, chunk)
	}
	if dst.unsynced != 0 {
		t.Fatalf("%d bytes were left unsynced at the end", dst.unsynced)
	}
}

func TestInstallCopiesTheBinaryByteForByte(t *testing.T) {
	dir := t.TempDir()
	if err := Install(dir); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "spawn-runner"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("the installed binary differs from the running one")
	}
}

// failingWriter fails every Write or every Sync with errInjected.
type failingWriter struct {
	failWrite, failSync bool
	writes, syncs       int
}

var errInjected = errors.New("injected")

func (f *failingWriter) Write(p []byte) (int, error) {
	f.writes++
	if f.failWrite {
		return 0, errInjected
	}
	return len(p), nil
}

func (f *failingWriter) Sync() error {
	f.syncs++
	if f.failSync {
		return errInjected
	}
	return nil
}

func TestCopySyncedStopsAtTheFirstFailure(t *testing.T) {
	const chunk = 16
	src := make([]byte, 3*chunk)
	cases := []struct {
		name          string
		dst           *failingWriter
		writes, syncs int
	}{
		{"a failing write", &failingWriter{failWrite: true}, 1, 0},
		{"a failing sync", &failingWriter{failSync: true}, 1, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := copySynced(tc.dst, bytes.NewReader(src), chunk); !errors.Is(err, errInjected) {
				t.Fatalf("got %v, want the injected error", err)
			}
			if tc.dst.writes != tc.writes || tc.dst.syncs != tc.syncs {
				t.Fatalf("%d writes and %d syncs, want %d and %d", tc.dst.writes, tc.dst.syncs, tc.writes, tc.syncs)
			}
		})
	}
}
