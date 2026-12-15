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

**Caveat to keep in view throughout:** gobpfgo is very new — repo created
2026-11-26, no tagged release yet as of this writing (pinned to a resolved
pseudo-version, not a tag). Track this explicitly; don't let urgency to
"fix CI" override normal scrutiny of a brand-new dependency.

---

## Status as of this document (update this section as phases complete)

- [x] **Phase 0 — spike: confirm API compatibility.** DONE. See
  `docs/gobpfgo-migration-spike.md` on this branch for the full
  call-by-call equivalence table and the three real type-shape
  differences the compiler caught. Verified by actually compiling the
  ported API surface in an isolated throwaway Go module — not just
  reading gobpfgo's docs/source.
- [ ] **Phase 1 — port `pkg/probe/probe.go` for real, test on real hardware.**
  NOT STARTED. Needs a machine with root + eBPF support (kernel 6.6+,
  `CONFIG_DEBUG_INFO_BTF=y`) — this was not available in the sandbox that
  did Phase 0, so the kernel-side attach/ring-buffer round trip is
  **unverified**, only the Go-level API wiring is confirmed to compile.
- [ ] **Phase 2 — rip out the CGo/libbpf build chain** (Makefile
  `libbpfgo-static` target, the `libbpfgo` git submodule, CI's
  "Install dependencies"/"Install bpftool and libbpf" steps in every
  `ci.yml` job, `go-fix.yml`'s equivalent). NOT STARTED, gated on Phase 1.
- [ ] **Phase 3 — bench and compare** against the existing benchmark
  suite (the one behind the ~1.2µs/call number used in the OpenSouthCode
  2026 talk — see `docs/talks/opensouthcode-2026/`). NOT STARTED.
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
2. `SkipMemlockBump` — libbpfgo exposes this for old kernels needing
   `setrlimit(RLIMIT_MEMLOCK)` bumped before BPF object load. Check if
   gobpfgo needs/has an equivalent, or if it's a non-issue on modern
   kernels (rlimit bumping was superseded by BPF memory accounting around
   5.11 — xcover's supported kernel floor is already 6.6, so this may be a
   complete non-issue, but confirm, don't assume).
3. Confirm `make xcover-userspace` (bpftime mode, see
   `docs/xcover_userspace_bpf.md`) still works with a gobpfgo-based build.
   bpftime intercepts libbpf's syscalls via `LD_PRELOAD`
   (`perf_event_open`/`bpf_link_create`); a pure-Go loader talks to the
   kernel directly via `golang.org/x/sys/unix` syscalls, which should still
   be interceptable the same way, but this needs an actual bpftime run to
   confirm, not just reasoning about it.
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
- CI (`ci.yml`): the "Install dependencies" (clang/llvm/libbpf-dev/gcc/etc.)
  and "Install bpftool and libbpf" steps in `build`, `test`, `e2e`,
  `e2e-kernel`, and `lint` jobs — all of them, since all currently need the
  CGo toolchain to build/vet/test
- CI (`go-fix.yml`): the `make libbpfgo-static` step added in PR #247 (this
  whole workaround becomes unnecessary — `go fix ./...` on a pure-Go module
  needs nothing but `setup-go`)
- The `Verify libbpfgo submodule sync` CI job entirely (no submodule left to
  sync)

## Context for whoever picks this up

This plan originated from a Telegram conversation with Massimiliano
(maxgio92) after fixing two rounds of CI breakage in the scheduled `go fix`
workflow (PRs #246, #247 on `main`) caused by libbpf version mismatches
between apt's `libbpf-dev` and the version libbpfgo pins. He pointed at
`https://github.com/gobpfgo/gobpfgo` as a candidate replacement. Explicit
instruction from him: **work only on this dedicated branch, do not open any
PR to main until told to.**
