//go:build linux && userspace

package bpftime

import "C"

// The import above makes the userspace build link dynamically: LD_PRELOAD of
// the bpftime syscall server is ignored by a static binary.
//
// It also links runtime/cgo, which a cgo-free dynamic build (-buildmode=pie)
// lacks and which lets the Go signal handler run on a thread the Go runtime
// did not create. The syscall server starts such threads to answer seccomp
// notifications (spawn in bpftime's syscall-server/src/seccomp_notifier.rs),
// and its epoll_wait emulation, which runs on them, unblocks SIGINT and
// SIGTERM while it waits (wait_events in syscall-server/src/standalone.rs).
// Without runtime/cgo a signal the kernel delivers to one of them makes the
// Go runtime exit with "fatal: bad g in signal handler" and xcover writes no
// report.

// cgoLinked reports that this build links runtime/cgo. EnsureSyscallServer
// refuses to start userspace mode in a build where it is false.
const cgoLinked = true
