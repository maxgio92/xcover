# gobpfgo migration plan

**Branch:** `dev/gobpfgo-migration` (this branch only — no PR against `main`
until the migration is validated end to end and explicitly approved).

**Goal:** replace `github.com/aquasecurity/libbpfgo` (CGo wrapper around
libbpf) with `github.com/gobpfgo/gobpfgo` (pure-Go libbpf port, no cgo, no
`unsafe`, no C toolchain) as xcover's eBPF loader.

**Why:** eliminates the entire CGo/libbpf-dev/bpftool-build dependency chain
from CI and local dev. This is the exact class of bug that broke the
scheduled `go fix` workflow twice (see PR #246, #247 on `main` — libbpf
version mismatches between apt's `libbpf-dev` and the pinned libbpfgo
version). A pure-Go loader has no system/vendored libbpf to version-mismatch
against, so that failure mode disappears structurally. It also means
`CGO_ENABLED=0` builds, no C cross-toolchain for cross-compiles, faster CI.

**Caveats to keep in view throughout:**

- **New dependency.** The gobpfgo repository was created on 2026-11-26 and
  has a single author. Its first tagged release is v0.1.0 (2026-12-01); the
  spike resolved a pseudo-version past that tag. Do not let urgency to
  "fix CI" override normal scrutiny of a brand-new dependency.
- **Licence.** gobpfgo is LGPL-2.1-only (libbpf itself is dual licensed
  BSD-2-Clause or LGPL-2.1). xcover is MIT and Go links statically, so
  release binaries would carry LGPL obligations. This needs an explicit
  decision before Phase 4.
- **Go version.** gobpfgo requires Go 1.27.0 and xcover's `go.mod` declares
  Go 1.26.1, so the migration raises xcover's Go floor.

---

## Status as of this document (update this section as phases complete)

- [x] **Phase 0 — spike: confirm API compatibility.** DONE. See
  `docs/gobpfgo-migration-spike.md` on this branch for the full
  call-by-call equivalence table and the three real type-shape
  differences the compiler caught. Verified by actually compiling the
  ported API surface in an isolated throwaway Go module — not just
  reading gobpfgo's docs/source.
- [x] **Phase 1: port `pkg/probe` and test on real hardware.** DONE on
  kernel 6.18 with root (issues 264, 265 and 266).
  - Kernel mode: `pkg/probe` uses gobpfgo v0.2.0 and the build needs no
    cgo. The e2e suite passes as root with the `e2etest` binary.
  - Userspace mode: the bpftime gate passed with bpftime 96a5860, a
    dynamically linked `xcover-userspace` and `BPFTIME_GO_SECCOMP` set on
    re-exec. A traced run as an unprivileged user reports hit and missed
    functions correctly.
  - `make xcover-container-userspace` builds with the pinned build image,
    and the binary it produces passes the same traced run.- [x] **Phase 2: remove the libbpfgo build chain.** DONE (issue 267).
  - Gone: the `libbpfgo` submodule, the `libbpfgo-static` and
    `libbpfgo-dynamic` targets, the bpftool and libbpf source installs and
    the submodule sync job in `ci.yml`, and the libbpfgo steps in
    `go-fix.yml`, `release.yml` and `.goreleaser.yml`. The release builds
    both architectures with `CGO_ENABLED=0`.
  - Kept: clang, because the BPF object is still compiled from C, and the
    distribution's `libbpf-dev` for its headers. `bpf/trace.bpf.c` compiles
    against libbpf 1.3.0 on Ubuntu 24.04.
  - Proven locally: `actionlint`, a fresh tree without submodules (build,
    unit suites, e2e as root), `goreleaser check` and a snapshot build for
    amd64 and arm64.
  - Not proven: the workflows themselves. They trigger only on pull
    requests to `main` and pushes to `main`, so they have never run on this
    branch.
- [x] **Phase 3: bench and compare.** DONE. `main` at 19c81b6 (libbpfgo)
  against this branch at b145098 (gobpfgo), on one host, with interleaved
  runs and `benchstat` on `ns/call`. See "Phase 3 results" below.
  - Kernel mode: no significant difference in any scenario, and none in
    startup cost.
  - Userspace mode: the miss scenario is 69% slower on this branch. The
    two sides differ in bpftime commit and interception path as well as in
    loader. A later run assigns most of it to the bpftime commit and to the
    benchmark harness, and about 25% per call at N=10000 to the loader.
- [ ] **Phase 4 — land it.** One squash PR, not incremental. NOT STARTED.
  **Do not open this PR without explicit user approval** — user
  (Massimiliano) was explicit that everything stays on this dev branch
  until he says otherwise.

---

## Scope (confirmed in Phase 0)

Only one file in the xcover repo imports libbpfgo directly for real logic:
`pkg/probe/probe.go` (+ its test file `pkg/probe/probe_test.go`, which opens
the embedded BPF object directly to assert map layout/sizing — it will need
the same port). Nothing else in the codebase touches libbpfgo.

```
grep -rln "aquasecurity/libbpfgo" --include="*.go" .
# -> pkg/probe/probe.go
# -> pkg/probe/probe_test.go
```

## API equivalence table (see docs/gobpfgo-migration-spike.md for full detail)

| libbpfgo call | gobpfgo equivalent | Gotcha |
|---|---|---|
| `NewModuleFromBufferArgs(BPFObjBuff, BPFObjName, SkipMemlockBump)` | `bpf.OpenMem(data, &libbpf.BpfObjectOpenOpts{ObjectName: &name})` | `ObjectName` is `*string` not `string`. No confirmed `SkipMemlockBump` equivalent — open question for Phase 1. |
| `GetProgram(name)` | `obj.Program(name)` → `*bpf.Program` or nil (no error return) | |
| `SetExpectedAttachType(bpf.BPFAttachTypeTraceUprobeMulti)` | `prog.SetExpectedAttachType(libbpf.BPF_TRACE_UPROBE_MULTI)` | renamed constant, same value (48) |
| `GetMap(name)` | `obj.Map(name)` → `*bpf.Map` or nil (no error) | |
| `map.SetMaxEntries(n)` / `map.MaxEntries()` | same names, same shape | |
| `mod.BPFLoadObject()` | `obj.Load()` | |
| `prog.AttachUprobeMulti(pid, exePath, offsets, cookies)` | `prog.AttachUprobeMulti(pid, exePath, "", &libbpf.BpfUprobeMultiOpts{Offsets: offsets, Cookies: cookies})` | explicit offsets (no symbol pattern) are supported — confirmed in gobpfgo source comment: "Offsets are file offsets used as given" |
| `prog.AttachUprobeWithOpts(pid, exePath, offset, cookie)` | `prog.AttachUprobeOpts(pid, exePath, offset, &libbpf.BpfUprobeOpts{BpfCookie: cookie})` | used only in bpftime/userspace mode |
| `bpf.SetLoggerCbs(bpf.Callbacks{Log: func(level int, msg string)})` | `libbpf.LibbpfSetPrint(func(level libbpf.LibbpfPrintLevel, msg string))` | process-global in both libs |
| `mod.InitRingBuf(name, ch)` + manual `rb.Poll(timeoutMs)` in a thread-locked goroutine (cgo callback constraint) | `stream.NewRingBuffer(mapObj, &stream.RingBufferOpts{Buffer: n})` — **runs its own poll goroutine internally, no manual poll loop needed** | Real simplification: `PollEventBuf()` becomes a no-op; the `evtRingBufPollTimeout` constant and the cgo-thread-locking comment on `PollEventBuf` both go away. `Events()` returns `<-chan []byte` (receive-only), not `chan []byte`. |
| `link.Destroy() error` | `link.Destroy()` — **no return value** | caught by compiler; drop the `if err != nil` wrapping in `DetachLinks` |
| `mod.Close()` | `obj.Close()` | |

## Open questions for Phase 1 (needs real hardware, root, kernel 6.6+)

1. **The real acceptance bar**: actually load the embedded `trace.bpf.o`,
   attach `uprobe_multi` against a real test binary, and confirm the ring
   buffer yields correct `seen_funcs` events end to end. Phase 0 only proved
   the Go-level types line up at compile time.
2. `SkipMemlockBump`: answered, no equivalent is needed. gobpfgo ports
   libbpf's `bump_rlimit_memlock` and `probe_memcg_account`
   (`internal/sys/memlock.go`) and bumps the limit only where the kernel
   needs it. Linux charges BPF memory to the memory cgroup from 5.11, and
   xcover's floor is 6.6.
3. **Phase 1 gate: bpftime mode.** `make xcover-userspace` (see
   `docs/userspace-bpf.md`) breaks with a cgo-free build, for two reasons:
   - xcover re-executes itself with the bpftime syscall server in
     `LD_PRELOAD`. A `CGO_ENABLED=0` Go binary is static, so the dynamic
     loader never runs and the preload is ignored.
   - At the pinned bpftime commit (1226e299) the syscall server intercepts
     only libc symbols (`syscall`, `ioctl`, `mmap`, `close`, `epoll_wait`).
     gobpfgo calls `unix.Syscall(unix.SYS_BPF, ...)` and
     `unix.PerfEventOpen` directly, which bypass libc.

   bpftime master has since added raw syscall interception through seccomp
   (`runtime/syscall-server/seccomp_raw_syscall.cpp`). The likely fix is a
   newer bpftime pin plus a dynamically linked `xcover-userspace` binary.
   Prove it with a real bpftime run before Phase 2 removes anything.
4. Re-run the existing benchmark suite (`benchmark/` dir, referenced in the
   OpenSouthCode talk) against a gobpfgo build. Expect identical per-call
   overhead since the dominant cost is the kernel trap itself, which doesn't
   change — only the userspace loader does. Verify, don't assume, before
   this is ever mentioned anywhere.
5. Pin `gobpfgo` to a specific resolved commit/pseudo-version in `go.mod`
   (NOT `@main`/`@latest`) before any PR. At spike time it resolved to
   `v0.1.1-0.20261209020112-906be74519eb` — re-resolve and re-pin when
   Phase 1 actually starts, don't reuse this stale pin blindly.
6. `go.mod`/`go.sum` on this branch currently still reflect `main`
   (unmodified, libbpfgo-only) — Phase 0's throwaway compile test was done
   in an isolated module OUTSIDE this repo (`/tmp/gobpfgo-spike`, not
   committed anywhere), specifically to avoid polluting this branch's
   `go.mod` with an unused dependency before Phase 1 actually wires it in
   for real. Phase 1 starts clean from this branch's current `go.mod`.

## What Phase 2 removes, concretely (once Phase 1 is validated)

- `libbpfgo` git submodule (`.gitmodules`, `libbpfgo/` dir)
- Makefile: `LIBBPFGO_GIT`, `LIBBPFGO`, the `libbpfgo-static`/`libbpfgo-dynamic`
  targets, `CGO_CFLAGS`/`CGO_LDFLAGS` definitions and every target that sets
  them (`xcover`, `xcover-userspace`, `test`, `test-integration`, `docs`)
- CI (`ci.yml`): the cgo parts of the "Install dependencies" step (gcc,
  libelf, zlib, libbpf-dev) and the libbpf install in "Install bpftool and
  libbpf", in the `build`, `test`, `e2e`, `e2e-kernel` and `lint` jobs.
  clang and llvm stay: `trace.bpf.o` is not committed and the Makefile
  compiles it with `clang -target bpf`. bpftool is needed only to
  regenerate `bpf/vmlinux.h`, which is committed.
- CI (`go-fix.yml`): the `make libbpfgo-static` step added in PR #247 (this
  whole workaround becomes unnecessary — `go fix ./...` on a pure-Go module
  needs nothing but `setup-go`)
- The `Verify libbpfgo submodule sync` CI job entirely (no submodule left to
  sync)

## Phase 3 results

Host: 8 vCPU KVM guest, Intel Xeon Platinum 8581C, kernel 6.18.60, Go
1.27.3. The guest is shared, and its 1 minute load was between 3.5 and 11.5
during the runs. Each round ran `main` and then this branch, so both sides
saw the same noise. Values are medians with their spread; `~` means no
significant difference.

Kernel mode, `make -C benchmark bench-kernel N=100 COUNT=5`, 6 rounds, 30
samples per side:

| Scenario | main (libbpfgo) | branch (gobpfgo) | Delta |
|---|---|---|---|
| Baseline | 2.215 ns ±22% | 2.350 ns ±9% | ~ (p=0.525) |
| Idle | 2.300 ns ±6% | 2.265 ns ±7% | ~ (p=0.723) |
| Hit | 5.534 µs ±16% | 5.803 µs ±53% | ~ (p=0.197) |
| Miss | 7.694 µs ±2% | 7.651 µs ±3% | ~ (p=0.865) |

Kernel mode, `N=10000`, 3 rounds, 15 samples per side:

| Scenario | main (libbpfgo) | branch (gobpfgo) | Delta |
|---|---|---|---|
| Baseline | 2.180 ns ±34% | 2.180 ns ±17% | ~ (p=0.798) |
| Idle | 2.530 ns ±11% | 2.210 ns ±24% | ~ (p=0.436) |
| Hit | 5.157 µs ±15% | 5.854 µs ±65% | ~ (p=0.061) |
| Miss | 7.532 µs ±3% | 7.898 µs ±89% | ~ (p=0.250) |

A few outlier samples cause the wide spreads on the branch side. The hit
scenario at `N=10000` is the closest to significance and deserves a rerun on
a quiet host before anyone calls it equal.

That rerun on a quiet host (load below 2.2) used the same command in 4
interleaved rounds, 20 samples per side:

| Scenario | main (libbpfgo) | branch (gobpfgo) | Delta |
|---|---|---|---|
| Baseline | 1.590 ns ±33% | 1.375 ns ±26% | ~ (p=0.129) |
| Idle | 1.490 ns ±17% | 1.770 ns ±19% | ~ (p=0.092) |
| Hit | 3.803 µs ±7% | 3.869 µs ±2% | +1.75% (p=0.043) |
| Miss | 5.635 µs ±4% | 5.894 µs ±4% | ~ (p=0.087) |

The hit path is 1.75% slower on this branch, which is inside the spread of
the `main` side. The kernel runs that path, and the loader has no part in it
after attach, so the cause is unknown.

In that rerun the two sides embedded different compiler builds of the BPF
object. A second rerun with the same object on both sides, 4 interleaved
rounds and 20 samples per side, shows no difference in any scenario:

| Scenario | main (libbpfgo) | branch (gobpfgo) | Delta |
|---|---|---|---|
| Baseline | 1.630 ns ±29% | 1.750 ns ±17% | ~ (p=0.763) |
| Idle | 1.615 ns ±18% | 1.685 ns ±33% | ~ (p=0.516) |
| Hit | 4.543 µs ±1% | 4.539 µs ±0% | ~ (p=0.635) |
| Miss | 7.103 µs ±3% | 7.119 µs ±5% | ~ (p=1.000) |

`main` with the other object build does not differ from `main` with this one
either (Hit p=0.286, Miss p=0.113), so the earlier 1.75% is best read as
noise. Raw output is in
`~/review-reports/2026-12-28-xcover-gobpfgo-kernel-same-object-raw/`.

Userspace mode, `make -C benchmark bench-userspace N=100 COUNT=5`, 3
rounds, 15 samples per side:

| Scenario | main (bpftime 1226e299) | branch (bpftime 96a5860) | Delta |
|---|---|---|---|
| Baseline | 1.610 ns ±9% | 2.400 ns ±21% | +49.07% (p=0.000) |
| Idle | 1.950 ns ±20% | 2.030 ns ±24% | ~ (p=0.660) |
| Hit | 268.7 ns ±3% | 312.0 ns ±28% | ~ (p=0.367) |
| Miss | 1.060 µs ±12% | 1.789 µs ±6% | +68.77% (p=0.000) |

The userspace sides differ in three ways at once: the loader, the bpftime
commit, and the interception path (libc symbol interposition on `main`,
seccomp user notification here). The miss slowdown cannot be assigned to
one of them from these runs. The baseline scenario attaches no probe, so its
shift is not a loader effect, and its cause is unknown.

A later run on a quiet host (load below 3) split the miss slowdown into three
causes. The baseline shift did not reproduce there (1.290 ns against 1.265 ns,
p=0.357), and the hit path was 16% faster on this branch.

| Miss measurement | main (1226e299) | main loader with bpftime 96a5860 | branch |
|---|---|---|---|
| Benchmark harness, N=100, n=20 | 852.6 ns ±6% | not run | 1183 ns ±16% |
| Tracer as a separate process, N=100, n=20 | 611.5 ns ±7% | 825.8 ns ±5% | 822.4 ns ±3% |
| Tracer as a separate process, N=10000, n=8 | 1.360 µs ±11% | 1.398 µs ±13% | 1.701 µs |
| Same, loader paused during the run, n=6 | not run | 1.295 µs | 1.341 µs |

- bpftime 96a5860 makes the agent read `/proc/self/maps` on the first probe
  hit, which adds about 20 µs once per traced process. Commit 1226e299 makes
  no system call in the timed loop. The cost shows as 200 ns per call at
  N=100 and disappears at N=10000, and the libbpfgo loader pays it as well.
- The benchmark starts the tracee as a child of the loader, so the tracee
  inherits the seccomp filter that `BPFTIME_GO_SECCOMP` installs. The
  `openat` and `close` calls of that first hit then wait for the loader to
  answer, which costs more as host load grows. A tracee started by the user
  is not a child of the loader and does not pay this. The benchmark now runs
  the loader in a child process of its own, so the targets are its siblings
  and carry no filter. On a quiet host the miss scenario at N=100 then
  measured 989.2 ns against 1129 ns (p=0.079, n=15).
- At N=10000 the branch is about 25% slower per call while its loader runs,
  and it matches `main` when the loader is paused. The loader therefore slows
  the tracee by reading the ring buffer during the run. bpftime answers the
  reader's `epoll_wait` as soon as the ring holds one record. With libbpfgo
  that call returns in the calling thread, so the reader drains the ring and
  then sleeps for 1 ms. With gobpfgo each call is a seccomp round trip between
  two loader threads, during which new records arrive, so the reader never
  sleeps and keeps touching the cache lines that the tracee writes. The
  loader made about 4 times more context switches during the run (6500
  against 1700). Pinning the loader and the tracee to separate cores did not
  close the gap. The reader now pauses 1 ms after a poll that returned
  records, in userspace mode only. On a host with a load of 2 to 5 that pause
  measured 1.295 µs against 1.458 µs without it (-11.15%, p=0.005, n=12),
  level with the libbpfgo loader on the same bpftime (1.242 µs, p=0.443), and
  the idle loader cost stayed the same (about 2000 context switches per
  second). A rerun of the committed code on a host with a load of 1 to 3
  measured 1.227 µs against 1.427 µs (-14.05%, p=0.000, n=15). A
  variant that read the ring on a 1 ms timer with `Consume` gave the same
  gain but tripled the idle CPU cost, because the Go runtime's timer sleep
  also goes through the seccomp filter.

A final comparison put `main` on the same bpftime (96a5860) with the same BPF
object and the same benchmark harness, in 4 interleaved rounds with 20
samples per side:

| Functions | Scenario | main (libbpfgo) | branch (gobpfgo) | Delta |
|---|---|---|---|---|
| 100 | Hit | 175.0 ns ±4% | 177.4 ns ±2% | ~ (p=0.533) |
| 100 | Miss | 1.009 µs ±4% | 0.948 µs ±4% | -6.05% (p=0.014) |
| 10000 | Hit | 165.8 ns ±8% | 178.1 ns ±4% | ~ (p=0.351) |
| 10000 | Miss | 1.432 µs ±7% | 1.520 µs ±2% | ~ (p=0.052) |

With the bpftime commit, the BPF object and the harness held equal, the two
loaders do not differ on the hit path, and the miss path is not slower on
this branch. Raw output is in
`~/review-reports/2026-12-30-xcover-step1-userspace-bench-raw/`.

One branch sample at N=10000 reported 15.86 ns per call, which means the
probes did not fire in that run although `xcover wait` had returned. Sixty
back-to-back sessions of the branch binary alone did not repeat it. Two
conditions reproduce the same figure on demand, because the bpftime agent
skips attaching without a message in both: another process holds bpftime's
lifecycle lock exclusively at the moment the traced process starts (16.02 ns),
and the shared memory file is removed while the loader is ready (17.10 ns). A
bpftime syscall server holds that lock while it starts, and only `xcover run`
loads one. It takes the lock again in a libc exit handler, which a Go loader
does not run because the Go runtime exits without calling libc, and xcover
leaves the shared memory file behind that this handler would remove. The
sample came from a loop that alternated three loader builds, so a loader of
another build starting at that moment is the likely trigger, and that was not
reproduced.

A userspace session can report ready and record nothing when root is
involved. The bpftime agent opens `/tmp/bpftime-shm-bpftime_maps_shm.lock`
with `O_CREAT` before it attaches, and gives up without a message when that
fails. With `fs.protected_regular=1` the kernel refuses that open for root when
an unprivileged user created the file, because `/tmp` is sticky and world
writable. The file outlives the session, so the result depends on who ran
first: after a user run every root tracee is skipped, and after the file is
removed and root runs first, root and user tracees both work. This comes from
bpftime at 96a5860 and from the host setting, and the loader library plays no
part in it. `xcover run --userspace-bpf` now checks the lock file before it
starts and exits with an error that names the file and its owner.

`main` with libbpfgo and the 96a5860 libraries behaves the same way: a run as
one user traces, a root xcover with a user tracee records nothing, and a user
xcover with a root tracee records nothing. On `main` those runs end with an
empty report and no error. The shared memory file has mode 0644 on 96a5860
and keeps its first owner, and without the lock file root ran on a file an
unprivileged user had left. `xcover run --userspace-bpf` now also refuses a
shared memory file that the current user does not own.

The userspace binary needs cgo. A build with
`CGO_ENABLED=0 go build -buildmode=pie -tags userspace` has a dynamic linker
entry and no library dependency, so `LD_PRELOAD` of the syscall server works,
but about one stop in forty ends with `fatal: bad g in signal handler` and no
report: a bpftime thread handles `SIGTERM`, either delivered to it or taken
with `sigtimedwait` in bpftime's `epoll_wait` emulation, and without
`runtime/cgo` the Go signal handler cannot run on that thread. Blocking the
signal before the re-exec does not prevent the second case. The Makefile
builds `xcover-userspace` with cgo and external linking, and
`EnsureSyscallServer` returns an error in a userspace build without cgo.
bpftime offers no supported way to load the syscall server into the loader
without `LD_PRELOAD`: its CLI preloads it, its Frida injection targets the
agent in the traced process, and its seccomp notifier refuses notifications
from child processes.

Startup cost in kernel mode, 10000 probes on the miss target:

| Measurement | main | branch | Delta |
|---|---|---|---|
| `xcover run --detach` through `xcover wait`, with sudo (n=12) | 61.4 ms ±15% | 57.5 ms ±13% | ~ (p=0.219) |
| exec of `xcover run` to the readiness byte on the socket (n=15) | 36.3 ms ±29% | 38.6 ms ±11% | ~ (p=0.567) |

Two notes on the suite itself. The hit and idle targets hardcode 10000
calls, so `N` only sets the miss function count. The kernel hit path measured
about 5.5 µs per call on this host, against the 1.15 µs in the benchmark
Makefile's comment, which came from other hardware.

## Context for whoever picks this up

This plan originated from a Telegram conversation with Massimiliano
(maxgio92) after fixing two rounds of CI breakage in the scheduled `go fix`
workflow (PRs #246, #247 on `main`) caused by libbpf version mismatches
between apt's `libbpf-dev` and the version libbpfgo pins. He pointed at
`https://github.com/gobpfgo/gobpfgo` as a candidate replacement. Explicit
instruction from him: **work only on this dedicated branch, do not open any
PR to main until told to.**
