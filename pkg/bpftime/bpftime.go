//go:build linux && userspace

// Package bpftime provides support for running xcover with the bpftime
// userspace BPF runtime (https://github.com/eunomia-bpf/bpftime).
//
// In userspace BPF mode, BPF programs execute entirely in userspace via the
// bpftime runtime, eliminating the kernel trap cost on every traced function
// call. Two shared libraries are involved:
//
//   - bpftime-syscall-server.so: intercepted into the xcover process itself.
//     It intercepts BPF syscalls so that map and program management stays in
//     userspace. Injected at startup via memfd and self re-exec.
//
//   - bpftime-agent.so: injected into the tracee process. It handles uprobe
//     hits in userspace. In the short term, the user must preload it manually
//     via LD_PRELOAD; xcover provides the ExtractAgent helper to obtain the
//     path to the extracted library.
//
// # Build note
//
// "make bpftime-libs" builds both libraries from the pinned bpftime commit and
// copies them under libs/, where they are embedded at compile time.
//
// The syscall server serves the loader's raw BPF syscalls by trapping them
// through seccomp user notification, enabled by BPFTIME_GO_SECCOMP in the
// re-exec environment. It is injected through LD_PRELOAD, which only the
// dynamic loader honours, so the binary must be dynamically linked:
// "make xcover-userspace" builds it with cgo and the external linker.
package bpftime

import (
	"debug/elf"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

//go:embed libs/bpftime-syscall-server.so
var syscallServerLib []byte

//go:embed libs/bpftime-agent.so
var agentLib []byte

const (
	// envGoSeccomp makes the bpftime syscall server trap raw syscalls
	// through seccomp user notification. The Go BPF loader never calls
	// libc, so symbol interposition alone does not see its syscalls.
	envGoSeccomp = "BPFTIME_GO_SECCOMP"

	envLDPreload = "LD_PRELOAD"

	selfExe = "/proc/self/exe"

	selfFdDir = "/proc/self/fd"

	// seccompListenerLink is what a seccomp user notification listener fd
	// links to under /proc/<pid>/fd.
	seccompListenerLink = "anon_inode:seccomp notify"

	syscallServerMemfdName = "bpftime-syscall-server"
	agentMemfdName         = "bpftime-agent"
	agentTempPattern       = "bpftime-agent-*.so"
)

// errNoCgo refuses a build that checkDynamicallyLinked accepts when it is a
// PIE: without runtime/cgo a signal delivered to a syscall server thread
// kills xcover before it writes the report (cgo.go).
var errNoCgo = errors.New("bpftime: xcover was built without cgo, which userspace BPF mode requires; rebuild with \"make xcover-userspace\"")

// EnsureSyscallServer injects the bpftime syscall-server library into the
// current process if it has not been loaded yet. Injection is achieved by
// writing the embedded library into an anonymous memfd and re-executing the
// current process with LD_PRELOAD set to /proc/self/fd/<n>.
//
// When the XCOVER_BPFTIME_LOADED sentinel is already set in the environment
// (i.e. we are in the re-exec'd process) it does not re-execute, and fails
// unless the syscall server is trapping syscalls and the shared segment file
// passes CheckShm. It fails without
// re-executing when the running binary was built without cgo or is statically
// linked.
//
// Must be called before any BPF operations are performed.
func EnsureSyscallServer() error {
	if !cgoLinked {
		return errNoCgo
	}

	if SyscallServerLoaded(os.LookupEnv) {
		if err := checkSyscallServerStarted(selfFdDir, ShmPath(os.LookupEnv)); err != nil {
			return err
		}

		// The file the syscall server mapped may have been created after
		// the check that ran before the re-exec.
		return CheckShm(os.LookupEnv, os.Geteuid(), true)
	}

	if err := checkDynamicallyLinked(selfExe); err != nil {
		return err
	}

	// Write the library into a memfd. Do NOT set MFD_CLOEXEC so the fd
	// survives the exec below.
	fd, err := unix.MemfdCreate(syscallServerMemfdName, 0)
	if err != nil {
		return fmt.Errorf("bpftime: memfd_create: %w", err)
	}

	if _, err := unix.Write(fd, syscallServerLib); err != nil {
		unix.Close(fd)
		return fmt.Errorf("bpftime: write syscall-server to memfd: %w", err)
	}

	newEnv := reexecEnv(os.Environ(), fmt.Sprintf("/proc/self/fd/%d", fd))

	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("bpftime: resolve executable path: %w", err)
	}

	// Replace the current process image. On success this never returns.
	if err := unix.Exec(self, os.Args, newEnv); err != nil {
		return fmt.Errorf("bpftime: re-exec: %w", err)
	}

	return nil
}

// reexecEnv returns env with preload placed first in LD_PRELOAD, ahead of any
// value already there, and with the re-exec sentinel and BPFTIME_GO_SECCOMP
// each set to 1 exactly once.
func reexecEnv(env []string, preload string) []string {
	newEnv := make([]string, 0, len(env)+3)
	seenPreload := false
	for _, e := range env {
		name, value, _ := strings.Cut(e, "=")
		switch name {
		case envSentinel, envGoSeccomp:
		case envLDPreload:
			// The dynamic loader reads the first entry only.
			if !seenPreload && value != "" {
				preload += ":" + value
			}
			seenPreload = true
		default:
			newEnv = append(newEnv, e)
		}
	}

	return append(newEnv,
		envLDPreload+"="+preload,
		envSentinel+"=1",
		envGoSeccomp+"=1",
	)
}

// checkSyscallServerStarted fails when no fd under fdDir is a seccomp
// listener. The syscall server installs its filter only after it opened the
// shared segment (syscall-server/src/rootless_agent.rs arm), and gets no
// listener when prctl(PR_SET_NO_NEW_PRIVS) or seccomp() fails
// (syscall-server/src/seccomp_notifier.rs listen); without one the loader's
// BPF syscalls reach the kernel, so the caller must stop here.
// The listener fd is the evidence instead of the Seccomp field of
// /proc/self/status, which is also 2 under a filter inherited from a
// container runtime.
func checkSyscallServerStarted(fdDir, shmPath string) error {
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return fmt.Errorf("bpftime: list open files: %w", err)
	}
	for _, e := range entries {
		// An fd closed since ReadDir, as the one ReadDir used, is skipped.
		if target, err := os.Readlink(filepath.Join(fdDir, e.Name())); err == nil && target == seccompListenerLink {
			return nil
		}
	}

	return fmt.Errorf("bpftime: the syscall server did not start, so BPF would run in the kernel. Either it refused a shared segment file it did not write, for example one left by another bpftime version: remove %s if no bpftime session uses it. Or the kernel or a sandbox seccomp profile refused prctl(PR_SET_NO_NEW_PRIVS) or seccomp(): allow both syscalls", shmPath)
}

// checkDynamicallyLinked returns an error when the ELF executable at path has
// no program interpreter, that is when it is statically linked.
func checkDynamicallyLinked(path string) error {
	f, err := elf.Open(path)
	if err != nil {
		return fmt.Errorf("bpftime: inspect %s: %w", path, err)
	}
	defer f.Close()

	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return nil
		}
	}

	return errors.New("bpftime: xcover is statically linked, so LD_PRELOAD of the bpftime syscall server is ignored; rebuild with \"make xcover-userspace\"")
}

// ExtractAgent writes the embedded bpftime agent library to a temporary file
// and returns its path. The caller is responsible for removing the file when
// it is no longer needed.
//
// The returned path is intended for use as LD_PRELOAD in the tracee
// environment:
//
//	path, err := bpftime.ExtractAgent()
//	fmt.Printf("LD_PRELOAD=%s\n", path)
func ExtractAgent() (string, error) {
	f, err := os.CreateTemp("", agentTempPattern)
	if err != nil {
		return "", fmt.Errorf("bpftime: create temp file for agent: %w", err)
	}
	defer f.Close()

	if _, err := f.Write(agentLib); err != nil {
		os.Remove(f.Name())
		return "", fmt.Errorf("bpftime: write agent library: %w", err)
	}

	// Make the library executable.
	if err := f.Chmod(0755); err != nil {
		os.Remove(f.Name())
		return "", fmt.Errorf("bpftime: chmod agent library: %w", err)
	}

	return f.Name(), nil
}
