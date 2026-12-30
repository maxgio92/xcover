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
the pinned bpftime commit with its submodules, downloads the prebuilt
Frida devkits from the Frida releases on GitHub (frida-gum, which the agent
links against, and frida-core, which only the bpftime CLI links and xcover
does not build),
builds the two shared libraries with cargo and copies them to
`pkg/bpftime/libs/`. It then compiles the BPF object and
builds xcover with `-tags userspace`, cgo and the external linker:

```sh
make xcover-userspace
```

Build prerequisites:

- For the bpftime libraries: cargo and rustc 1.101 or later (1.100 does not
  compile the pinned commit), a C compiler, bash, curl, tar with xz, and the
  libelf and zlib headers. Apart from the Frida download the cargo build is
  offline.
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

- the traced process started without the agent preloaded, before
  `xcover wait` returned, or while no userspace session was running. A
  process that outlives a session is not traced by the next one either;
- the shared memory file `/dev/shm/bpftime_maps_shm` was removed while xcover
  was running;
- the traced process runs as a user that cannot open the shared memory file;
  see [Running as different users](#running-as-different-users);
- xcover attached through a short link to a binary with a long path, and the
  traced process cannot see xcover's temporary directory; see
  [Limitations](#limitations).

Start the traced process after `xcover wait` returns. xcover refuses a second
`xcover run` while one is running.

When a userspace session ends with no function hit, `xcover run` logs the
warning `no function was hit: in userspace mode a process is traced when it
starts with the bpftime agent preloaded ...` before it writes the report, on
stderr or in `/tmp/xcover.log` with `--detach`. The exit code and the report
do not change. xcover cannot tell an agent that did not attach from a program
that called none of the traced functions or was not run, so the warning
appears in those cases too.

## Running as different users

Run xcover and the traced process as the same user. bpftime creates the
shared memory file `/dev/shm/bpftime_maps_shm` (the name follows
`BPFTIME_GLOBAL_SHM_NAME`) with mode 0600, owned by the user that runs xcover.
That user and root can open it, which decides who can be traced:

| xcover runs as | Traced process runs as | Result |
|---|---|---|
| a user | the same user | traced |
| a user | root | traced, but unsafe and unsupported |
| root | an unprivileged user | not traced |
| a user | another unprivileged user | not traced |

A process run as root attaches to a session an unprivileged user started,
because the agent does not check who owns the file. The file holds the eBPF
programs the agent runs, so the unprivileged user controls code that runs as
root. xcover cannot refuse this, because it happens in the traced process.
Never preload the agent into a privileged process while a shared memory file
of another user exists.

In the two cases that are not traced the agent fails to open the file with
`EACCES`, the program runs normally and the session records no hit. xcover
cannot detect this, because it happens in the traced process.

bpftime leaves the file in place when xcover stops. The next
`xcover run --userspace-bpf` by the same user replaces it when the same
bpftime version wrote it and no process still uses it. bpftime does not
replace a file it did not write, for example one left by an xcover built with
another bpftime version: its syscall server does not start, and `xcover run
--userspace-bpf` exits with `the syscall server did not start` and names the
file to remove.

`xcover run --userspace-bpf` uses an existing file only when it is a regular
file owned by the user that runs xcover, with no group or other permission
bits. Otherwise it exits before it starts anything with `refusing the bpftime
shared segment <path>` and names the owner and the mode it found. This
includes root finding the file of another user: bpftime would map it whoever
owns it, and its owner would control the programs root's xcover runs. xcover
repeats the check after the syscall server started. bpftime opens the file
itself, so a file created between the first check and that open is mapped
before the second check stops xcover; the error then says to treat the run as
untrusted. The second check refuses a file that is gone in the same way. After
a successful start a file exists at the path, because bpftime either created
it or reused it. bpftime does not remove the file when it exits, and a segment
stays mapped after its owner removes the file. Another unprivileged user
cannot open the file, and
`xcover run --userspace-bpf` then exits with `cannot open the bpftime shared
segment <path>; remove it if no bpftime session uses it, or run xcover as its
owner: permission denied`. `/dev/shm` is sticky, so only the owner of the file
and root can remove it.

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
  xcover attaches one perf-event uprobe per function. Each one takes two
  bpftime handler slots out of `BPFTIME_MAX_FD_COUNT` (default 6144, clamped
  to 128 to 1048576), which is enough for about 3060 functions. Set the
  variable for `xcover run` to trace more: 10000 functions need a little
  over 20000. Past the limit the attach fails with `no space left on
  device`. The first failed attach (`attachSingleUprobes` in
  `pkg/probe/probe.go`) returns an error that aborts `xcover run` before
  readiness is signalled; the uprobes already attached are detached on close.
- **At most 32 functions for a long binary path.** bpftime stores the path
  of the traced binary in each uprobe's handler slot when the absolute path
  is shorter than 72 bytes. A longer path goes to one of 32 cells per shared
  memory segment, so the 33rd attach would fail. For that combination
  `xcover run` attaches through a symlink to the binary that it creates in a
  private directory under the temporary directory (`$TMPDIR`, default
  `/tmp`) and removes when it stops (`shortExeLink` in
  `pkg/trace/tracer.go`). The agent resolves the link inside the traced
  process and matches a binary by device and inode, so the traced process
  can be started through any path, and the report shows the path given to
  `--path`. The traced process must be able to resolve the link: when it
  cannot see that directory, for example in a container with its own `/tmp`
  or another mount namespace, the agent attaches no uprobe, xcover gets no
  error and the session records no hit. Set `TMPDIR` for `xcover run` to a
  short directory that both processes see at the same path. When the link
  itself is 72 bytes or longer,
  as with a long `TMPDIR`, the run fails with `bpftime attaches at most 32
  uprobes to a binary whose absolute path is 72 bytes or longer`. A daemon
  killed with `SIGKILL` leaves the directory behind.
- **Ring buffer size.** bpftime needs about twice the ring buffer size plus
  two pages inside a shared memory segment of `BPFTIME_SHM_MEMORY_MB` MiB
  (default 50, clamped to 1 to 10240). `xcover run` refuses up front, before
  any daemon starts, a `--ringbuf-size` that does not fit, and names the limit
  in the error. The limit is an upper bound because other maps share the
  segment. Set `BPFTIME_SHM_MEMORY_MB` to raise it. The variable applies when
  bpftime creates the segment. bpftime replaces a segment the same bpftime
  version left behind, unless a process still uses it, for example a traced
  process that is still running. It does not replace a file it did not write
  (see [Running as different users](#running-as-different-users)). A segment
  still in use keeps its size, which `xcover run` does not
  check: a ring buffer that does not fit it fails at load with
  `bpf_map_create: cannot allocate memory: events`. Stop the processes that
  use the segment before the new value takes effect.
- **Files left behind.** A session leaves `/dev/shm/bpftime_maps_shm` and a
  small directory `bpftime-synthetic-fs-<pid>-<n>` under `$TMPDIR`
  (`/tmp` by default). Nothing removes them.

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
  against glibc and imports glibc-only symbols (`gnu_get_libc_version`,
  `__vasprintf_chk` and others), which musl's loader cannot resolve. An agent
  built against musl would lift this.
- setuid or setgid binaries. The dynamic linker ignores `LD_PRELOAD` for
  privileged executables (secure-execution mode).

For unsupported binaries use the default kernel uprobe mode. It works on any
ELF binary regardless of linking and needs no agent.
