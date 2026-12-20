// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package fs

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func openAttrFile(t *testing.T, dir, name, content string) (*os.File, int) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatalf("WriteFile(%s): %v", p, err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatalf("Open(%s): %v", p, err)
	}
	t.Cleanup(func() { f.Close() })
	return f, int(f.Fd())
}

func rewriteAttrFile(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatalf("WriteFile(%s): %v", p, err)
	}
}

func TestBtrfsQgroupStatsApply(t *testing.T) {
	dir := t.TempDir()
	_, rferFD := openAttrFile(t, dir, "referenced", "6442450944\n")     // 6 GiB
	_, maxFD := openAttrFile(t, dir, "max_referenced", "10737418240\n") // 10 GiB
	q := &BtrfsQgroupStats{ReferencedFD: rferFD, MaxReferencedFD: maxFD}

	const bsize = 4096
	const gib = 1024 * 1024 * 1024

	// Pool has 286 GiB free; quota is 10 GiB total, 6 GiB used -> 4 GiB avail.
	s := unix.Statfs_t{
		Bsize:  bsize,
		Blocks: 434 * gib / bsize,
		Bfree:  286 * gib / bsize,
		Bavail: 286 * gib / bsize,
	}
	q.Apply(&s)
	if got, want := s.Blocks, uint64(10*gib/bsize); got != want {
		t.Fatalf("Blocks = %d, want %d", got, want)
	}
	if got, want := s.Bfree, uint64(4*gib/bsize); got != want {
		t.Fatalf("Bfree = %d, want %d", got, want)
	}
	if got, want := s.Bavail, uint64(4*gib/bsize); got != want {
		t.Fatalf("Bavail = %d, want %d", got, want)
	}

	// Pool tighter than quota headroom: only 1 GiB left on physical pool.
	s = unix.Statfs_t{
		Bsize:  bsize,
		Blocks: 434 * gib / bsize,
		Bfree:  1 * gib / bsize,
		Bavail: 1 * gib / bsize,
	}
	q.Apply(&s)
	if got, want := s.Bfree, uint64(4*gib/bsize); got != want {
		t.Fatalf("Bfree = %d, want %d", got, want)
	}
	if got, want := s.Bavail, uint64(1*gib/bsize); got != want {
		t.Fatalf("Bavail = %d, want %d", got, want)
	}

	// Live online expansion via same kept-open FDs: limit raised to 20 GiB.
	rewriteAttrFile(t, dir, "max_referenced", "21474836480\n")
	s = unix.Statfs_t{
		Bsize:  bsize,
		Blocks: 434 * gib / bsize,
		Bfree:  286 * gib / bsize,
		Bavail: 286 * gib / bsize,
	}
	q.Apply(&s)
	if got, want := s.Blocks, uint64(20*gib/bsize); got != want {
		t.Fatalf("expanded Blocks = %d, want %d", got, want)
	}
	if got, want := s.Bavail, uint64(14*gib/bsize); got != want {
		t.Fatalf("expanded Bavail = %d, want %d", got, want)
	}

	// Usage exceeding quota clamps remaining/avail to 0.
	rewriteAttrFile(t, dir, "referenced", "25000000000\n")
	s = unix.Statfs_t{Bsize: bsize, Blocks: 1000, Bfree: 500, Bavail: 500}
	q.Apply(&s)
	if s.Bfree != 0 || s.Bavail != 0 {
		t.Fatalf("over-quota Bfree=%d Bavail=%d, want 0, 0", s.Bfree, s.Bavail)
	}

	// Unlimited (max_referenced == 0) leaves underlying statfs untouched.
	rewriteAttrFile(t, dir, "max_referenced", "0\n")
	orig := unix.Statfs_t{Bsize: bsize, Blocks: 12345, Bfree: 6789, Bavail: 4321}
	s = orig
	q.Apply(&s)
	if s != orig {
		t.Fatalf("unlimited statfs modified: got %+v, want %+v", s, orig)
	}

	// Read error fails closed to 0 available while preserving last known Blocks.
	bad := &BtrfsQgroupStats{ReferencedFD: -1, MaxReferencedFD: -1, lastTotal: 10 * gib}
	s = unix.Statfs_t{Bsize: bsize, Blocks: 434 * gib / bsize, Bfree: 286 * gib / bsize, Bavail: 286 * gib / bsize}
	bad.Apply(&s)
	if got, want := s.Blocks, uint64(10*gib/bsize); got != want {
		t.Fatalf("fail-closed Blocks = %d, want %d", got, want)
	}
	if s.Bfree != 0 || s.Bavail != 0 {
		t.Fatalf("fail-closed Bfree=%d Bavail=%d, want 0, 0", s.Bfree, s.Bavail)
	}
}
