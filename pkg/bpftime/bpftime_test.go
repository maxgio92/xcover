//go:build linux && userspace

package bpftime

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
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
		if !cgoEnabled() {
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

// cgoEnabled reports whether the test binary was built with cgo.
func cgoEnabled() bool {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}

	for _, s := range info.Settings {
		if s.Key == "CGO_ENABLED" {
			return s.Value == "1"
		}
	}

	return false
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

		require.NoError(t, checkLockFile(path, openLockFile))
		require.NoFileExists(t, path)
	})

	t.Run("an openable file passes", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "present.lock")
		require.NoError(t, os.WriteFile(path, nil, 0o666))

		require.NoError(t, checkLockFile(path, openLockFile))
	})

	// EACCES from fs.protected_regular needs root and a file owned by
	// another user, so the open is injected.
	t.Run("an open error names the file and its owner", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "denied.lock")
		require.NoError(t, os.WriteFile(path, nil, 0o666))

		err := checkLockFile(path, func(string) error { return syscall.EACCES })

		require.ErrorIs(t, err, syscall.EACCES)
		require.EqualError(t, err, fmt.Sprintf(
			"cannot open bpftime lock file %s: permission denied: it is owned by uid %d; remove it or run xcover as that user",
			path, os.Getuid()))
	})
}
