package trace

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/stretchr/testify/require"

	"github.com/maxgio92/xcover/pkg/probe"
)

// countingProbe records Init calls without loading a BPF object. onInit, when
// set, runs inside Init so a test can observe tracer state at that moment.
type countingProbe struct {
	initCalls int
	onInit    func()
}

func (f *countingProbe) Init(context.Context) error {
	f.initCalls++
	if f.onInit != nil {
		f.onInit()
	}
	return nil
}
func (f *countingProbe) DetachLinks() {}
func (f *countingProbe) Attach(context.Context, string, []uint64, []uint64) error {
	return nil
}
func (f *countingProbe) InitEventBuf(context.Context) (chan []byte, error) { return nil, nil }
func (f *countingProbe) PollEventBuf() error                               { return nil }
func (f *countingProbe) DrainEventBuf() error                              { return nil }
func (f *countingProbe) CloseEventBuf()                                    {}
func (f *countingProbe) CloseBPFMod()                                      {}
func (f *countingProbe) Drops() (uint64, error)                            { return 0, nil }
func (f *countingProbe) CheckPIDFilter() error                             { return nil }

// TestUserTracerInit_ProbeSizedAfterTracee asserts that Init resolves the
// tracee functions before initializing the probe, so the seen_funcs map can be
// sized before the BPF object is loaded; TestDefaultProbe_CarriesFuncCount
// covers the count itself.
func TestUserTracerInit_ProbeSizedAfterTracee(t *testing.T) {
	// Keep the health check socket out of the shared /tmp path.
	origSock := HealthCheckSockPath
	HealthCheckSockPath = filepath.Join(t.TempDir(), "hc.sock")
	t.Cleanup(func() { HealthCheckSockPath = origSock })

	entries := []FunctionEntry{
		{Name: "pkg.Alpha", Offset: 0x1000},
		{Name: "pkg.Beta", Offset: 0x2000},
		{Name: "pkg.Gamma", Offset: 0x3000},
	}
	tracee := NewUserTracee(
		WithTraceeExePath("dummy-path"),
		WithTraceeResolver(func(context.Context) ([]FunctionEntry, error) { return entries, nil }),
		WithTraceeLogger(zerolog.Nop()),
	)

	tracer := NewUserTracer(
		WithTracerLogger(zerolog.Nop()),
		WithTracerTracee(tracee),
	)

	var funcsAtInit int
	probe := &countingProbe{onInit: func() { funcsAtInit = len(tracee.funcs) }}
	tracer.probe = probe

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, tracer.Init(ctx))
	t.Cleanup(func() { require.NoError(t, tracer.hcServer.ShutdownListener()) })

	require.Equal(t, len(entries), funcsAtInit, "tracee.Init must run before the probe is initialized")
	require.Equal(t, 1, probe.initCalls)
}

// TestUserTracerInit_InjectedProbe asserts that a probe injected with
// WithTracerProbe is initialized as-is and no default probe is built.
func TestUserTracerInit_InjectedProbe(t *testing.T) {
	origSock := HealthCheckSockPath
	HealthCheckSockPath = filepath.Join(t.TempDir(), "hc.sock")
	t.Cleanup(func() { HealthCheckSockPath = origSock })

	tracee := NewUserTracee(
		WithTraceeExePath("dummy-path"),
		WithTraceeResolver(func(context.Context) ([]FunctionEntry, error) {
			return []FunctionEntry{{Name: "pkg.Alpha", Offset: 0x1000}}, nil
		}),
		WithTraceeLogger(zerolog.Nop()),
	)
	probe := &countingProbe{}
	tracer := NewUserTracer(
		WithTracerLogger(zerolog.Nop()),
		WithTracerTracee(tracee),
		WithTracerProbe(probe),
	)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, tracer.Init(ctx))
	t.Cleanup(func() { require.NoError(t, tracer.hcServer.ShutdownListener()) })

	require.Equal(t, 1, probe.initCalls)
}

// TestDefaultProbe_CarriesFuncCount asserts the real probe is built with the
// tracee function count so it can size the seen_funcs map before load.
func TestDefaultProbe_CarriesFuncCount(t *testing.T) {
	tracer := NewUserTracer(WithTracerLogger(zerolog.Nop()))
	p, ok := tracer.defaultProbe(3).(*probe.Probe)
	require.True(t, ok)
	require.Equal(t, 3, p.FuncCount())
}

// TestDefaultProbe_CarriesRingBufSize asserts the real probe is built with
// the requested events ring buffer size so it can resize the map before
// load, and that an unset size stays 0 to keep the compiled default.
func TestDefaultProbe_CarriesRingBufSize(t *testing.T) {
	tracer := NewUserTracer(WithTracerLogger(zerolog.Nop()), WithTracerRingBufSize(1<<20))
	p, ok := tracer.defaultProbe(3).(*probe.Probe)
	require.True(t, ok)
	require.Equal(t, uint32(1<<20), p.RingBufSize())

	tracer = NewUserTracer(WithTracerLogger(zerolog.Nop()))
	p, ok = tracer.defaultProbe(3).(*probe.Probe)
	require.True(t, ok)
	require.Equal(t, uint32(0), p.RingBufSize())
}

// TestWarnDrops asserts the drop counter surfaces as a Warn only when calls
// were dropped, since the report may undercount in that case.
func TestWarnDrops(t *testing.T) {
	for _, tt := range []struct {
		name  string
		drops uint64
		warn  bool
	}{
		{name: "no drops stays silent", drops: 0, warn: false},
		{name: "drops warn about undercounting", drops: 3, warn: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			tracer := NewUserTracer(
				WithTracerLogger(zerolog.New(&out)),
				WithTracerProbe(&fakeProbe{drops: tt.drops}),
			)
			tracer.warnDrops()
			if tt.warn {
				require.Contains(t, out.String(), `"level":"warn"`)
				require.Contains(t, out.String(), `"dropped":3`)
				require.Contains(t, out.String(), "undercount")
				require.Contains(t, out.String(), "--ringbuf-size")
				require.Contains(t, out.String(), "--scope")
			} else {
				require.Empty(t, out.String())
			}
		})
	}
}

// TestWarnNoHits asserts a session that acked no function warns in userspace
// mode only, where the bpftime agent can skip attaching without xcover
// noticing.
func TestWarnNoHits(t *testing.T) {
	for _, tt := range []struct {
		name         string
		userspaceBPF bool
		hits         int
		warn         bool
	}{
		{name: "userspace BPF with no hit warns", userspaceBPF: true, warn: true},
		{name: "userspace BPF with a hit stays silent", userspaceBPF: true, hits: 1},
		{name: "kernel mode with no hit stays silent"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			tracer := NewUserTracer(
				WithTracerLogger(zerolog.New(&out)),
				WithTracerUserspaceBPF(tt.userspaceBPF),
			)
			for i := range tt.hits {
				tracer.ack.Store(cookie(i), struct{}{})
			}
			tracer.warnNoHits()
			if tt.warn {
				require.Contains(t, out.String(), `"level":"warn"`)
				require.Contains(t, out.String(), "no function was hit")
				require.Contains(t, out.String(), "LD_PRELOAD=$(xcover agent extract)")
				require.Contains(t, out.String(), "docs/userspace-bpf.md")
			} else {
				require.Empty(t, out.String())
			}
		})
	}
}

// TestCheckPIDFilter asserts the kernel PID filter check runs only for an
// active filter in kernel mode, warns about undercounting when the kernel
// filters by thread or the check was inconclusive, and that the warning
// repeats when warnPIDFilter runs again next to the report.
func TestCheckPIDFilter(t *testing.T) {
	for _, tt := range []struct {
		name         string
		pid          int
		userspaceBPF bool
		probeErr     error
		wantCalls    int
		wantWarn     string
	}{
		{
			name:     "no filter skips the check",
			pid:      -1,
			probeErr: probe.ErrPIDFilterByThread,
		},
		{
			name:         "userspace BPF skips the check",
			pid:          42,
			userspaceBPF: true,
			probeErr:     probe.ErrPIDFilterByThread,
		},
		{
			name:      "thread group filter stays silent",
			pid:       42,
			wantCalls: 1,
		},
		{
			name:      "thread filter warns about undercounting",
			pid:       42,
			probeErr:  probe.ErrPIDFilterByThread,
			wantCalls: 1,
			wantWarn:  "filters uprobe_multi by thread instead of thread group",
		},
		{
			name:      "inconclusive check warns about undercounting",
			pid:       42,
			probeErr:  errors.New("link_create failed: operation not permitted"),
			wantCalls: 1,
			wantWarn:  "could not check whether the kernel filters uprobe_multi by thread group",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			p := &fakeProbe{pidFilterErr: tt.probeErr}
			tracer := NewUserTracer(
				WithTracerLogger(zerolog.New(&out)),
				WithTracerProbe(p),
				WithTracerPID(tt.pid),
				WithTracerUserspaceBPF(tt.userspaceBPF),
			)

			tracer.checkPIDFilter()
			require.Equal(t, tt.wantCalls, p.pidFilterCalls)
			if tt.wantWarn == "" {
				require.Empty(t, out.String())
				return
			}
			assertPIDFilterWarning := func() {
				t.Helper()
				require.Contains(t, out.String(), `"level":"warn"`)
				require.Contains(t, out.String(), `"pid":42`)
				require.Contains(t, out.String(), `"kernel":"`)
				require.Contains(t, out.String(), "undercount")
				require.Contains(t, out.String(), "drop --pid")
				require.Contains(t, out.String(), tt.wantWarn)
			}
			assertPIDFilterWarning()

			// The recorded outcome repeats at report time without another probe call.
			out.Reset()
			tracer.warnPIDFilter()
			require.Equal(t, tt.wantCalls, p.pidFilterCalls)
			assertPIDFilterWarning()
		})
	}
}

// pathProbe records the executable path of every Attach call.
type pathProbe struct {
	countingProbe
	paths []string
}

func (f *pathProbe) Attach(_ context.Context, exePath string, _, _ []uint64) error {
	f.paths = append(f.paths, exePath)
	return nil
}

// longExePath creates an empty file whose absolute path is
// bpftimeInlinePathLen bytes or longer and returns that path.
func longExePath(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), strings.Repeat("a", bpftimeInlinePathLen))
	require.NoError(t, os.Mkdir(dir, 0o755))
	exe := filepath.Join(dir, "demo-app")
	require.NoError(t, os.WriteFile(exe, nil, 0o755))
	return exe
}

// exeLinkTempDir points the temporary directory at a new short directory, so
// a test can tell what the tracer left in it, and returns it.
func exeLinkTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "xc")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	t.Setenv("TMPDIR", dir)
	return dir
}

// setProbeCount gives tracee n functions to trace.
func setProbeCount(tracee *UserTracee, n int) {
	tracee.funcs = make(map[cookie]funcInfo, n)
	for i := range n {
		tracee.funcs[cookie(i+1)] = funcInfo{name: "f", offset: uint64(i + 1)}
	}
}

// TestAttachProbe_UserspaceLongPath proves the probe gets the executable
// path itself unless a userspace run has more uprobes than bpftime has cells
// for a long binary path: a shorter path, a probe count within the cells and
// kernel mode create no link.
func TestAttachProbe_UserspaceLongPath(t *testing.T) {
	const prefix = "/bin/"
	longPath := prefix + strings.Repeat("a", bpftimeInlinePathLen-len(prefix))
	shortPath := longPath[:bpftimeInlinePathLen-1]

	for _, tc := range []struct {
		name      string
		exePath   string
		funcs     int
		userspace bool
	}{
		{"long path at the cell count", longPath, bpftimeLongPathSlots, true},
		{"path one byte shorter", shortPath, bpftimeLongPathSlots + 1, true},
		{"kernel mode", longPath, bpftimeLongPathSlots + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := exeLinkTempDir(t)
			tracee := NewUserTracee(WithTraceeExePath(tc.exePath), WithTraceeLogger(zerolog.Nop()))
			setProbeCount(tracee, tc.funcs)
			probe := &pathProbe{}
			tracer := NewUserTracer(WithTracerLogger(zerolog.Nop()), WithTracerTracee(tracee), WithTracerUserspaceBPF(tc.userspace))
			tracer.probe = probe

			require.NoError(t, tracer.attachProbe(t.Context()))
			require.Equal(t, []string{tc.exePath}, probe.paths)
			require.Empty(t, tracer.exeLinkDir)
			entries, err := os.ReadDir(tmpDir)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

// TestAttachProbe_UserspaceLongPathLink proves a userspace run with more
// uprobes than bpftime has cells for a long binary path attaches through a
// link shorter than the limit that names the same file, in a directory only
// the user can enter, and that the tracee keeps the path as given.
func TestAttachProbe_UserspaceLongPathLink(t *testing.T) {
	// t.TempDir follows TMPDIR on its first call, so the fixture comes first.
	exe := longExePath(t)
	tmpDir := exeLinkTempDir(t)
	tracee := NewUserTracee(WithTraceeExePath(exe), WithTraceeLogger(zerolog.Nop()))
	setProbeCount(tracee, bpftimeLongPathSlots+1)
	probe := &pathProbe{}
	tracer := NewUserTracer(WithTracerLogger(zerolog.Nop()), WithTracerTracee(tracee), WithTracerUserspaceBPF(true))
	tracer.probe = probe

	require.NoError(t, tracer.attachProbe(t.Context()))
	t.Cleanup(tracer.removeExeLink)

	require.Len(t, probe.paths, 1)
	link := probe.paths[0]
	require.Less(t, len(link), bpftimeInlinePathLen)
	require.Equal(t, tmpDir, filepath.Dir(filepath.Dir(link)))
	require.Equal(t, exe, tracee.exePath)

	linkInfo, err := os.Stat(link)
	require.NoError(t, err)
	exeInfo, err := os.Stat(exe)
	require.NoError(t, err)
	require.True(t, os.SameFile(exeInfo, linkInfo), "%s must name %s", link, exe)

	target, err := os.Readlink(link)
	require.NoError(t, err)
	resolved, err := filepath.EvalSymlinks(exe)
	require.NoError(t, err)
	require.Equal(t, resolved, target)

	dirInfo, err := os.Stat(filepath.Dir(link))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())

	tracer.removeExeLink()
	entries, err := os.ReadDir(tmpDir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

// TestAttachProbe_UserspaceLongPathNoShortLink proves that a temporary
// directory too long for a link under the limit fails the attach with an
// error naming the limit, before any attach, and leaves nothing behind.
func TestAttachProbe_UserspaceLongPathNoShortLink(t *testing.T) {
	tmpDir := filepath.Join(t.TempDir(), strings.Repeat("t", bpftimeInlinePathLen))
	require.NoError(t, os.Mkdir(tmpDir, 0o755))
	t.Setenv("TMPDIR", tmpDir)

	tracee := NewUserTracee(WithTraceeExePath(longExePath(t)), WithTraceeLogger(zerolog.Nop()))
	setProbeCount(tracee, bpftimeLongPathSlots+1)
	probe := &pathProbe{}
	tracer := NewUserTracer(WithTracerLogger(zerolog.Nop()), WithTracerTracee(tracee), WithTracerUserspaceBPF(true))
	tracer.probe = probe

	err := tracer.attachProbe(t.Context())
	require.ErrorContains(t, err, "at most 32 uprobes")
	require.ErrorContains(t, err, "72 bytes or longer")
	require.ErrorContains(t, err, "TMPDIR")
	require.Empty(t, probe.paths)
	entries, err := os.ReadDir(tmpDir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

// TestAttachProbe_UserspaceLongPathRelativeTempDir proves a relative TMPDIR
// yields an absolute link, since the bpftime agent resolves the path from the
// working directory of the tracee, and that the length limit applies to the
// absolute link.
func TestAttachProbe_UserspaceLongPathRelativeTempDir(t *testing.T) {
	// t.TempDir follows TMPDIR on its first call, so the fixture comes first.
	exe := longExePath(t)

	for _, tc := range []struct {
		name    string
		wdLen   int
		wantErr bool
	}{
		{"short working directory", 0, false},
		{"working directory at the limit", bpftimeInlinePathLen, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := os.MkdirTemp("/tmp", "xc")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, os.RemoveAll(root)) })
			wd := root
			if tc.wdLen > 0 {
				wd = filepath.Join(wd, strings.Repeat("w", tc.wdLen))
			}
			require.NoError(t, os.MkdirAll(filepath.Join(wd, "t"), 0o755))
			t.Chdir(wd)
			t.Setenv("TMPDIR", "t")

			tracee := NewUserTracee(WithTraceeExePath(exe), WithTraceeLogger(zerolog.Nop()))
			setProbeCount(tracee, bpftimeLongPathSlots+1)
			probe := &pathProbe{}
			tracer := NewUserTracer(WithTracerLogger(zerolog.Nop()), WithTracerTracee(tracee), WithTracerUserspaceBPF(true))
			tracer.probe = probe

			err = tracer.attachProbe(t.Context())
			t.Cleanup(tracer.removeExeLink)
			if tc.wantErr {
				require.ErrorContains(t, err, "72 bytes or longer")
				require.Empty(t, probe.paths)
				entries, err := os.ReadDir("t")
				require.NoError(t, err)
				require.Empty(t, entries)
				return
			}
			require.NoError(t, err)
			require.Len(t, probe.paths, 1)
			link := probe.paths[0]
			require.True(t, filepath.IsAbs(link), "%s must be absolute", link)
			require.Less(t, len(link), bpftimeInlinePathLen)

			linkInfo, err := os.Stat(link)
			require.NoError(t, err)
			exeInfo, err := os.Stat(exe)
			require.NoError(t, err)
			require.True(t, os.SameFile(exeInfo, linkInfo), "%s must name %s", link, exe)
		})
	}
}

// TestAttachProbe_AbsoluteExePath asserts that the probe gets an absolute
// path for every form of --path, while the tracee keeps the path as given for
// the report.
func TestAttachProbe_AbsoluteExePath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	// Getwd may differ from dir by a symlink, and Abs joins with Getwd.
	wd, err := os.Getwd()
	require.NoError(t, err)

	abs := filepath.Join(wd, "demo-app")
	for _, exePath := range []string{"demo-app", "./demo-app", abs} {
		t.Run(exePath, func(t *testing.T) {
			tracee := NewUserTracee(WithTraceeExePath(exePath), WithTraceeLogger(zerolog.Nop()))
			tracee.funcs = map[cookie]funcInfo{1: {name: "main", offset: 0x1000}}
			probe := &pathProbe{}
			tracer := NewUserTracer(WithTracerLogger(zerolog.Nop()), WithTracerTracee(tracee))
			tracer.probe = probe

			require.NoError(t, tracer.attachProbe(t.Context()))
			require.Equal(t, []string{abs}, probe.paths)
			require.Equal(t, exePath, tracee.exePath)
		})
	}
}
