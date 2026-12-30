//go:build linux && userspace

package bpftime

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReexecEnv(t *testing.T) {
	const preload = "/proc/self/fd/3"

	tests := []struct {
		name string
		env  []string
		want []string
	}{
		{
			name: "no LD_PRELOAD",
			env:  []string{"PATH=/bin", "HOME=/root"},
			want: []string{
				"PATH=/bin", "HOME=/root",
				"LD_PRELOAD=" + preload, "XCOVER_BPFTIME_LOADED=1", "BPFTIME_GO_SECCOMP=1",
			},
		},
		{
			name: "empty environment",
			want: []string{"LD_PRELOAD=" + preload, "XCOVER_BPFTIME_LOADED=1", "BPFTIME_GO_SECCOMP=1"},
		},
		{
			name: "existing LD_PRELOAD is kept after the preload",
			env:  []string{"LD_PRELOAD=/lib/a.so:/lib/b.so", "PATH=/bin"},
			want: []string{
				"PATH=/bin",
				"LD_PRELOAD=" + preload + ":/lib/a.so:/lib/b.so", "XCOVER_BPFTIME_LOADED=1", "BPFTIME_GO_SECCOMP=1",
			},
		},
		{
			name: "only the first of repeated LD_PRELOAD entries is kept",
			env:  []string{"LD_PRELOAD=/lib/a.so", "PATH=/bin", "LD_PRELOAD=/lib/b.so"},
			want: []string{
				"PATH=/bin",
				"LD_PRELOAD=" + preload + ":/lib/a.so", "XCOVER_BPFTIME_LOADED=1", "BPFTIME_GO_SECCOMP=1",
			},
		},
		{
			name: "empty LD_PRELOAD adds no separator",
			env:  []string{"LD_PRELOAD="},
			want: []string{"LD_PRELOAD=" + preload, "XCOVER_BPFTIME_LOADED=1", "BPFTIME_GO_SECCOMP=1"},
		},
		{
			name: "pre-existing BPFTIME_GO_SECCOMP is not duplicated",
			env:  []string{"BPFTIME_GO_SECCOMP=yes", "PATH=/bin"},
			want: []string{
				"PATH=/bin",
				"LD_PRELOAD=" + preload, "XCOVER_BPFTIME_LOADED=1", "BPFTIME_GO_SECCOMP=1",
			},
		},
		{
			name: "pre-existing sentinel is not duplicated",
			env:  []string{"XCOVER_BPFTIME_LOADED=0", "PATH=/bin"},
			want: []string{
				"PATH=/bin",
				"LD_PRELOAD=" + preload, "XCOVER_BPFTIME_LOADED=1", "BPFTIME_GO_SECCOMP=1",
			},
		},
		{
			name: "variables sharing a prefix are kept",
			env:  []string{"LD_PRELOAD_EXTRA=x", "BPFTIME_GO_SECCOMP_X=y"},
			want: []string{
				"LD_PRELOAD_EXTRA=x", "BPFTIME_GO_SECCOMP_X=y",
				"LD_PRELOAD=" + preload, "XCOVER_BPFTIME_LOADED=1", "BPFTIME_GO_SECCOMP=1",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, reexecEnv(tt.env, preload))
		})
	}
}

func TestCheckDynamicallyLinked(t *testing.T) {
	t.Run("dynamic binary passes", func(t *testing.T) {
		// cgo.go makes every cgo-enabled userspace build of this package,
		// the test binary included, dynamically linked. Without cgo Go
		// drops cgo.go and the test binary is static.
		if !cgoLinked {
			t.Skip("test binary built with CGO_ENABLED=0 is statically linked")
		}
		require.NoError(t, checkDynamicallyLinked(selfExe))
	})

	t.Run("static binary is refused", func(t *testing.T) {
		goBin, err := exec.LookPath("go")
		if err != nil {
			t.Skipf("go toolchain not available: %v", err)
		}

		dir := t.TempDir()
		src := filepath.Join(dir, "main.go")
		require.NoError(t, os.WriteFile(src, []byte("package main\n\nfunc main() {}\n"), 0o600))

		bin := filepath.Join(dir, "static")
		cmd := exec.Command(goBin, "build", "-o", bin, src)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=", "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("static build not available: %v\n%s", err, out)
		}

		err = checkDynamicallyLinked(bin)
		require.ErrorContains(t, err, "statically linked")
		require.ErrorContains(t, err, "make xcover-userspace")
	})

	t.Run("unreadable path is an error", func(t *testing.T) {
		require.Error(t, checkDynamicallyLinked(filepath.Join(t.TempDir(), "missing")))
	})
}

func TestLockFilePath(t *testing.T) {
	tests := map[string]string{
		"bpftime_maps_shm":       "/tmp/bpftime-shm-bpftime_maps_shm.lock",
		"a/b c-1.x":              "/tmp/bpftime-shm-a_b_c-1.x.lock",
		"":                       "/tmp/bpftime-shm-default.lock",
		strings.Repeat("a", 256): "/tmp/bpftime-shm-default.lock",
	}
	for name, want := range tests {
		require.Equal(t, want, lockFilePath(name))
	}
}

func TestCheckLockFile(t *testing.T) {
	t.Run("an absent file passes and is not created", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "absent.lock")

		require.NoError(t, checkLockFile(path, os.Geteuid(), openLockFile))
		require.NoFileExists(t, path)
	})

	t.Run("an openable file passes", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "present.lock")
		require.NoError(t, os.WriteFile(path, nil, 0o666))

		require.NoError(t, checkLockFile(path, os.Geteuid(), openLockFile))
	})

	// EACCES from fs.protected_regular needs root and a file owned by
	// another user, so the open and the caller's uid are injected.
	otherUID := os.Geteuid() + 1
	for _, tc := range []struct {
		name     string
		euid     int
		openErr  syscall.Errno
		wantHint bool
	}{
		{"EACCES on another user's file names the owner", otherUID, syscall.EACCES, true},
		{"EPERM on another user's file names the owner", otherUID, syscall.EPERM, true},
		{"EACCES on the caller's own file gives no hint", os.Geteuid(), syscall.EACCES, false},
		{"another error on another user's file gives no hint", otherUID, syscall.EMFILE, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "denied.lock")
			require.NoError(t, os.WriteFile(path, nil, 0o666))

			err := checkLockFile(path, tc.euid, func(string) error { return tc.openErr })

			want := fmt.Sprintf("cannot open bpftime lock file %s: %s", path, tc.openErr)
			if tc.wantHint {
				want += fmt.Sprintf(": it is owned by uid %d; remove it or run xcover as that user", os.Geteuid())
			}
			require.ErrorIs(t, err, tc.openErr)
			require.EqualError(t, err, want)
		})
	}
}

func TestCheckShmOwner(t *testing.T) {
	euid := os.Geteuid()
	dir := t.TempDir()

	// chmod after the create, so the umask does not narrow the mode.
	file := func(name string, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, nil, 0o600))
		require.NoError(t, os.Chmod(path, mode))
		return path
	}
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(file("target", 0o600), link))
	fifo := filepath.Join(dir, "fifo")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))

	for _, tc := range []struct {
		name    string
		path    string
		euid    int
		wantErr string
	}{
		{"an absent file passes", filepath.Join(dir, "absent"), euid, ""},
		{"an own file with mode 0600 passes", file("private", 0o600), euid, ""},
		// The mode bpftime creates the segment with.
		{"an own file with mode 0644 passes", file("shared", 0o644), euid, ""},
		{"an own file with no permission bits passes", file("closed", 0), euid, ""},
		{"a file of another uid is refused", file("other", 0o644), euid + 1, "it is owned by uid %d; remove it or run xcover as that user"},
		{"a symlink to an own file is refused", link, euid, "it is not a regular file and is owned by uid %d; BPFTIME_GLOBAL_SHM_NAME must name a segment file"},
		{"a FIFO is refused", fifo, euid, "it is not a regular file and is owned by uid %d; BPFTIME_GLOBAL_SHM_NAME must name a segment file"},
		{"a directory is refused", dir, euid, "it is not a regular file and is owned by uid %d; BPFTIME_GLOBAL_SHM_NAME must name a segment file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkShmOwner(tc.path, tc.euid)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, fmt.Sprintf("refusing the bpftime shared segment %s: "+tc.wantErr, tc.path, euid))
		})
	}

	require.NoFileExists(t, filepath.Join(dir, "absent"))
}
