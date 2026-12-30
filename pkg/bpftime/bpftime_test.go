//go:build linux && userspace

package bpftime

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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

func TestCheckSyscallServerStarted(t *testing.T) {
	const shmPath = "/dev/shm/bpftime_maps_shm"

	// /proc/<pid>/fd holds one symlink per fd; the kernel names the target
	// of a seccomp listener "anon_inode:seccomp notify" (kernel/seccomp.c
	// init_listener).
	fdDir := func(t *testing.T, targets ...string) string {
		dir := t.TempDir()
		for i, target := range targets {
			require.NoError(t, os.Symlink(target, filepath.Join(dir, strconv.Itoa(i))))
		}
		return dir
	}

	t.Run("a listener fd passes", func(t *testing.T) {
		dir := fdDir(t, "/dev/null", "anon_inode:seccomp notify", "socket:[1]")
		require.NoError(t, checkSyscallServerStarted(dir, shmPath))
	})

	for name, targets := range map[string][]string{
		"no fd is refused":              nil,
		"no listener fd is refused":     {"/dev/null", "anon_inode:[eventpoll]"},
		"a file named alike is refused": {"/tmp/anon_inode:seccomp notify"},
	} {
		t.Run(name, func(t *testing.T) {
			err := checkSyscallServerStarted(fdDir(t, targets...), shmPath)
			require.ErrorContains(t, err, "the syscall server did not start")
			require.ErrorContains(t, err, "remove "+shmPath)
			require.ErrorContains(t, err, "prctl(PR_SET_NO_NEW_PRIVS) or seccomp()")
		})
	}

	t.Run("an unreadable fd directory is refused", func(t *testing.T) {
		err := checkSyscallServerStarted(filepath.Join(t.TempDir(), "absent"), shmPath)
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	// This test process has no syscall server.
	t.Run("this process is refused", func(t *testing.T) {
		require.Error(t, checkSyscallServerStarted(selfFdDir, shmPath))
	})
}

func TestShmPath(t *testing.T) {
	require.Equal(t, "/dev/shm/bpftime_maps_shm", ShmPath(func(string) (string, bool) { return "", false }))
	require.Equal(t, "/dev/shm/custom", ShmPath(func(string) (string, bool) { return "custom", true }))
}
