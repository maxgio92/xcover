# xcover latency benchmark

Measures the per-call overhead that xcover's uprobe-based tracing adds to a target binary, across four scenarios.

## Background

xcover attaches a BPF program to every traced function via `uprobe_multi`. When a traced function is called, the kernel transfers control to the BPF handler before resuming the function.

**How the kernel intercepts the call:** the target function's entry point is patched *in the process's virtual memory* (the on-disk binary is not modified) with a breakpoint instruction (`int3`). The original instruction is saved. When the CPU hits `int3` it raises a trap, transitioning to kernel mode. The kernel runs the uprobe BPF handler, then single-steps the saved original instruction and returns to userspace. This kernel/user round-trip on every call is the core **cost of uprobe**-based tracing.

The handler does one of two things depending on whether it has seen this function before:

**Hit path** - the function's cookie is already in the `seen_funcs` BPF hash map:
```
uprobe fires → BPF handler runs → map lookup (hit) → return
```

**Miss path** - first time this function is called:
```
uprobe fires → BPF handler runs → map lookup (miss) → map update → ringbuf reserve → write event → submit
```

The hit path is the steady state for long-running programs. The miss path only fires once per unique function per tracer session. The cost difference between the two is the price of a BPF hash map insert plus a ring buffer write.

## Scenarios

| Scenario | What it measures |
|---|---|
| **baseline** | Plain function-call overhead with no probes attached. Reference point. |
| **idle** | A probe is attached to a different function in the same binary; the timed function is never probed. Should be ≈ baseline. |
| **hit** | The probed function is called N=10,000 times. After the first call its cookie is in `seen_funcs`, so all subsequent firings take the fast path. |
| **miss** | N=10,000 distinct functions are each called exactly once. Every firing hits the slow path. |

## How it works

Each scenario has a C target binary that times its own execution using `clock_gettime(CLOCK_MONOTONIC)` around its main loop and prints `ns/call` to stdout. The Go benchmark driver starts the xcover tracer, runs the binary, and collects the reported value. The Go testing timer (`ns/op`) is not used for measurement - it only reflects total wall time including tracer startup and teardown.

In userspace mode (`make bench-userspace`) the tracer runs in a separate loader process: each benchmark re-executes the test binary with `XCOVER_BENCH_LOADER=1`, the target path and the include pattern, and that process loads the bpftime syscall server and runs the tracer until the benchmark closes its stdin. The syscall server installs a seccomp filter (`pkg/bpftime` sets `BPFTIME_GO_SECCOMP=1`), and a seccomp filter is inherited by every descendant. The test process therefore starts the targets itself, so they are siblings of the loader and run without the filter, like a tracee that a user starts. The run fails at startup if a process started the way the targets are reports a `Seccomp_filters` value other than 0 in `/proc/self/status`.

`-benchtime=1x` is intentional: it runs each benchmark body exactly once per `-count` round. Time-based benchtime would let BPF map state carry over between `b.N` iterations, turning miss measurements into hit measurements after the first iteration.

## Running

```sh
# Build targets, run kernel and userspace modes (N=100 probes, 10 rounds each)
make bench
```

`make bench` runs both modes and writes raw output to `results/kernel.txt` and
`results/userspace.txt`. Other targets:

| Target | Notes |
|---|---|
| `make bench-kernel` | Kernel uprobes. Runs `go test` under `sudo` because loading BPF needs `CAP_BPF` and `CAP_PERFMON`. |
| `make bench-userspace` | Userspace BPF through bpftime. No `sudo`. Needs `pkg/bpftime/libs/bpftime-agent.so`, built with `make bpftime-libs` from the repository root. When the absolute path of a target is 72 bytes or longer and it has more than 32 probes, as `target/miss/miss` can, the tracer attaches through a short symlink it creates under the temporary directory (see [docs/userspace-bpf.md](../docs/userspace-bpf.md#limitations)). |
| `make bench-compare` | Compares the two result files with `benchstat` (`go install golang.org/x/perf/cmd/benchstat@latest`). |

### Custom rounds and probe count

```
make -e COUNT=ROUNDS N=FUNCS bench-kernel
```

`ROUNDS` is passed to `go test -bench -count=ROUNDS` (default 100). `FUNCS` is
the number of probed functions (default 10000).

## Report

Each mode writes its own report: `results/bench-report-kernel.json` for kernel uprobes and `results/bench-report-userspace.json` for userspace BPF. Summaries are computed across all `-count` rounds.

```json
{
  "baseline": { "mean_ns": 1.66, "p50_ns": 1.30, "p99_ns": 2.58, "samples": 100 },
  "idle":     { "..." },
  "hit":      { "..." },
  "miss":     { "..." },
  "overheads": {
    "hit_vs_baseline":  { "mean_x": 800.29, "p50_x": "...", "p99_x": "..." },
    "miss_vs_hit":      { "mean_x": 1.80,   "p50_x": "...", "p99_x": "..." }
  }
}
```

Overhead values are the slowdown multiplier `a / b`: `1.80` means scenario `a` takes 1.8× as long as `b`. `1.0` means identical cost.
