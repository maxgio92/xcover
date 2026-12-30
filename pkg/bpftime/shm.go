//go:build linux

package bpftime

import (
	"errors"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// bpftime backs the segment with a file in this directory
// (runtime/src/shm/session.rs path).
const shmDir = "/dev/shm"

const (
	// bpftime reads the shared memory name from this variable
	// (bootstrap in its runtime/src/config.rs).
	envGlobalShmName = "BPFTIME_GLOBAL_SHM_NAME"
	defaultShmName   = "bpftime_maps_shm"

	// envSentinel is set in the environment after a successful re-exec so
	// that the second invocation does not re-exec again indefinitely.
	envSentinel = "XCOVER_BPFTIME_LOADED"
)

// errShmNotOwned marks a segment file that is not a private regular file of
// the user running xcover, or that is gone after the syscall server mapped it.
var errShmNotOwned = errors.New("refusing the bpftime shared segment")

// SyscallServerLoaded reports whether this is the process EnsureSyscallServer
// re-executed with the syscall server preloaded. That server opens the
// segment file as it loads, before any xcover code runs, so in this process
// only a CheckShm with mapped set describes the file correctly.
func SyscallServerLoaded(lookupEnv func(string) (string, bool)) bool {
	v, _ := lookupEnv(envSentinel)

	return v == "1"
}

// ShmName returns the name of the global shared memory segment bpftime uses:
// the value of BPFTIME_GLOBAL_SHM_NAME when lookupEnv finds it, the bpftime
// default otherwise.
func ShmName(lookupEnv func(string) (string, bool)) string {
	if name, ok := lookupEnv(envGlobalShmName); ok {
		return name
	}

	return defaultShmName
}

// ShmPath returns the path of the segment file bpftime opens.
func ShmPath(lookupEnv func(string) (string, bool)) string {
	return filepath.Join(shmDir, ShmName(lookupEnv))
}

// CheckShm refuses an existing segment file unless it is a regular file owned
// by euid with no group or other permission bits. The segment holds the
// programs and the handler table bpftime runs, so whoever can write it
// controls what runs in every process that maps it, and the pinned bpftime
// maps an existing file whoever owns it (runtime/src/sys/shm.rs open_segment
// checks the content only).
//
// mapped says the syscall server in this process is known to have mapped the
// segment. Without it an absent file passes: bpftime creates it with O_EXCL
// and mode 0600, or its server failed to and the caller reports that. With
// it an absent file is refused too. After a successful start a file exists
// at the path, because bpftime either created it or reused it
// (runtime/src/handler/table.rs open_server_shm). bpftime does not unlink
// it at exit (runtime/src/shm/session.rs leave_shm), and a segment stays
// mapped after its owner unlinks the file.
//
// A window remains either way, because bpftime opens the file itself: a file
// created between a check that found none and that open is mapped, and the
// check with mapped set only stops xcover before it loads BPF.
func CheckShm(lookupEnv func(string) (string, bool), euid int, mapped bool) error {
	err := checkShmSegment(ShmPath(lookupEnv), euid, mapped)
	if mapped && errors.Is(err, errShmNotOwned) {
		return fmt.Errorf("%w. The bpftime syscall server in this xcover process already mapped the file: treat this run as untrusted", err)
	}

	return err
}

// checkShmSegment refuses an absent file only when mapped is set, which says
// the syscall server already mapped the segment.
func checkShmSegment(path string, euid int, mapped bool) error {
	// The flags bpftime uses for an existing segment (runtime/src/sys/shm.rs
	// segment), so a file bpftime cannot open fails here the same way.
	// O_NONBLOCK keeps the open of a planted FIFO or device from blocking.
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)

	var st unix.Stat_t
	switch {
	case err == nil:
		err = unix.Fstat(fd, &st)
		_ = unix.Close(fd)
		if err != nil {
			return fmt.Errorf("stat the bpftime shared segment %s: %w", path, err)
		}
		if st.Mode&unix.S_IFMT == unix.S_IFREG && int(st.Uid) == euid && st.Mode&0o077 == 0 {
			return nil
		}
	case errors.Is(err, unix.ENOENT):
		if mapped {
			return fmt.Errorf("%w %s: the file is gone, and xcover cannot tell who owns the segment that was at this path", errShmNotOwned, path)
		}

		return nil
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.EISDIR):
		// A symlink or a directory. The lstat only fills in the message:
		// this branch refuses whatever it finds.
		if err := unix.Lstat(path, &st); err != nil {
			return fmt.Errorf("%w %s: it is not a regular file: %w", errShmNotOwned, path, err)
		}
	default:
		return fmt.Errorf("cannot open the bpftime shared segment %s; remove it if no bpftime session uses it, or run xcover as its owner: %w", path, err)
	}

	kind := "special file"
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
		kind = "regular file"
	case unix.S_IFLNK:
		kind = "symbolic link"
	case unix.S_IFDIR:
		kind = "directory"
	}

	return fmt.Errorf("%w %s: it is a %s owned by uid %d with mode %04o, and xcover running as uid %d uses only a regular file it owns with no group or other permission bits; remove it if no bpftime session uses it", errShmNotOwned, path, kind, st.Uid, st.Mode&0o7777, euid)
}
