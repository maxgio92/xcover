//go:build linux && userspace

package bpftime

import "C"

// The import above makes the userspace build link dynamically: LD_PRELOAD of
// the bpftime syscall server is ignored by a static binary.
