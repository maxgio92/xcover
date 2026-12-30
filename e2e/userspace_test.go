//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maxgio92/xcover/pkg/coverage"
)

// The userspace tests share the daemon state files with every other session
// test and bpftime's single global shared memory segment with each other, so
// none of them calls t.Parallel: go test runs them one after the other.

const (
	// userspaceBinEnv names the xcover build with userspace BPF support
	// (make xcover-userspace). The userspace tests skip when it is unset,
	// whatever XCOVER_E2E_REQUIRE says: the kernel e2e jobs set that variable
	// and have no userspace binary.
	userspaceBinEnv = "XCOVER_E2E_USERSPACE_BIN"
	// userspaceRequireEnv, when set to "1", turns the precondition skips of
	// the userspace tests into failures.
	userspaceRequireEnv = "XCOVER_E2E_USERSPACE_REQUIRE"
	userspaceCScenario  = "userspace-c"
	// userspaceCInclude matches every function of the userspace-c fixture
	// but main, so the report holds only functions a test chooses to call.
	userspaceCInclude = "--include=^(add|multiply|subtract|divide)$"
	// bpftimeShmFile backs the segment the syscall server in xcover and the
	// agent in the tracee share (bpftime's default segment name). bpftime
	// leaves it behind when xcover stops.
	bpftimeShmFile = "/dev/shm/bpftime_maps_shm"
	// userspaceNoHitsWarningText is a substring of the warning the daemon
	// logs on stop when a userspace session acked no function.
	userspaceNoHitsWarningText = "no function was hit"
)

// TestUserspacePathForms checks that a userspace run attaches and reports a
// hit for each way of naming a binary in the working directory. A name
// without a slash is the one the loader would search PATH for.
func TestUserspacePathForms(t *testing.T) {
	for _, tc := range []struct {
		name string
		path func(bin string) string
	}{
		{name: "bare name", path: filepath.Base},
		{name: "dot slash", path: func(bin string) string { return "./" + filepath.Base(bin) }},
		{name: "absolute", path: func(bin string) string { return bin }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xcover := userspaceBinary(t)
			workDir := t.TempDir()
			bin := buildUserspaceCFixture(t, workDir)

			report := runUserspaceSession(t, xcover, workDir, nil, []string{"--path", tc.path(bin), userspaceCInclude}, bin, "add")

			if !slices.Contains(report.FuncsAck, "add") {
				t.Fatalf("--path %s did not ack add; ack=%v", tc.path(bin), report.FuncsAck)
			}
		})
	}
}

// TestUserspaceReportsHitAndNotHit checks that the report marks exactly the
// called functions as hit and the other traced ones as not hit.
func TestUserspaceReportsHitAndNotHit(t *testing.T) {
	xcover := userspaceBinary(t)
	workDir := t.TempDir()
	bin := buildUserspaceCFixture(t, workDir)

	report := runUserspaceSession(t, xcover, workDir, nil, []string{"--path", bin, userspaceCInclude}, bin, "add", "multiply")

	var hit, notHit []string
	for _, fn := range report.Functions {
		if fn.Hit {
			hit = append(hit, fn.Name)
		} else {
			notHit = append(notHit, fn.Name)
		}
	}
	slices.Sort(hit)
	slices.Sort(notHit)
	ack := slices.Sorted(slices.Values(report.FuncsAck))

	if want := []string{"add", "multiply"}; !slices.Equal(hit, want) || !slices.Equal(ack, want) {
		t.Fatalf("hit functions = %v, funcs_ack = %v, want both %v", hit, ack, want)
	}
	if want := []string{"divide", "subtract"}; !slices.Equal(notHit, want) {
		t.Fatalf("not hit functions = %v, want %v", notHit, want)
	}
}

// TestUserspaceReportsEveryFunctionUnderLoad calls a few thousand distinct
// functions once each in a tight loop, so the ring buffer reader receives
// them in batches, and checks that none is missing from the report.
func TestUserspaceReportsEveryFunctionUnderLoad(t *testing.T) {
	runUserspaceLoadSession(t, userspaceBinary(t), t.TempDir())
}

// TestUserspaceLongPathAttachesThroughLink traces a binary whose absolute
// path is too long for bpftime to hold once per uprobe, started through that
// path. xcover attaches through a short symlink in a directory it creates
// under the temporary directory, so every function must be reported hit, and
// it must remove that directory when it stops.
func TestUserspaceLongPathAttachesThroughLink(t *testing.T) {
	// The length of an absolute path from which bpftime keeps the path in
	// one of 32 cells (docs/userspace-bpf.md).
	const bpftimeInlinePathLen = 72

	xcover := userspaceBinary(t)
	workDir := filepath.Join(t.TempDir(), strings.Repeat("d", bpftimeInlinePathLen))
	if err := os.Mkdir(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	before := exeLinkDirs(t)

	runUserspaceLoadSession(t, xcover, workDir)

	if after := exeLinkDirs(t); !slices.Equal(after, before) {
		t.Fatalf("link directories under %s after the session = %v, want the ones from before it %v", os.TempDir(), after, before)
	}
}

// exeLinkDirs lists the directories under the temporary directory named
// like the one xcover creates for the short link to a traced binary.
func exeLinkDirs(t *testing.T) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(os.TempDir(), "xcover-*"))
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(matches, func(path string) bool {
		info, err := os.Lstat(path)
		return err != nil || !info.IsDir()
	})
}

// runUserspaceLoadSession builds in workDir a binary that calls a few
// thousand distinct functions once each, traces one run of it and fails
// unless the report marks every function as traced and hit.
func runUserspaceLoadSession(t *testing.T, xcover, workDir string) {
	t.Helper()

	const funcCount = 3000
	// bpftime takes 2 handler slots per uprobe from a pool of 6144 by
	// default (max_fd_count), as benchmark/Makefile notes, which leaves
	// room for about 3060 uprobes; the larger pool keeps the test clear of
	// that limit.
	env := []string{"BPFTIME_MAX_FD_COUNT=16384"}

	var src strings.Builder
	for i := range funcCount {
		fmt.Fprintf(&src, "int __attribute__((noinline)) func_%d(int a) { return a + %d; }\n", i, i)
	}
	src.WriteString("int main(void) {\n\tvolatile int result = 0;\n")
	for i := range funcCount {
		fmt.Fprintf(&src, "\tresult += func_%d(%d);\n", i, i)
	}
	src.WriteString("\treturn result == 0;\n}\n")

	srcFile := filepath.Join(workDir, "load.c")
	if err := os.WriteFile(srcFile, []byte(src.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(workDir, "load")
	compileC(t, workDir, srcFile, bin)

	report := runUserspaceSession(t, xcover, workDir, env, []string{"--path", bin, "--include=^func_[0-9]+$"}, bin)

	if report.ExePath != bin {
		t.Fatalf("report exe_path = %q, want the path given %q", report.ExePath, bin)
	}
	if len(report.FuncsTraced) != funcCount {
		t.Fatalf("traced %d functions, want %d", len(report.FuncsTraced), funcCount)
	}
	acked := stringSet(report.FuncsAck)
	var missing []string
	for i := range funcCount {
		if name := fmt.Sprintf("func_%d", i); !acked[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("%d of %d called functions are not acked, first ones: %v", len(missing), funcCount, missing[:min(len(missing), 10)])
	}
}

// TestUserspaceWarnsWhenNothingWasHit runs the tracee without the bpftime
// agent, so it runs untraced, and checks that the daemon log carries the
// no-hits warning next to an empty report. A second session with the agent
// preloaded must not log it.
func TestUserspaceWarnsWhenNothingWasHit(t *testing.T) {
	xcover := userspaceBinary(t)
	workDir := t.TempDir()
	bin := buildUserspaceCFixture(t, workDir)
	runArgs := []string{"--path", bin, userspaceCInclude}

	logOffset := startXcoverDaemonEnv(t, xcover, workDir, nil, append(slices.Clone(runArgs), "--userspace-bpf"))
	t.Logf("running %s without the agent", commandLine(bin, "add"))
	runCommand(t, workDir, 30*time.Second, bin, "add")
	stopXcoverDaemon(t, xcover, workDir)

	if report := readReport(t, filepath.Join(workDir, reportFile)); len(report.FuncsAck) != 0 {
		t.Fatalf("a tracee without the agent was traced; ack=%v", report.FuncsAck)
	}
	if tail := readSince(t, logFile, logOffset); !strings.Contains(tail, userspaceNoHitsWarningText) {
		t.Fatalf("daemon log does not contain %q after a session with no hit:\n%s", userspaceNoHitsWarningText, tail)
	}

	logOffset = fileSize(t, logFile)
	report := runUserspaceSession(t, xcover, workDir, nil, runArgs, bin, "add")
	if !slices.Contains(report.FuncsAck, "add") {
		t.Fatalf("the traced session did not ack add; ack=%v", report.FuncsAck)
	}
	if tail := readSince(t, logFile, logOffset); strings.Contains(tail, userspaceNoHitsWarningText) {
		t.Fatalf("daemon log contains %q after a session with a hit:\n%s", userspaceNoHitsWarningText, tail)
	}
}

// userspaceBinary returns the userspace xcover binary under test, or skips
// when it is not configured, when running as root, when another xcover
// instance owns the fixed state files or when a bpftime segment already
// exists. It registers the
// removal of the segment the test creates.
func userspaceBinary(t *testing.T) string {
	t.Helper()

	xcover := os.Getenv(userspaceBinEnv)
	if xcover == "" {
		userspaceSkipOrFail(t, "%s is not set", userspaceBinEnv)
	}
	if _, err := os.Stat(xcover); err != nil {
		t.Fatalf("userspace xcover binary is not available at %q: %v", xcover, err)
	}
	t.Logf("using userspace xcover binary: %s", xcover)

	// Userspace mode is for unprivileged users. A root run leaves a log
	// file, and after a failure a shared memory segment, that an
	// unprivileged run cannot open, so root is an unmet precondition and
	// not a product failure here.
	if os.Geteuid() == 0 {
		userspaceSkipOrFail(t, "the userspace e2e tests are running as root; run them as an unprivileged user")
	}

	for _, path := range []string{pidFile, socketFile, bpftimeShmFile} {
		if _, err := os.Stat(path); err == nil {
			userspaceSkipOrFail(t, "%s already exists", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("failed to inspect %s: %v", path, err)
		}
	}
	// A log left by a root run would make the unprivileged daemon fail to
	// start.
	if file, err := os.OpenFile(logFile, os.O_WRONLY|os.O_APPEND, 0); err == nil {
		file.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		userspaceSkipOrFail(t, "%s is not writable: %v", logFile, err)
	}

	t.Cleanup(func() {
		if err := os.Remove(bpftimeShmFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("failed to remove %s: %v", bpftimeShmFile, err)
		}
	})
	return xcover
}

// userspaceSkipOrFail is skipOrFail for the userspace tests: it obeys
// XCOVER_E2E_USERSPACE_REQUIRE and ignores XCOVER_E2E_REQUIRE.
func userspaceSkipOrFail(t *testing.T, format string, args ...any) {
	t.Helper()
	reason := fmt.Sprintf(format, args...)
	if os.Getenv(userspaceRequireEnv) == "1" {
		t.Fatalf("%s=1 but %s", userspaceRequireEnv, reason)
	}
	t.Skipf("skipping userspace e2e test: %s; set %s=1 to fail instead", reason, userspaceRequireEnv)
}

// runUserspaceSession starts a detached `run --userspace-bpf` in workDir with
// runArgs, runs the tracee once with the bpftime agent preloaded, stops the
// daemon and returns the report. env is added to the daemon and the tracee.
func runUserspaceSession(t *testing.T, xcover, workDir string, env, runArgs []string, tracee string, traceeArgs ...string) coverage.CoverageReport {
	t.Helper()

	startXcoverDaemonEnv(t, xcover, workDir, env, append(runArgs, "--userspace-bpf"))

	// Output keeps stderr out of the path that `agent extract` prints.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, xcover, "agent", "extract").Output()
	if err != nil {
		t.Fatalf("%s agent extract failed: %v", xcover, err)
	}
	agent := strings.TrimSpace(string(out))
	if _, err := os.Stat(agent); err != nil {
		t.Fatalf("agent extract printed %q, which is not a file: %v", agent, err)
	}
	t.Cleanup(func() { os.Remove(agent) })

	t.Logf("running %s with the agent preloaded", commandLine(tracee, traceeArgs...))
	traceeEnv := append(slices.Clone(env), "LD_PRELOAD="+agent)
	if out, err := commandOutputEnv(workDir, 30*time.Second, traceeEnv, tracee, traceeArgs...); err != nil {
		t.Fatalf("%s failed: %v\n%s", commandLine(tracee, traceeArgs...), err, out)
	}

	stopXcoverDaemon(t, xcover, workDir)
	return readReport(t, filepath.Join(workDir, reportFile))
}

// buildUserspaceCFixture compiles the userspace-c scenario into workDir.
func buildUserspaceCFixture(t *testing.T, workDir string) string {
	t.Helper()
	bin := filepath.Join(workDir, userspaceCScenario)
	compileC(t, workDir, filepath.Join(fixtureScenarioDir(t, userspaceCScenario), "main.c"), bin)
	return bin
}

// compileC builds src into bin with cc, and skips when cc is missing. -O0
// keeps a prologue on every function for the bpftime agent to hook.
func compileC(t *testing.T, workDir, src, bin string) {
	t.Helper()
	if _, err := exec.LookPath("cc"); err != nil {
		userspaceSkipOrFail(t, "cc is not installed: %v", err)
	}
	runCommand(t, workDir, 60*time.Second, "cc", "-O0", "-o", bin, src)
}
