//go:build linux && userspace && !cgo

package bpftime

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEnsureSyscallServerRefusesBuildWithoutCgo(t *testing.T) {
	err := EnsureSyscallServer()
	require.ErrorIs(t, err, errNoCgo)
	require.ErrorContains(t, err, "make xcover-userspace")
}
