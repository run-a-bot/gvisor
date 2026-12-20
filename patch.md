# patch.md

## meta

- name: run-a-bot-gvisor
- target: gVisor Go fork (`runsc` + Sentry + gofer)
- version: 1.0.0
- upstream base: `release-20261214.0` (`f1cf95c`)

## commits

Give each fork feature its own commit and numbered section below. Fold follow-up
fixes into the commit that introduced the feature and update its section here.
After rebasing onto a newer upstream base, update `upstream base` above and re-run
unit tests and the release tarball build.

### 1. Add KVM anonymous KSM-mergeable MemoryFile mode and release workflow

#### background

On bare-metal and nested-KVM nodes running many similar Runabot sandboxes, Linux
Kernel Samepage Merging (KSM) cannot deduplicate gVisor guest RAM because
`pgalloc.MemoryFile` maps a host `memfd` with `MAP_SHARED`, whereas Linux KSM only
scans private anonymous VMAs (`MAP_PRIVATE | MAP_ANONYMOUS` with `MADV_MERGEABLE`).
Because gVisor's KVM platform maps Sentry host virtual addresses (`MapInternal`)
directly into guest memory regions without needing a shareable FD across stub
processes, backing `MemoryFile` chunks with KSM-advised private anonymous memory
makes guest RAM deduplicatable on KVM without modifying `mm`, `memmap`, or KVM.

#### files

##### pkg/sentry/pgalloc/pgalloc.go (modify)

Add `MemoryFileOpts.AnonymousMergeable`: allow nil backing file in `NewMemoryFile`,
allocate chunks with `MAP_PRIVATE | MAP_ANONYMOUS` advised with `MADV_NOHUGEPAGE`
and `MADV_MERGEABLE`, implement `commitFile`/`decommitFile` via `MADV_POPULATE_WRITE`
and `MADV_DONTNEED`, adapt `UpdateUsage`/`TotalUsage` to `mincore`-based tracking,
and guard `f.file == nil` in `releaserDestroyLocked` and `FD`.

##### pkg/sentry/pgalloc/pgalloc_test.go (modify)

Add `TestAnonymousMergeableMemoryFile` covering allocation, `MapInternal` read/write,
`TotalUsage`, `Decommit` zeroing, and `Destroy`.

##### runsc/config/config.go (modify)

Add enum type `KVMAnonymousKSMMode` (`disabled`, `enabled`), `Config.KVMAnonymousKSM`
(`--kvm-anonymous-ksm`), and validation requiring `--platform=kvm` when enabled.

##### runsc/config/flags.go (modify)

Register `--kvm-anonymous-ksm` enum flag defaulting to `disabled`.

##### runsc/boot/loader.go (modify)

Wire `args.Conf.KVMAnonymousKSM == config.KVMAnonymousKSMEnabled` into
`createMemoryFile`, calling `prctl(PR_SET_MEMORY_MERGE, 1)` so Sentry private
anonymous VMAs (Go heap and stacks) are also KSM-mergeable, skipping
`memfd_create` and application huge pages when enabled, and setting
`NoMadvFree: true` in seccomp filter options so `madvise(MADV_DONTNEED)` is
permitted for anonymous chunk decommit.

##### runsc/boot/filter/config/config_main.go (modify)

Permit `madvise(..., MADV_MERGEABLE)` in the Sentry seccomp filter allowlist.

##### runsc/boot/controller.go (modify)

Reject sandbox restore when `--kvm-anonymous-ksm=enabled`.

##### .github/workflows/release_ksm.yml (create)

GitHub Actions workflow that runs unit tests, builds optimized
`//debian:gvisor-release-tar-bz2` with Bazelisk, verifies `runsc --version`, emits
`SHA256SUMS.txt`, and publishes a GitHub Release on `release-ksm-*` tags or manual
dispatch.

#### verification

- `bazel test --test_output=errors //pkg/sentry/pgalloc:pgalloc_test //runsc/config:config_test`
- `bazel build -c opt --stamp //debian:gvisor-release-tar-bz2`

### 2. Report enforced Btrfs qgroup quotas in statfs/fstatfs

#### background

Inside gVisor sandboxes backed by Btrfs subvolumes with simple quotas (`squota`),
`statfs(2)` and `fstatfs(2)` (used by `df`, `apt`, and `statvfs`) report the
capacity and free space of the entire underlying Btrfs pool rather than the
subvolume's enforced quota limit and charge. Linux 5.14+ exposes per-subvolume
qgroup counters (`referenced`, `max_referenced`) as read-only sysfs files under
`/sys/fs/btrfs/<fs-uuid>/qgroups/0_<subvol-id>/`. Opening only those two read-only
sysfs FDs in the host gofer before `SetupRootFS` pivots away from `/sys` lets both
`directfs` and `lisafs` mounts report live enforced Btrfs quotas via `pread(2)`
without `CAP_SYS_ADMIN`, CSI coupling, or access to other tenants' subvolumes.

#### files

##### runsc/gofer/fs/btrfs_qgroup.go (create)

Implement `OpenBtrfsQgroupStats` (probing Btrfs mounts via `BTRFS_IOC_FS_INFO` and
`BTRFS_IOC_GET_SUBVOL_INFO`, deduplicating FDs per `(fs_uuid, subvol_id)`, and
opening read-only `referenced` and `max_referenced` sysfs FDs) and `Apply`
(live `pread` at offset 0, clamping `Bavail` to pool free space, passthrough when
`max_referenced == 0`, fail-closed to 0 available on unexpected read error).

##### runsc/gofer/fs/btrfs_qgroup_test.go (create)

Unit test `BtrfsQgroupStats.Apply` for normal quota reporting, pool-tighter-than-quota
clamping, live limit updates through kept-open FDs, over-quota clamping, unlimited
passthrough, and fail-closed read error handling.

##### runsc/gofer/fs/BUILD (modify)

Add `btrfs_qgroup.go` to `fs` library and register `btrfs_qgroup_test`.

##### runsc/gofer/fs/lisafs.go (modify)

Add `Config.BtrfsQgroup`, attach it to `controlFDLisa` on `Mount` and child walks,
and apply live Btrfs qgroup limits in `controlFDLisa.StatFS`.

##### runsc/config/config.go (modify)

Add enum type `BtrfsQgroupStatFSMode` (`disabled`, `enabled`) and
`Config.BtrfsQgroupStatFS` (`--btrfs-qgroup-statfs`).

##### runsc/config/flags.go (modify)

Register `--btrfs-qgroup-statfs` enum flag defaulting to `disabled`.

##### runsc/cmd/gofer.go (modify)

Probe Btrfs mounts via `probeBtrfsQgroups` before `SetupRootFS` when
`--btrfs-qgroup-statfs=enabled`, ensure gofer seccomp includes `HostFSReadOnly`
(`fstatfs`) when Btrfs qgroups are attached, and pass per-mount `BtrfsQgroup` into
`fsgofer.Config`.

##### pkg/sentry/fsimpl/gofer/gofer.go (modify)

Add `BtrfsQgroupStatFS` to `InternalFilesystemOptions`.

##### pkg/sentry/fsimpl/gofer/inode_impl.go (modify)

Pass `ctx` into `directfsInode.statfs(ctx)`.

##### pkg/sentry/fsimpl/gofer/directfs_inode.go (modify)

When `BtrfsQgroupStatFS` is enabled and `Fstatfs` reports `BTRFS_SUPER_MAGIC`,
delegate `statfs` to the mount root's `controlFDLisa.StatFSTo(ctx, ...)` so the
gofer applies the live Btrfs qgroup quota.

##### runsc/boot/vfs.go (modify)

Propagate `conf.BtrfsQgroupStatFS == config.BtrfsQgroupStatFSEnabled` into
`gofer.InternalFilesystemOptions` for root and submounts.

##### .github/workflows/release_ksm.yml (modify)

Run `//runsc/gofer/fs:btrfs_qgroup_test` alongside existing unit tests.

#### verification

- `bazel test --test_output=errors //pkg/sentry/pgalloc:pgalloc_test //runsc/config:config_test //runsc/gofer/fs:btrfs_qgroup_test`
- `bazel build -c opt --stamp //debian:gvisor-release-tar-bz2`

