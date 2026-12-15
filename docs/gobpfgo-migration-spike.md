# gobpfgo migration spike notes

Status: Phase 0 spike complete, confirmed by compiling the real API surface
(not just reading docs) in an isolated standalone module. Not yet wired into
xcover's actual `pkg/probe/probe.go` — that's Phase 1.

## Scope

`pkg/probe/probe.go` is the *only* file in xcover importing libbpfgo
directly (besides its own test file). The surface used is small:

- Module open from embedded bytes, program/map lookup, load
- `SetExpectedAttachType(BPF_TRACE_UPROBE_MULTI)`
- Map resize before load (`SetMaxEntries`), `MaxEntries()` read-back
- `AttachUprobeMulti(pid, exePath, offsets, cookies)` — hot path, no symbol
  pattern
- `AttachUprobeWithOpts(pid, exePath, offset, cookie)` — single-uprobe path
  for bpftime userspace mode
- Ring buffer streaming (`InitRingBuf` + manual `Poll()` loop today)
- Log callback filtering (`SetLoggerCbs`) to downgrade known-noisy uprobe
  attach warnings to Debug
- `BPFLink.Destroy()`, `Module.Close()`

## Confirmed: every call has a gobpfgo equivalent

| libbpfgo | gobpfgo | Notes |
|---|---|---|
| `NewModuleFromBufferArgs(BPFObjBuff, BPFObjName, SkipMemlockBump)` | `bpf.OpenMem(data, &libbpf.BpfObjectOpenOpts{ObjectName: &name})` | `ObjectName` is `*string`, not `string` — type diff caught by compiling. No `SkipMemlockBump` equivalent found yet, check if gobpfgo needs it (pure Go loader may not bump memlock the same way at all — rlimit handling may differ since there's no cgo setrlimit call). |
| `GetProgram(name)` | `obj.Program(name)` returns `*bpf.Program` or nil (no error) | |
| `SetExpectedAttachType(bpf.BPFAttachTypeTraceUprobeMulti)` | `prog.SetExpectedAttachType(libbpf.BPF_TRACE_UPROBE_MULTI)` | constant renamed, same value (48) |
| `GetMap(name)` | `obj.Map(name)` returns `*bpf.Map` or nil (no error) | |
| `map.SetMaxEntries(n)` | same name, same shape | |
| `map.MaxEntries()` | same name, same shape | |
| `mod.BPFLoadObject()` | `obj.Load()` | |
| `prog.AttachUprobeMulti(pid, exePath, offsets, cookies)` | `prog.AttachUprobeMulti(pid, exePath, "", &libbpf.BpfUprobeMultiOpts{Offsets: offsets, Cookies: cookies})` | gobpfgo's signature takes an explicit (possibly empty) funcPattern string plus an opts struct; confirmed in source: "Offsets are file offsets used as given" when Syms is unset — exactly xcover's case, no pattern-matching needed |
| `prog.AttachUprobeWithOpts(pid, exePath, offset, cookie)` | `prog.AttachUprobeOpts(pid, exePath, offset, &libbpf.BpfUprobeOpts{BpfCookie: cookie})` | |
| `bpf.SetLoggerCbs(bpf.Callbacks{Log: func(level int, msg string)})` | `libbpf.LibbpfSetPrint(func(level libbpf.LibbpfPrintLevel, msg string))` | process-global in both |
| `mod.InitRingBuf(name, eventsChan)` + manual `rb.Poll(timeoutMs)` goroutine, locked due to cgo callback thread-locking | `stream.NewRingBuffer(mapObj, &stream.RingBufferOpts{Buffer: n})` returns a `*stream.RingBuffer` that **already runs its own poll goroutine internally** — no cgo, no manual poll loop, no thread-locking concern | Real simplification, not just a port: `PollEventBuf()` becomes a no-op, `evtRingBufPollTimeout` constant goes away |
| `link.Destroy() error` | `link.Destroy()` (no return value) | caught by compiler; drop the `if err != nil` wrapping in `DetachLinks` |
| `mod.Close()` | `obj.Close()` | |

## Open questions for Phase 1 (real hardware test needed — this sandbox has no BPF/root)

1. Actually load `trace.bpf.o` and attach `uprobe_multi` against a real test
   binary on a 6.6+ kernel — the spike only proved the Go-level API wiring
   compiles, not that the kernel-side attach/ring-buffer-read round trip
   produces correct events. This is the real acceptance bar, not the compile.
2. `SkipMemlockBump` — libbpfgo exposes this because old kernels needed
   `setrlimit(RLIMIT_MEMLOCK)` bumped before loading BPF objects. Confirm
   whether gobpfgo needs/has an equivalent, or whether it's a non-issue on
   modern kernels (BPF token / cgroup-based memory accounting superseded
   rlimit bumping around 5.11).
3. Confirm `go build -tags userspace` (bpftime mode) still works end to end;
   bpftime intercepts libbpf's syscalls via `LD_PRELOAD`, so it's worth
   checking it doesn't assume a cgo-linked libbpf's symbol table — a pure Go
   loader talks to the kernel directly via `golang.org/x/sys/unix` syscalls,
   which is actually what bpftime's syscall interception technique expects
   (it hooks `perf_event_open`/`bpf_link_create`), so this should be fine,
   but confirm.
4. Re-run the existing benchmark suite against a gobpfgo build; expect
   identical overhead numbers since the kernel-side cost (the trap) doesn't
   change, only the userspace loader does — but verify, don't assume.
5. `go.mod`/`go.sum` on this branch are unmodified. The compile test ran
   in a throwaway module outside the repository, where the resolver picked
   `v0.1.1-0.20261209020112-906be74519eb`. Pin a specific version when
   Phase 1 wires the dependency in. gobpfgo's first tag is v0.1.0
   (2026-12-01).
6. Later research corrected several points in these notes (bpftime
   interception, licence, Go version, memlock). The corrections are in
   `docs/gobpfgo-migration-plan.md`.

## What this buys if it lands

Removes the entire CGo/libbpf-dev/bpftool-build dependency chain from CI
(`ci.yml`'s "Install dependencies" + "Install bpftool and libbpf" steps in
every job, `go-fix.yml`'s `make libbpfgo-static` step, the `libbpfgo` git
submodule, `CGO_CFLAGS`/`CGO_LDFLAGS` Makefile wiring). This is the exact
class of bug PR #246/#247 fixed (libbpf version mismatches breaking `go
fix`) — gobpfgo structurally can't have that problem since there's no
system/vendored libbpf to version-mismatch against.
