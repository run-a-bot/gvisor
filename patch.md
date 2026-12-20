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
