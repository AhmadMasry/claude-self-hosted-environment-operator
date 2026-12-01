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
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Install copies the running binary into dir as spawn-runner, mode 0555, so
// an init container can populate the orchestrator's hooks directory from a
// distroless image that has no shell or cp.
func Install(dir string) error {
	return installSelf(dir, "spawn-runner")
}

// installSelf copies the running binary into dir as name, mode 0555.
func installSelf(dir, name string) error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate own executable: %w", err)
	}
	src, err := os.Open(self)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	tmp, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	if err := writeExecutable(tmp, src); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}

// copyChunk bounds the unwritten page cache of a copy: a few MiB stays well
// inside the installer's 32Mi memory limit.
const copyChunk = 4 << 20

// syncWriter is a destination whose written data can be forced to disk.
type syncWriter interface {
	io.Writer
	Sync() error
}

// copySynced copies src into dst chunk bytes at a time and syncs dst after
// each chunk. Unwritten (dirty) page cache is charged to the container's
// memory cgroup and cannot be reclaimed until it is written back, so a plain
// copy of a binary larger than the installer's memory limit can get the
// installer OOMKilled when writeback falls behind; synced pages are clean and
// reclaimable.
func copySynced(dst syncWriter, src io.Reader, chunk int) error {
	buf := make([]byte, chunk)
	for {
		n, rerr := io.ReadFull(src, buf)
		if n > 0 {
			if _, err := dst.Write(buf[:n]); err != nil {
				return err
			}
			if err := dst.Sync(); err != nil {
				return err
			}
		}
		switch {
		case errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF):
			return nil
		case rerr != nil:
			return rerr
		}
	}
}

// writeExecutable copies src into tmp, never more than copyChunk of it
// unsynced (see copySynced), marks it 0555 and closes it.
func writeExecutable(tmp *os.File, src io.Reader) error {
	if err := copySynced(tmp, src, copyChunk); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o555); err != nil {
		_ = tmp.Close()
		return err
	}
	return tmp.Close()
}
