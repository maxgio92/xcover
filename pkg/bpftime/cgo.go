//go:build linux && userspace

package bpftime

import "C"

// The import above makes the userspace build link dynamically: LD_PRELOAD of
// the bpftime syscall server is ignored by a static binary.
//
// It also links runtime/cgo, which a cgo-free dynamic build (-buildmode=pie)
// lacks and which lets the Go signal handler run on a thread the Go runtime
// did not create. The syscall server's threads receive SIGINT and SIGTERM
// like any other thread, and its epoll_wait emulation also takes a pending
// one with sigtimedwait and calls the installed handler itself
// (bpftime_epoll_wait in bpftime's runtime/src/bpftime_shm.cpp), which no
// signal mask set before the re-exec prevents. Without runtime/cgo the
// handler exits there with "fatal: bad g in signal handler" and xcover
// writes no report.

// cgoLinked reports that this build links runtime/cgo. EnsureSyscallServer
// refuses to start userspace mode in a build where it is false.
const cgoLinked = true
