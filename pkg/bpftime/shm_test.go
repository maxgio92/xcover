//go:build linux

package bpftime

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestCheckShmSegment(t *testing.T) {
	euid := os.Geteuid()

	// chmod after the create, so the umask does not narrow the mode.
	file := func(t *testing.T, mode os.FileMode) string {
		path := filepath.Join(t.TempDir(), "segment")
		require.NoError(t, os.WriteFile(path, nil, 0o600))
		require.NoError(t, os.Chmod(path, mode))
		return path
	}

	t.Run("an absent file passes and is not created", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "segment")
		require.NoError(t, checkShmSegment(path, euid, false))
		require.NoFileExists(t, path)
	})

	t.Run("an absent file is refused once the server mapped the segment", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "segment")
		err := checkShmSegment(path, euid, true)
		require.ErrorIs(t, err, errShmNotOwned)
		require.ErrorContains(t, err, "the file is gone")
		require.NoFileExists(t, path)
	})

	t.Run("an own file with mode 0600 passes", func(t *testing.T) {
		require.NoError(t, checkShmSegment(file(t, 0o600), euid, false))
	})

	t.Run("an own file with mode 0644 is refused", func(t *testing.T) {
		path := file(t, 0o644)
		err := checkShmSegment(path, euid, false)
		require.ErrorIs(t, err, errShmNotOwned)
		require.ErrorContains(t, err, fmt.Sprintf("%s: it is a regular file owned by uid %d with mode 0644", path, euid))
		require.ErrorContains(t, err, "remove it if no bpftime session uses it")
	})

	t.Run("a file of another uid is refused", func(t *testing.T) {
		path := file(t, 0o600)
		err := checkShmSegment(path, euid+1, false)
		require.ErrorIs(t, err, errShmNotOwned)
		require.ErrorContains(t, err, fmt.Sprintf("owned by uid %d with mode 0600, and xcover running as uid %d", euid, euid+1))
	})

	t.Run("a symlink to an own file is refused", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "link")
		require.NoError(t, os.Symlink(file(t, 0o600), path))
		err := checkShmSegment(path, euid, false)
		require.ErrorIs(t, err, errShmNotOwned)
		require.ErrorContains(t, err, "it is a symbolic link")
	})

	t.Run("a directory is refused", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "dir")
		require.NoError(t, os.Mkdir(path, 0o700))
		err := checkShmSegment(path, euid, false)
		require.ErrorIs(t, err, errShmNotOwned)
		require.ErrorContains(t, err, "it is a directory")
	})

	t.Run("a FIFO is refused without blocking", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "fifo")
		require.NoError(t, unix.Mkfifo(path, 0o600))
		err := checkShmSegment(path, euid, false)
		require.ErrorIs(t, err, errShmNotOwned)
		require.ErrorContains(t, err, "it is a special file")
	})

	t.Run("a file that does not open keeps the owner hint", func(t *testing.T) {
		if euid == 0 {
			t.Skip("root opens a file with no permission bits")
		}
		path := file(t, 0)
		err := checkShmSegment(path, euid, false)
		require.ErrorIs(t, err, unix.EACCES)
		require.NotErrorIs(t, err, errShmNotOwned)
		require.ErrorContains(t, err, "cannot open the bpftime shared segment "+path)
		require.ErrorContains(t, err, "run xcover as its owner")
	})
}

// TestCheckShm uses a real name under /dev/shm, the only directory CheckShm
// reads.
func TestCheckShm(t *testing.T) {
	name := fmt.Sprintf("xcover-test-%d", os.Getpid())
	path := filepath.Join(shmDir, name)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Skipf("cannot create a file in %s: %v", shmDir, err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })

	env := func(k string) (string, bool) {
		if k == envGlobalShmName {
			return name, true
		}

		return "", false
	}
	const untrusted = "treat this run as untrusted"

	require.NoError(t, CheckShm(env, os.Geteuid(), false))

	require.NoError(t, os.Chmod(path, 0o644))

	err := CheckShm(env, os.Geteuid(), false)
	require.ErrorContains(t, err, "refusing the bpftime shared segment "+path)
	require.NotContains(t, err.Error(), untrusted)

	err = CheckShm(env, os.Geteuid(), true)
	require.ErrorContains(t, err, "refusing the bpftime shared segment "+path)
	require.ErrorContains(t, err, untrusted)

	// A segment stays mapped after its owner unlinks the file.
	require.NoError(t, os.Remove(path))
	require.NoError(t, CheckShm(env, os.Geteuid(), false))

	err = CheckShm(env, os.Geteuid(), true)
	require.ErrorContains(t, err, "refusing the bpftime shared segment "+path)
	require.ErrorContains(t, err, untrusted)
}
