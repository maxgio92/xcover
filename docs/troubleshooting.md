# Troubleshooting

Each entry lists the message you see, why it happens and what to do. Messages
are quoted from the source and the file that prints them is named, so you can
check the current wording. In `--detach` mode the daemon's own output goes to
`/tmp/xcover.log`; `xcover run --detach` itself exits 0 as soon as the daemon
is started, even if the daemon fails a moment later. Read that file when a
command prints nothing useful.

## `xcover is not running`

Printed by `xcover wait` (`pkg/cmd/wait/wait.go`), `xcover stop`
(`pkg/cmd/stop/stop.go`) and `xcover status` (`pkg/cmd/status/status.go`).
The three share one check in `pkg/cmd/common/common.go`. `wait` and `stop`
append the reason: `: PID file /tmp/xcover.pid not found` when the file is
missing, or `: stale PID file /tmp/xcover.pid (PID <n>)` when the file names
a process that is gone. `status` prints the bare message and exits 0.

**Cause.** `/tmp/xcover.pid` is missing, or the PID it names is not alive.
Either `xcover run --detach` was never started, or the daemon exited before
`wait` ran, most often because the BPF program failed to load or the function
list was empty. The daemon removes the PID file on a clean exit, so a stale
file means it was killed or crashed. A PID file with unparsable content, or
with a PID of zero or below, gives `invalid PID file /tmp/xcover.pid` from
both `wait` and `stop` instead. `run` writes the file through a temp file and
a rename (`WritePID` in `pkg/cmd/common/common.go`), so a `wait` that starts
right after `run --detach` never reads a half-written or empty file.

**Fix.** Read `/tmp/xcover.log` for the daemon's error and fix that first.
There is nothing to stop. A stale PID file stays until the next
`xcover run --detach` overwrites it or you delete it by hand. An invalid PID
file is replaced the same way. `wait` and `stop` print the last 20 lines of
`/tmp/xcover.log` on stderr before either message, with colour codes
removed.

## `xcover exited before becoming ready`

Printed by `xcover wait` (`pkg/cmd/wait/wait.go`) when the daemon dies while
`wait` is already polling for readiness. If the daemon is already gone when
`wait` starts, it prints `xcover is not running` instead.

**Cause.** The daemon failed after start-up: symbol resolution, BPF load or
uprobe attach returned an error, so it exited instead of signalling readiness.

**Fix.** Read `/tmp/xcover.log` for the error and see the matching entry in
this page. `wait` prints the last 20 lines of `/tmp/xcover.log` on stderr
before the error.

## `timeout waiting for profiler readiness`

Printed by `xcover wait` after `--timeout` (default 2 minutes) elapses
(`pkg/cmd/wait/wait.go`). `wait` polls the readiness socket every 500 ms.

**Cause.** The daemon is alive but has not signalled readiness. Attaching
thousands of functions takes time, in particular in userspace BPF mode, which
attaches one uprobe per function. A daemon stuck before attach shows the same
symptom.

**Fix.** Raise the limit, for example `xcover wait --timeout 10m`, or narrow
the probe set with `--scope project`, `--include` or `--exclude`. Check
`/tmp/xcover.log` for progress or errors. `wait` prints the last 20 lines of
`/tmp/xcover.log` on stderr before the error so recent progress is visible.

## `Daemon already running`

Printed by `xcover run --detach` (`pkg/cmd/run/run.go`). The command exits 0
and starts nothing. A foreground `xcover run` returns the same text as an
error on stderr and exits 1, leaving `/tmp/xcover.pid` untouched.

**Cause.** `/tmp/xcover.pid` names a live process. Only one daemon can run
per host because the state paths are fixed.

**Fix.** Run `sudo xcover status` to see the PID, then `sudo xcover stop` to
end that session before starting a new one. If the PID belongs to an
unrelated process that reused the number, remove `/tmp/xcover.pid` by hand.

## `/tmp/xcover.sock is in use by a running listener`

Printed by `xcover run` (`pkg/healthcheck/healthcheck.go`). The error is
returned through the tracer's `Init` (`pkg/trace/tracer.go`) and wrapped by
`pkg/cmd/run/run.go`. A foreground run prints `Error: failed to init tracer:
/tmp/xcover.sock is in use by a running listener` on stderr and exits 1. A
detached run writes it only to `/tmp/xcover.log`; `xcover run --detach`
itself still exits 0.

**Cause.** Another process, usually a live xcover daemon whose PID file no
longer names it, holds the socket, for example after `/tmp/xcover.pid` was
removed by hand. The PID check passed, so the run reached the socket. A socket
that still answers is left in place; only a socket that refuses the connection
is replaced.

**Fix.** Find the process that holds the socket with `ss -xlp` or
`fuser /tmp/xcover.sock` and stop it. Or write its PID back to
`/tmp/xcover.pid` and run `sudo xcover stop`.

## `xcover did not stop within the timeout and was force killed`

Returned by `xcover stop` (`pkg/cmd/stop/stop.go`), which exits with a
non-zero status.

**Cause.** The daemon did not exit within the grace period (`--timeout`,
default 30 seconds) after `SIGTERM`, so `stop` sent `SIGKILL`. A killed daemon
writes no report.

**Fix.** Expect `xcover-report.json` to be missing, or stale from a previous
run. Shutdown detaches the probes and drains the event pipeline before
writing the report, so a very large binary can need more time: raise the
limit with `xcover stop --timeout 2m`. Report a reproducible case in GitHub
issues.

## `path exists but is not a Unix socket: /tmp/xcover.sock`

Printed by `xcover wait` (`pkg/cmd/wait/wait.go`).

**Cause.** Something other than xcover created `/tmp/xcover.sock`.

**Fix.** Make sure no daemon is running (`sudo xcover status`), remove the
path and start again.

## `unknown scope "x": must be "binary" or "project"`

Printed by `xcover run` (`pkg/trace/scope.go`).

**Cause.** `--scope` accepts only `binary` and `project`.

**Fix.** Pass one of the two values, or omit the flag for `binary`.

## `invalid log level "x"`

Printed by every subcommand (`pkg/cmd/cmd.go`).

**Cause.** `--log-level` accepts `trace`, `debug`, `info`, `warn`, `error`,
`fatal` and `panic` only.

**Fix.** Pass one of those values.

## `invalid --ringbuf-size "x": use a byte count or a KiB, MiB or GiB suffix` and `invalid ring buffer size N: must be a power of two, a multiple of the P byte page size ...`

Printed by `xcover run` (`pkg/cmd/run/run.go`, `pkg/probe/probe.go`) before
the daemon starts, so the message reaches the terminal with `--detach` too.

**Cause.** `--ringbuf-size` (default `16MiB`) takes a decimal byte count,
optionally followed by `KiB`, `MiB` or `GiB`. The first message means the
value did not parse. The second means it parsed but the kernel would reject
it: the size must be a power of two, a multiple of the page size, greater
than zero and at most 2 GiB.

**Fix.** Pass a value such as `8MiB`, `64MiB` or `1GiB`, or omit the flag.

## `--ringbuf-size N does not fit the bpftime shared segment of M MiB`

Printed by `xcover run --userspace-bpf` (`pkg/cmd/run/run.go`) before the
daemon starts, so the message reaches the terminal with `--detach` too.

**Cause.** bpftime allocates about twice the ring buffer size plus two pages
inside a shared memory segment of `BPFTIME_SHM_MEMORY_MB` MiB (default 50,
clamped to 1 to 10240). The requested size does not fit. The limit is an
upper bound because other maps share the segment.

**Fix.** Lower `--ringbuf-size`, or set `BPFTIME_SHM_MEMORY_MB` to a larger
value in MiB before running `xcover run`. The variable applies when bpftime
creates the segment `/dev/shm/bpftime_maps_shm` (or the name in
`BPFTIME_GLOBAL_SHM_NAME`). A normal exit leaves the file in place, and
bpftime replaces it on the next run when the same bpftime version wrote it
and no process still uses it, for example a traced process that is still
running. A file it did not write is not replaced, see
[the syscall server did not start](#the-syscall-server-did-not-start). A
segment still in use keeps its size, and a ring buffer that does not fit it fails at load with
`bpf_map_create: cannot allocate memory: events`; stop the processes that use
the segment first.

## `cannot open the bpftime shared segment <path>`

Printed by `xcover run --userspace-bpf` (`pkg/cmd/run/run.go`) before the
daemon starts.

**Cause.** bpftime creates the shared memory file with mode 0600 and leaves
it in place when xcover stops. The file at `<path>` belongs to another user,
so the syscall server in xcover could not open it.

**Fix.** Run xcover as the owner of the file, or have the owner or root
remove it once no bpftime session uses it. See
[userspace-bpf.md](userspace-bpf.md#running-as-different-users).

## `refusing the bpftime shared segment <path>`

Printed by `xcover run --userspace-bpf` (`CheckShm` in `pkg/bpftime/shm.go`)
before the daemon starts, and again after the bpftime syscall server started.

**Cause.** The file at `<path>` exists and is not a regular file owned by the
user that runs xcover with no group or other permission bits; the message
names what it is, its owner and its mode. The file holds the programs bpftime
runs, and bpftime maps an existing file whoever owns it, so xcover does not
use one that another user wrote or can write. Root is refused too when the
file belongs to another user, for example one left by an unprivileged
`xcover run --userspace-bpf`.

**Fix.** Remove the file once no bpftime session uses it. When the message
ends with `treat this run as untrusted`, the file appeared after the first
check and the syscall server in that xcover process mapped it before xcover
stopped: find out who created it before running again. The second check also
refuses with `the file is gone` when the file was removed after the syscall
server started. After a successful start a file exists at the path, because
bpftime either created it or reused it. bpftime does not remove the file when
it exits, and a segment stays mapped after its owner removes the file. See
[userspace-bpf.md](userspace-bpf.md#running-as-different-users).

## `the syscall server did not start`

Printed by `xcover run --userspace-bpf` (`checkSyscallServerStarted` in
`pkg/bpftime/bpftime.go`) before any BPF program is loaded.

**Cause.** The bpftime syscall server did not install the seccomp listener
that traps the BPF syscalls of xcover, so xcover stops instead of loading the
programs into the kernel. There are two causes:

- The server installs the listener only after it opened the shared memory
  file. It refuses an existing file that is not a segment its own bpftime
  version wrote, for example one left by an xcover built with another
  bpftime version, and does not replace it.
- The kernel or a sandbox seccomp profile refused
  `prctl(PR_SET_NO_NEW_PRIVS)` or `seccomp()`.

**Fix.** Remove the file the error names once no bpftime session uses it,
then run `xcover run --userspace-bpf` again. If it fails the same way, allow
the `prctl` and `seccomp` syscalls in the seccomp profile of the container
or sandbox.

## `bpftime attaches at most 32 uprobes to a binary whose absolute path is 72 bytes or longer`

Printed by `xcover run --userspace-bpf` (`attachProbe` in
`pkg/trace/tracer.go`) before any uprobe is attached.

**Cause.** bpftime has room for 32 uprobes on a binary whose absolute path
is 72 bytes or longer, and more functions matched. xcover then attaches
through a symlink to the binary in a private directory it creates under the
temporary directory, and the path of that link is 72 bytes or longer too.

**Fix.** Set `TMPDIR` for `xcover run` to a shorter directory, for example
`/tmp`. Or narrow the probe set to 32 functions with `--include` or
`--exclude`.

## `bpf_program__attach_uprobe: no space left on device`

Printed by `xcover run --userspace-bpf` when an attach fails
(`attachSingleUprobes` in `pkg/probe/probe.go`).

**Cause.** Each uprobe takes two bpftime handler slots out of
`BPFTIME_MAX_FD_COUNT` (default 6144), which is enough for about 3060
functions.

**Fix.** Set `BPFTIME_MAX_FD_COUNT` for `xcover run` to more than twice the
number of traced functions, or narrow the probe set with `--scope`,
`--include` or `--exclude`.

## `--pid is not enforced by bpftime; drop --pid or run without --userspace-bpf`

Printed by `xcover run` (`pkg/cmd/run/run.go`) before the daemon starts, so
the message reaches the terminal with `--detach` too.

**Cause.** bpftime stores the uprobe PID but never compares it when hooking,
so a `--pid` filter would silently record hits from every process that
preloads the agent. xcover refuses the combination.

**Fix.** Drop `--pid` and trace every process that preloads the agent, or run
in kernel mode without `--userspace-bpf`.

## `xcover was not built with userspace BPF support; rebuild with -tags userspace`

Printed when `--userspace-bpf` is passed to the plain `xcover` binary
(`pkg/bpftime/bpftime_stub.go`), wrapped in
`failed to inject bpftime syscall-server`.

**Cause.** Userspace BPF mode needs the bpftime libraries embedded at build
time, which the default build does not include.

**Fix.** Build and use `xcover-userspace`: `make xcover-userspace`. See
[userspace-bpf.md](userspace-bpf.md).

## `project scope unavailable, falling back to binary scope`

A warning logged by `xcover run --scope project`
(`pkg/trace/resolver_go.go`). In `--detach` mode it appears only in
`/tmp/xcover.log`.

**Cause.** The binary carries no Go build information, was built as
`command-line-arguments` (for example `go build main.go`), or has no main
module path. Non-Go binaries always hit this. xcover then traces every
function in the binary.

**Fix.** Build the Go target as a package or module (`go build -o app .` or
`go build -o app ./cmd/app`). For non-Go binaries use `--include` and
`--exclude` instead. The report does not record which scope was used, so
check the log.

## `no functions found`

Printed by `xcover run`, wrapped in `failed to resolve functions` and
`failed to init tracer` (`pkg/trace/resolver.go`, `pkg/trace/tracee.go`).
The daemon exits and `xcover wait` reports `xcover is not running`.

**Cause.** No function passed the filters. The usual reason is an
`--include` pattern that matches nothing, or an `--exclude` pattern that
matches everything. With `--scope project`, a module whose functions were all
filtered out gives `no functions found for module "..."` instead.

**Fix.** Check the patterns against `nm --defined-only ./app | grep ' T '` or
`go tool nm ./app`. Patterns are Go (RE2) regular expressions matched against
the full symbol name, for example `^github.com/org/app/`. For C++ binaries a
pattern also matches the demangled name shown by `nm -C`, for example
`^app::net::`; template instantiations start with their return type, so leave
such a pattern unanchored, or anchor on the raw name (`^_ZN[KVRO]*3app3net`)
to keep functions from other namespaces out. Rust binaries match their
demangled name too, as `nm -C` shows it; `c++filt` additionally prints the
legacy hash suffix (`::h5d6b4c8a0f1e2d3b`) and the v0 crate disambiguator
(`[3c1c0]`), so leave both out of the pattern. v0 names wrap the type a
method belongs to in angle brackets (`<mycrate::net::Conn>::open`,
`<mycrate::net::Conn>::open::{closure#0}`), so `^mycrate::` matches free
functions and their closures but not methods; write `^<?mycrate::` to catch
methods too. A trait impl for a foreign type renders as
`<i32 as mycrate::net::MyTrait>::run` and needs the unanchored `mycrate::`.

## `symbol filters need a symbol table; this binary has none`

Printed by `xcover run`, wrapped in `failed to resolve functions` and
`failed to init tracer` (`pkg/trace/tracee.go`). The daemon exits and
`xcover wait` reports `xcover is not running`.

**Cause.** The binary has neither `.symtab` nor `.gopclntab` (or its
`.gopclntab` could not be used; the message names the cause), so xcover
would fall back to function recovery, which names functions `func_0x<offset>`.
An `--include` or `--exclude` pattern written for real names cannot match those
synthetic names, so xcover refuses to run instead of silently ignoring the
filters. The library-only bind filters (`WithTraceeSymBindInclude`,
`WithTraceeSymBindExclude`) trigger the same refusal.

**Fix.** Drop `--include`, `--exclude` and `--scope=project` to trace every
recovered function, pass `--debug-path` with a debug file that matches the
binary, or trace an unstripped build.

## `cannot verify the debug file belongs to the executable` and other build-id errors

Printed by `xcover run --debug-path` (`pkg/trace/resolver_debug.go`). The
underlying errors are `executable or debug file has no GNU build-id` and
`debug file build-id does not match executable`.

**Cause.** xcover compares the GNU build-id note of `--path` and
`--debug-path` so probe offsets from one file are not paired with names from
another. One file has no note, or the two differ.

**Fix.** Use the debug file produced from the same link as the executable.
If your toolchain does not emit build-ids at all, pass
`--no-build-id-check`. Do not use it to silence a mismatch: the names would
not belong to the code being probed.

## `CAP_BPF and CAP_PERFMON not in the effective set`

Printed by `xcover run` before any BPF object is loaded
(`internal/preflight/preflight.go`). The process exits 1. The message names
what is missing, so it reads `CAP_PERFMON not in the effective set` when only
one capability is absent, and it ends with `: missing capabilities`.

**Cause.** Loading a BPF program needs root, or `CAP_BPF` plus
`CAP_PERFMON`. xcover reads its effective capability set at start and stops
before libbpf runs. Containers often drop these capabilities even for root.

**Fix.** Run `xcover run` with `sudo`, or grant the two capabilities to the
binary with `setcap cap_bpf,cap_perfmon+ep /path/to/xcover`. File
capabilities do not apply under `go run` or on `nosuid` mounts. In a
container, add the capabilities explicitly or run privileged. Userspace BPF
mode needs neither; see [userspace-bpf.md](userspace-bpf.md).
`--skip-preflight` bypasses the check; if the privileges are missing the load
then fails with the next entry's error.

## `error initializing BPF probe` with `permission denied` or `operation not permitted`

Printed by `xcover run` (`pkg/trace/tracer.go`, `pkg/probe/probe.go`). The
process exits 1 before any probe is attached.

**Cause.** The BPF load reached libbpf without the privileges it needs. The
preflight check of the previous entry normally stops the run earlier, so this
message usually means one of three things: the run used `--skip-preflight`,
the process is in a user namespace (a rootless container, `unshare -Ur`), or
a seccomp profile or LSM policy denies `bpf(2)`. Inside a user namespace the
capability set xcover reads is local to the namespace and can look complete,
while the kernel checks BPF privileges against the initial namespace. xcover
logs `running in a user namespace` as a warning when `/proc/self/uid_map`
shows one. With `--detach` that warning is printed on the terminal before the
daemon starts, not in `/tmp/xcover.log`. For a seccomp or LSM denial, check
the container runtime's seccomp profile.

**Fix.** Run `xcover run` with `sudo` in the initial user namespace, or grant
the two capabilities there. In a container, add them explicitly or run
privileged; a rootless engine cannot grant them, since it runs in a user
namespace itself. Userspace BPF mode needs neither; see
[userspace-bpf.md](userspace-bpf.md).

## `failed to load bpf module ... with a N byte events ring buffer: ...; lower --ringbuf-size`

Printed by `xcover run` (`pkg/probe/probe.go`), wrapped in
`error initializing BPF probe`. With `--detach` it lands in `/tmp/xcover.log`.

**Cause.** The kernel allocates every page of the events ring buffer at load
and returned `ENOMEM`. The size is the `--ringbuf-size` value after libbpf
rounding. The hint appears only for `ENOMEM`; other load errors print the
same message without it.

**Fix.** Rerun with a smaller `--ringbuf-size`, for example `4MiB`, or free
memory on the host. Raise the container memory limit if one is set. Each
first hit occupies one 16-byte record, so the default 16 MiB holds about one
million pending records.

## `error attaching probe: error attaching uprobe_multi link for N functions (first cookie 0x...)`

Returned by `xcover run` when `uprobe_multi` refuses a batch of functions
(`pkg/probe/probe.go`). The run exits before signalling readiness and writes
no report; `xcover wait` returns `xcover exited before becoming ready` if it
was already polling, or `xcover is not running` if the daemon was gone before
`wait` started.

**Cause.** The kernel rejected the `uprobe_multi` link. The most common
reason is a kernel older than 6.6 without a distribution backport. Attach
also relies on BPF cookies (5.15) and memcg-based BPF memory accounting
(5.11). The wrapped libbpf error names the actual cause.

**Fix.** Check `uname -r` and upgrade to 6.6 or newer, or a kernel that
backports `uprobe_multi`. In `--detach` mode the error is in `/tmp/xcover.log`.

## `the kernel filters uprobe_multi by thread instead of thread group`

Logged as a warning by `xcover run` when `--pid` is set, right before the
probes attach and again before the report is written. The run continues; the
warning does not stop it.

**Cause.** The kernel lacks upstream commit 46ba0e49b642 ("bpf: fix
multi-uprobe PID filtering logic"). Without it the `uprobe_multi` PID filter
matches one thread, the one whose id equals `--pid`, instead of the whole
thread group, so hits from every other thread of the process are dropped. A
Go program runs goroutines on many threads, so most of its hits are lost and
the report undercounts. Affected releases are 6.6.0 to 6.6.34, 6.9.0 to 6.9.4,
and 6.7 or 6.8 trees without a distribution backport; 6.6.35, 6.9.5 and 6.10
or newer carry the fix. xcover detects the bug with the same `link_create`
probe libbpf uses for its own feature detection (`pkg/probe/pidfilter.go`),
so the warning reflects the running kernel, not its version string. The
`kernel` field of the warning names the release.

**Fix.** Use a kernel with the fix, or drop `--pid` and rely on the
per-binary filter. The report's `pid` field tells a reader whether the filter
was active.

The variant `could not check whether the kernel filters uprobe_multi by
thread group` means the probe itself failed; the wrapped error names the
reason. Treat it the same way, since the report may undercount for the same
reason.

## `no function was hit: in userspace mode a process is traced when it starts with the bpftime agent preloaded`

Logged as a warning by `xcover run --userspace-bpf` before the report is
written, when the session ends with no function hit. The run continues; the
exit code and the report do not change. Kernel mode does not log it.

**Cause.** The bpftime agent attaches inside the traced process, and xcover
gets no error when it does not (`warnNoHits` in `pkg/trace/tracer.go`). The
traced process started without `LD_PRELOAD`, started as a user that cannot
open the shared memory file, started before `xcover wait` returned, or
started after `/dev/shm/bpftime_maps_shm` was removed. The same warning
appears when the program called none of the traced functions or was not run.

It also appears when the absolute path of the binary is 72 bytes or longer,
more than 32 functions matched, and the traced process cannot see xcover's
temporary directory, for example in a container with its own `/tmp`. xcover
then attaches through a symlink in a private directory under `$TMPDIR`
(default `/tmp`), and the agent resolves that link inside the traced
process. When it cannot, it attaches no uprobe.

**Fix.** Start the program after `xcover wait` returns, with
`LD_PRELOAD=$(xcover agent extract)`, as the user that runs xcover or as
root. For the long-path case, set `TMPDIR` for `xcover run` to a short
directory that both processes see at the same path. See
[userspace-bpf.md](userspace-bpf.md#a-session-that-records-no-hit).

## `xcover-report.json` is missing after the session

**Cause.** The report is written when the daemon receives `SIGINT` or
`SIGTERM`, in the working directory of the `xcover run` invocation. A daemon
that was killed with `SIGKILL` (including by `xcover stop` after its grace
period, 30 seconds by default), that failed before attaching, or that was
started with `--report=false` writes nothing.

**Fix.** Look in the directory where `xcover run --detach` was executed, not
where `xcover stop` ran. Read `/tmp/xcover.log` for `failed to create report
file` or an earlier error. Stop with `xcover stop` or `Ctrl-C`, never
`kill -9`.

## Coverage is lower than expected

**Cause.** Several things lower `cov_by_func` without an error:

- Functions the compiler inlined have a symbol but no entry point, so their
  probe never fires.
- The BPF program dropped calls. `xcover run` logs
  `calls not recorded: the ring buffer was full (raise --ringbuf-size) or the
  seen_funcs map rejected the insert (narrow the probe set with --scope or
  --exclude); the report may undercount coverage` on exit with the `drops`
  counter in the `dropped` field (`pkg/trace/tracer.go`, counter in
  `bpf/trace.bpf.c`). The warning lists both possible causes and cannot tell
  them apart, because both paths add to the same counter. Either the ring
  buffer was full, which happens with a small `--ringbuf-size` (one 4 KiB page
  holds 255 records) when a burst of first hits outruns the poller, or the
  kernel rejected a `seen_funcs` insert. The map is sized to the traced
  function count, so the second case is rare. The counter is the number of
  dropped calls, so it can exceed the number of functions missing from the
  report.
- `--pid` was set and the target process exited after attach, or forked and
  the work ran in a child: only the named process is traced
  (`pkg/probe/probe.go`), so hits from other processes running the binary are
  not counted and the report's `pid` field names the traced process. A target
  that is already gone at attach fails the run instead, with `no such process`.
  The value is a thread-group leader PID in xcover's own PID namespace, so a
  container-local PID selects a different process on the host.
- `--pid` was set on a kernel that filters `uprobe_multi` by thread; see the
  warning section above.
- In userspace BPF mode the bpftime agent did not attach, so nothing was
  recorded; see the `no function was hit` warning section above.

**Fix.** Read `/tmp/xcover.log`, then narrow the probe set with
`--scope project`, `--include` or `--exclude`. For the drops warning, raise
`--ringbuf-size` first if it was lowered below the default. Otherwise narrow
the probe set with `--scope` or `--exclude`. Compare `funcs_traced` with
`funcs_ack` to see which functions never fired; for C++ and Rust binaries each
`functions[]` entry carries `demangled` when it differs from `name`.
