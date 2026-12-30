# Userspace BPF mode (experimental)

xcover can run its BPF program in userspace through the
[bpftime](https://github.com/eunomia-bpf/bpftime) runtime instead of the
kernel. Every probed call then stays in the tracee's process and skips the
kernel trap.

> **Status:** experimental. The source first included it in
> [0.6.0](https://github.com/maxgio92/xcover/releases/tag/0.6.0); release
> archives do not include it. Build it with `make xcover-userspace`.
> The [benchmark](../benchmark/README.md) measures
> about 65% lower per-call cost on the already-seen path and 63% on the
> first-hit path compared to kernel uprobes (one machine, 100 probes, 10
> rounds). It also runs without `CAP_BPF`.

## How it works

xcover preloads the bpftime syscall server into itself so BPF syscalls are
served in userspace, and the tracee must preload a second bpftime library, the
agent, that handles uprobe hits.

xcover loads BPF with a pure Go loader that issues raw syscalls and never
calls libc, so the syscall server serves them through seccomp user
notification: it installs a seccomp filter that hands the loader's `bpf`,
`perf_event_open` and related syscalls to threads of the syscall server.
bpftime enables that path when `BPFTIME_GO_SECCOMP` is set. xcover sets the
variable itself when it re-executes with the syscall server preloaded; you set
nothing.

The syscall server is injected through `LD_PRELOAD`, which only the dynamic
linker honours, so `xcover-userspace` is a dynamically linked binary (built
with cgo and the external linker). The mechanism is described in
[architecture.md](architecture.md#userspace-bpf-mode).

## Requirements

- The tracee must be dynamically linked against glibc. `LD_PRELOAD` is
  processed by the dynamic linker (`ld.so`); a static binary has none and
  ignores it. See [Binary support](#binary-support).
- xcover itself must be dynamically linked, which `make xcover-userspace`
  guarantees. `xcover run --userspace-bpf` checks its own executable for a
  program interpreter (`PT_INTERP`) and refuses to start from a static binary
  with `xcover is statically linked, so LD_PRELOAD of the bpftime syscall
  server is ignored`.
- Seccomp user notification must be available to the xcover process. The
  syscall server sets `no_new_privs` and installs a seccomp filter with a
  notification listener, which needs Linux 5.5 or later and a container
  seccomp profile that allows the `seccomp` and `prctl` syscalls. When the
  filter cannot be installed, the loader's BPF syscalls reach the kernel
  instead of bpftime, and an unprivileged run fails at BPF load with a
  permission error.
- POSIX shared memory (`/dev/shm`) must be shared between xcover and the
  tracee. It is the channel between the two libraries. Some container setups
  give each container a private `/dev/shm`; run both processes in the same
  one.

## Prerequisites

Build the dedicated binary. The target runs `make bpftime-libs`, which clones
the pinned bpftime commit with its submodules, builds the two shared libraries
and copies them to `pkg/bpftime/libs/`. It then compiles the BPF object and
builds xcover with `-tags userspace`, cgo and the external linker:

```sh
make xcover-userspace
```

Build prerequisites:

- For the bpftime libraries: cmake 3.16+, a C++17 compiler, boost, libelf,
  zlib and LLVM 18. The LLVM 18 prefix is taken from `LLVM18_PREFIX` when it
  is set (`make xcover-userspace LLVM18_PREFIX=/opt/llvm-18`), otherwise from
  an installed `brew --prefix llvm@18`, otherwise from `/usr/lib/llvm-18`.
  When none of them exists, cmake searches its default paths.
- For xcover: Go, gcc for the cgo link, and clang with the libbpf headers
  (`bpf/bpf_helpers.h`) for the BPF object.

The build needs no bpftool, because `bpf/vmlinux.h` is committed. bpftool is
used only to regenerate it when the file is absent.

The plain `xcover` binary accepts `--userspace-bpf` but fails at startup with
`xcover was not built with userspace BPF support`; use `xcover-userspace`.

The examples below assume `xcover-userspace` is on your `PATH` as `xcover`.

## Usage

**1. Start xcover in userspace BPF mode**

```sh
xcover run --detach --path ./my-binary --userspace-bpf
xcover wait
```

**2. Extract the agent library**

```sh
export XCOVER_AGENT=$(xcover agent extract)
```

For a single run the two steps combine into
`LD_PRELOAD=$(xcover agent extract) ./my-binary`.

`agent extract` writes the embedded agent to a temporary file
(`/tmp/bpftime-agent-*.so`) and prints the path. The file is not removed
automatically.

**3. Run the tracee with the agent preloaded**

```sh
LD_PRELOAD=$XCOVER_AGENT ./my-binary test-1
LD_PRELOAD=$XCOVER_AGENT ./my-binary test-2
```

**4. Stop and read the report**

```sh
xcover stop
jq .cov_by_func xcover-report.json
```

Waiting for readiness, stopping and the report format are the same as in
kernel mode. The two demos in `demo/userspace/` and `demo/userspace-stripped/`
script this flow; see [demo/README.md](../demo/README.md).

## A session that records no hit

The agent attaches inside the traced process, and xcover gets no error when it
does not. `xcover wait` returns, the program runs untraced and the report
shows no function as hit. The agent does not attach when:

- the traced process started without the agent preloaded, or while no
  userspace session was running;
- another process held bpftime's lock file
  `/tmp/bpftime-shm-bpftime_maps_shm.lock` exclusively at the moment the
  traced process started. xcover holds it while it starts, until
  `xcover wait` returns, and another bpftime tool holds it while it starts
  and while it exits. The agent does not wait for the lock;
- the shared memory file `/dev/shm/bpftime_maps_shm` was removed while xcover
  was running;
- the traced process runs as another user and cannot open the lock file or
  the shared memory file; see
  [Running as different users](#running-as-different-users).

Start the traced process after `xcover wait` returns, and do not start or
stop another bpftime tool on the host while a traced process starts. xcover
refuses a second `xcover run` while one is running.

When a userspace session ends with no function hit, `xcover run` logs the
warning `no function was hit: in userspace mode a process is traced when it
starts with the bpftime agent preloaded ...` before it writes the report, on
stderr or in `/tmp/xcover.log` with `--detach`. The exit code and the report
do not change. xcover cannot tell an agent that did not attach from a program
that called none of the traced functions or was not run, so the warning
appears in those cases too.

## Running as different users

Run xcover and the traced process as the same user. bpftime serialises its
startup through a lock file, `/tmp/bpftime-shm-bpftime_maps_shm.lock` (the
name follows `BPFTIME_GLOBAL_SHM_NAME`), which it creates on first use and
never removes. With the sysctl `fs.protected_regular` set to 1 or 2, the kernel
refuses an `O_CREAT` open of an existing file in the sticky `/tmp` when the
file belongs to neither the caller nor the owner of `/tmp`, even for root.
bpftime opens the lock file with `O_CREAT`. So after an unprivileged user
created the file, root cannot open it; a file created by root belongs to the
owner of `/tmp` and is open to everyone.

`xcover run --userspace-bpf` checks this before it starts and exits with
`cannot open bpftime lock file <path>: permission denied: it is owned by uid
<N>; remove it or run xcover as that user`. Remove the lock file when you
switch users.

bpftime maps an existing shared memory file whoever owns it, and the file
holds the programs bpftime runs. So `xcover run --userspace-bpf` also refuses
a `/dev/shm/bpftime_maps_shm` that is not a regular file owned by the user
that runs xcover, root included, and exits with `refusing the bpftime shared
segment <path>: it is owned by uid <N>; remove it or run xcover as that user`.
Remove the file once no bpftime session uses it. The check covers only a file
present before bpftime is injected. A file another user creates between the
check and bpftime's own open is not detected.

xcover cannot detect two cases, because they happen in the traced process:

- A traced process run as root after an unprivileged user created the lock
  file cannot open it. The agent then attaches nothing and reports nothing, so
  the session records no hit.
- With xcover run as root and an unprivileged traced process, the shared
  memory file `/dev/shm/bpftime_maps_shm` is owned by root with mode 0644, so
  the traced process cannot open it and records no hit.

## Limitations

- **Not transparent.** You must set `LD_PRELOAD` on the tracee's command
  line. xcover does not launch the tracee and cannot inject the agent for you.
- **Startup-only injection.** `ld.so` reads `LD_PRELOAD` when a process
  starts. A process that is already running cannot be traced.
- **Dynamically linked glibc binaries only.** See
  [Binary support](#binary-support).
- **No `--pid`.** bpftime stores the uprobe PID but never enforces it, so
  `xcover run` refuses `--pid` with `--userspace-bpf`
  (`--pid is not enforced by bpftime; drop --pid or run without
  --userspace-bpf`). Every process that preloads the agent is traced.
- **Self re-exec.** With `--userspace-bpf`, xcover re-executes itself once
  with the syscall server preloaded and `XCOVER_BPFTIME_LOADED=1` and
  `BPFTIME_GO_SECCOMP=1` set. This is invisible in normal use but can confuse
  process supervisors.
- **One uprobe per function.** bpftime does not implement `uprobe_multi`, so
  xcover attaches one perf-event uprobe per function. Attaching thousands of
  functions is slower than in kernel mode and consumes bpftime handler slots;
  the benchmark raises `BPFTIME_MAX_FD_COUNT` for this reason. The first
  failed attach (`attachSingleUprobes` in `pkg/probe/probe.go`) returns an
  error that aborts `xcover run` before readiness is signalled; the uprobes
  already attached are detached on close.
- **Ring buffer size.** bpftime needs about twice the ring buffer size plus
  two pages inside a shared memory segment of `BPFTIME_SHM_MEMORY_MB` MiB
  (default 50, clamped to 1 to 10240). `xcover run` refuses up front, before
  any daemon starts, a `--ringbuf-size` that does not fit, and names the limit
  in the error. The limit is an upper bound because other maps share the
  segment. Set `BPFTIME_SHM_MEMORY_MB` to raise it. The variable applies only
  when bpftime creates the segment: an existing `/dev/shm/bpftime_maps_shm`
  left by an earlier run keeps its size. Stop any running xcover or other
  bpftime process that uses the segment, then remove it (`rm`, or `bpftimetool
  remove`) before the new value takes effect. `xcover run` checks the size of
  an existing segment file rather than the variable.

## Binary support

`ld.so` processes `LD_PRELOAD` before `main()`. Whether a tracee is supported
depends only on whether it uses the glibc dynamic linker.

**Supported:**

- Dynamically linked binaries (C, C++, Rust with glibc, cgo-enabled Go),
  stripped or not. Debug symbols are irrelevant to agent loading.

**Not supported:**

- Statically linked binaries (any libc, any language). No dynamic linker
  means `LD_PRELOAD` is ignored and the agent never loads.
- Pure Go binaries (`CGO_ENABLED=0`) in the default build mode, where Go's
  internal linker produces a static binary with no `ld.so` dependency.
- musl-linked binaries (for example Alpine). The shipped agent is built
  against glibc and musl's loader fails to relocate it
  (`__libc_single_threaded`, `getcontext` and other glibc-only symbols are
  missing). An agent built against musl would lift this.
- setuid or setgid binaries. The dynamic linker ignores `LD_PRELOAD` for
  privileged executables (secure-execution mode).

For unsupported binaries use the default kernel uprobe mode. It works on any
ELF binary regardless of linking and needs no agent.
