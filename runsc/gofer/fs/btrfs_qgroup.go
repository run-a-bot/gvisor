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
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/log"
)

const (
	// BTRFS_IOC_FS_INFO returns struct btrfs_ioctl_fs_info_args (1024 bytes),
	// with the 16-byte filesystem UUID at offset 16.
	btrfsIOCFSInfo = 0x8400941f

	// BTRFS_IOC_GET_SUBVOL_INFO returns struct btrfs_ioctl_get_subvol_info_args
	// (504 bytes), with the 64-bit subvolume object ID at offset 0.
	btrfsIOCGetSubvolInfo = 0x81f8943c

	btrfsFSInfoSize     = 1024
	btrfsSubvolInfoSize = 504
)

// BtrfsQgroupKey uniquely identifies a Btrfs subvolume on the host.
type BtrfsQgroupKey struct {
	FilesystemUUID string
	SubvolumeID    uint64
}

// BtrfsQgroupStats holds open read-only sysfs file descriptors for a single
// Btrfs subvolume's qgroup counters (/sys/fs/btrfs/<uuid>/qgroups/0_<id>/).
// Holding only the two attribute FDs lets the sandboxed gofer read live quota
// usage and limits via pread(2) without CAP_SYS_ADMIN or access to /sys.
type BtrfsQgroupStats struct {
	ReferencedFD    int
	MaxReferencedFD int

	mu        sync.Mutex
	lastTotal uint64
}

// OpenBtrfsQgroupStats probes hostPath and, if it lies on a Btrfs subvolume
// with sysfs qgroup attributes, opens and returns its BtrfsQgroupStats.
// Non-Btrfs paths or subvolumes without qgroup sysfs attributes return (nil, nil).
// If cache is non-nil, subvolumes sharing the same (uuid, subvolID) reuse the
// same *BtrfsQgroupStats instance.
func OpenBtrfsQgroupStats(hostPath string, cache map[BtrfsQgroupKey]*BtrfsQgroupStats) (*BtrfsQgroupStats, error) {
	if hostPath == "" {
		return nil, nil
	}
	fd, err := unix.Open(hostPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)

	var st unix.Statfs_t
	if err := unix.Fstatfs(fd, &st); err != nil {
		return nil, err
	}
	if st.Type != unix.BTRFS_SUPER_MAGIC {
		return nil, nil
	}

	var fsInfo [btrfsFSInfoSize]byte
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), btrfsIOCFSInfo, uintptr(unsafe.Pointer(&fsInfo[0]))); errno != 0 {
		runtime.KeepAlive(&fsInfo)
		return nil, fmt.Errorf("BTRFS_IOC_FS_INFO(%q): %w", hostPath, errno)
	}
	runtime.KeepAlive(&fsInfo)

	var subvolInfo [btrfsSubvolInfoSize]byte
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), btrfsIOCGetSubvolInfo, uintptr(unsafe.Pointer(&subvolInfo[0]))); errno != 0 {
		runtime.KeepAlive(&subvolInfo)
		return nil, fmt.Errorf("BTRFS_IOC_GET_SUBVOL_INFO(%q): %w", hostPath, errno)
	}
	runtime.KeepAlive(&subvolInfo)

	key := BtrfsQgroupKey{
		FilesystemUUID: formatUUID(fsInfo[16:32]),
		SubvolumeID:    binary.LittleEndian.Uint64(subvolInfo[0:8]),
	}
	if cache != nil {
		if existing, ok := cache[key]; ok {
			return existing, nil
		}
	}

	qgroupDir := fmt.Sprintf("/sys/fs/btrfs/%s/qgroups/0_%d", key.FilesystemUUID, key.SubvolumeID)
	rferFD, err := unix.Open(qgroupDir+"/referenced", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, nil
		}
		return nil, fmt.Errorf("open %s/referenced: %w", qgroupDir, err)
	}
	maxFD, err := unix.Open(qgroupDir+"/max_referenced", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		unix.Close(rferFD)
		if errors.Is(err, unix.ENOENT) {
			return nil, nil
		}
		return nil, fmt.Errorf("open %s/max_referenced: %w", qgroupDir, err)
	}

	stats := &BtrfsQgroupStats{
		ReferencedFD:    rferFD,
		MaxReferencedFD: maxFD,
	}
	if cache != nil {
		cache[key] = stats
	}
	log.Infof("Attached Btrfs qgroup statfs for %q (fs=%s subvol=%d)", hostPath, key.FilesystemUUID, key.SubvolumeID)
	return stats, nil
}

// Apply overrides s.Blocks, s.Bfree, and s.Bavail using the subvolume's live
// Btrfs qgroup limit and referenced usage, clamped to the underlying pool's
// available space. If no limit is enforced (max_referenced == 0), s is left
// unchanged. On read failure, s fails closed to zero available space.
func (q *BtrfsQgroupStats) Apply(s *unix.Statfs_t) {
	blockSize := uint64(s.Bsize)
	if blockSize == 0 {
		blockSize = 4096
	}

	maxRfer, errMax := preadUint64(q.MaxReferencedFD)
	rfer, errRfer := preadUint64(q.ReferencedFD)
	if errMax != nil || errRfer != nil {
		log.Warningf("Btrfs qgroup statfs read failed (maxErr=%v rferErr=%v); failing closed to 0 available", errMax, errRfer)
		q.mu.Lock()
		lastTotal := q.lastTotal
		q.mu.Unlock()
		blocks := uint64(1)
		if lastTotal > 0 {
			blocks = (lastTotal + blockSize - 1) / blockSize
		}
		s.Blocks = blocks
		s.Bfree = 0
		s.Bavail = 0
		return
	}

	if maxRfer == 0 {
		return
	}

	q.mu.Lock()
	q.lastTotal = maxRfer
	q.mu.Unlock()

	used := rfer
	if used > maxRfer {
		used = maxRfer
	}
	remaining := maxRfer - used
	poolAvail := s.Bavail * blockSize
	avail := remaining
	if poolAvail < avail {
		avail = poolAvail
	}

	s.Blocks = (maxRfer + blockSize - 1) / blockSize
	s.Bfree = remaining / blockSize
	s.Bavail = avail / blockSize
}

func preadUint64(fd int) (uint64, error) {
	var buf [64]byte
	n, err := unix.Pread(fd, buf[:], 0)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(buf[:n])), 10, 64)
}

func formatUUID(b []byte) string {
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		binary.BigEndian.Uint32(b[0:4]),
		binary.BigEndian.Uint16(b[4:6]),
		binary.BigEndian.Uint16(b[6:8]),
		binary.BigEndian.Uint16(b[8:10]),
		b[10:16],
	)
}
