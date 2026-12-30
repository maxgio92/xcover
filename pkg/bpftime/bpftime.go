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
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

//go:embed libs/bpftime-syscall-server.so
var syscallServerLib []byte

//go:embed libs/bpftime-agent.so
var agentLib []byte

const (
	// envSentinel is set in the environment after a successful re-exec so
	// that the second invocation does not re-exec again indefinitely.
	envSentinel = "XCOVER_BPFTIME_LOADED"

	// envGoSeccomp makes the bpftime syscall server trap raw syscalls
	// through seccomp user notification. The Go BPF loader never calls
	// libc, so symbol interposition alone does not see its syscalls.
	envGoSeccomp = "BPFTIME_GO_SECCOMP"

	envLDPreload = "LD_PRELOAD"

	selfExe = "/proc/self/exe"

	syscallServerMemfdName = "bpftime-syscall-server"
	agentMemfdName         = "bpftime-agent"
	agentTempPattern       = "bpftime-agent-*.so"

	// bpftime reads the shared memory name (shm.go) into a 256-byte buffer.
	maxShmNameLen = 255
)

// errNoCgo refuses a build that checkDynamicallyLinked accepts when it is a
// PIE: without runtime/cgo xcover dies in the signal handler on some stops
// and writes no report (cgo.go).
var errNoCgo = errors.New("bpftime: xcover was built without cgo, which userspace BPF mode requires; rebuild with \"make xcover-userspace\"")

// CheckLifecycleLock returns an error when bpftime's lifecycle lock file
// exists and the current user cannot open it. bpftime fails open in that
// case: the agent in the traced process attaches nothing and the session
// records no hit. With fs.protected_regular set the kernel refuses the open,
// even for root, when the file in sticky /tmp belongs to another user.
//
// It is a no-op in the re-executed process, where the syscall server's
// seccomp filter is installed: the check is only meaningful, and only
// needed, before EnsureSyscallServer re-executes.
func CheckLifecycleLock() error {
	if os.Getenv(envSentinel) == "1" {
		return nil
	}

	return checkLockFile(lockFilePath(ShmName(os.LookupEnv)), os.Geteuid(), openLockFile)
}

// lockFilePath mirrors shm_lifecycle_lock in bpftime's
// runtime/src/bpftime_shm_internal.cpp.
func lockFilePath(shmName string) string {
	if len(shmName) > maxShmNameLen {
		shmName = ""
	}

	sanitized := []byte(shmName)
	for i, c := range sanitized {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '_', c == '-', c == '.':
		default:
			sanitized[i] = '_'
		}
	}
	if len(sanitized) == 0 {
		sanitized = []byte("default")
	}

	return "/tmp/bpftime-shm-" + string(sanitized) + ".lock"
}

// openLockFile opens path with the flags bpftime uses. O_CREAT is what makes
// the kernel apply fs.protected_regular.
func openLockFile(path string) error {
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC, 0666)
	if err != nil {
		return err
	}

	return unix.Close(fd)
}

// checkLockFile opens path only when it exists, so that bpftime stays the one
// that creates it. A permission error on a file that does not belong to euid
// is the fs.protected_regular refusal, so only that one names the owner.
func checkLockFile(path string, euid int, open func(string) error) error {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot stat bpftime lock file: %w", err)
	}

	if err := open(path); err != nil {
		err = fmt.Errorf("cannot open bpftime lock file %s: %w", path, err)
		// os.ErrPermission matches EACCES and EPERM.
		st, ok := fi.Sys().(*syscall.Stat_t)
		if ok && int(st.Uid) != euid && errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("%w: it is owned by uid %d; remove it or run xcover as that user", err, st.Uid)
		}

		return err
	}

	return nil
}

// CheckShm returns an error when the segment file at path exists and is not a
// regular file owned by the current user. The segment holds the programs
// bpftime runs, and bpftime maps an existing file whoever owns it, so its
// owner would control what this xcover runs.
//
// Like CheckLifecycleLock it is a no-op in the re-executed process, where the
// syscall server has already opened the file.
func CheckShm(path string) error {
	if os.Getenv(envSentinel) == "1" {
		return nil
	}

	return checkShmOwner(path, os.Geteuid())
}

// checkShmOwner passes an absent file: bpftime creates it. O_PATH with
// O_NOFOLLOW opens a symlink itself, needs no permission on the file and does
// not block on a FIFO, so fstat describes what is at path. The check covers
// only a file present before bpftime is injected: a file another user creates
// between this check and bpftime's own open is not detected.
func checkShmOwner(path string, euid int) error {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot open the bpftime shared segment %s: %w", path, err)
	}

	var st unix.Stat_t
	err = unix.Fstat(fd, &st)
	_ = unix.Close(fd)
	if err != nil {
		return fmt.Errorf("cannot stat the bpftime shared segment %s: %w", path, err)
	}

	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("refusing the bpftime shared segment %s: it is not a regular file and is owned by uid %d; BPFTIME_GLOBAL_SHM_NAME must name a segment file", path, st.Uid)
	}
	if int(st.Uid) != euid {
		return fmt.Errorf("refusing the bpftime shared segment %s: it is owned by uid %d; remove it or run xcover as that user", path, st.Uid)
	}

	return nil
}

// EnsureSyscallServer injects the bpftime syscall-server library into the
// current process if it has not been loaded yet. Injection is achieved by
// writing the embedded library into an anonymous memfd and re-executing the
// current process with LD_PRELOAD set to /proc/self/fd/<n>.
//
// The function is a no-op when the XCOVER_BPFTIME_LOADED sentinel is already
// set in the environment (i.e. we are in the re-exec'd process). It fails
// without re-executing when the running binary was built without cgo or is
// statically linked.
//
// Must be called before any BPF operations are performed.
func EnsureSyscallServer() error {
	if !cgoLinked {
		return errNoCgo
	}

	if os.Getenv(envSentinel) == "1" {
		return nil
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
