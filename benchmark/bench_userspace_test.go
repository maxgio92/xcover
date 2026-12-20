//go:build linux && userspace

package benchmark

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/maxgio92/xcover/pkg/bpftime"
	"github.com/maxgio92/xcover/pkg/trace"
	"github.com/rs/zerolog"
)

const (
	reportPathUserspace = "results/bench-report-userspace.json"

	// Userspace attach via bpftime SHM negotiation needs a longer warmup
	// than kernel uprobes.
	tracerWarmupUserspace = 1 * time.Second

	// envLoader selects the loader mode of the test binary, see startLoader.
	envLoader = "XCOVER_BENCH_LOADER"

	// Set by bpftime.EnsureSyscallServer in the process it re-executes.
	envSyscallServerLoaded = "XCOVER_BPFTIME_LOADED"
	envGoSeccomp           = "BPFTIME_GO_SECCOMP"

	// loaderReadyLine is what the loader prints on stdout after tracer.Init
	// succeeded and the warmup elapsed with tracer.Run still running. Probes
	// are attached in Run, so a later attach failure shows only in the
	// loader's exit code.
	loaderReadyLine = "xcover-bench-loader-ready"

	// loaderReadyTimeout bounds the wait for loaderReadyLine, that is for
	// loading the syscall server, tracer.Init and the warmup.
	loaderReadyTimeout = 5 * time.Minute

	// loaderExitTimeout bounds the wait for the loader to detach and exit.
	loaderExitTimeout = 2 * time.Minute
)

// agentLibPath is the path to the extracted bpftime agent library, set in
// TestMain and used by runTargetUserspace.
var agentLibPath string

var (
	baselineSamples []float64
	hitSamples      []float64
	idleSamples     []float64
	missSamples     []float64
)

func TestMain(m *testing.M) {
	// The loader re-executes this binary with envLoader set. Only that
	// process loads the bpftime syscall server: the server installs a seccomp
	// filter, which every descendant inherits and none can remove, so the
	// process that starts the targets must stay free of it.
	if os.Getenv(envLoader) == "1" {
		os.Exit(runLoader())
	}

	// Extract the bpftime agent library to a temp file so it can be
	// injected into the tracee via LD_PRELOAD.
	var err error
	agentLibPath, err = bpftime.ExtractAgent()
	if err != nil {
		fmt.Fprintf(os.Stderr, "bpftime: extract agent: %v\n", err)
		os.Exit(1)
	}
	defer os.Remove(agentLibPath)

	if err := buildTargets(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to build targets: %v\n", err)
		os.Exit(1)
	}

	if err := checkTargetsUnfiltered(); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}

	code := m.Run()

	report := &Report{
		Baseline: summarise(baselineSamples),
		Hit:      summarise(hitSamples),
		Idle:     summarise(idleSamples),
		Miss:     summarise(missSamples),
	}
	report.Overheads = Overheads{
		IdleVsBaseline: relOverhead(report.Idle, report.Baseline),
		HitVsBaseline:  relOverhead(report.Hit, report.Baseline),
		HitVsIdle:      relOverhead(report.Hit, report.Idle),
		MissVsBaseline: relOverhead(report.Miss, report.Baseline),
		MissVsIdle:     relOverhead(report.Miss, report.Idle),
		MissVsHit:      relOverhead(report.Miss, report.Hit),
	}
	if err := os.MkdirAll("results", 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "failed to create results dir: %v\n", err)
	}
	if err := writeReport(reportPathUserspace, report); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write report: %v\n", err)
	}

	os.Exit(code)
}

// targetEnv returns the environment of a target process: the one of the test
// process without the variables that drive bpftime in the loader.
func targetEnv() []string {
	return filterEnv(os.Environ(), "LD_PRELOAD", envLoader, envSyscallServerLoaded, envGoSeccomp)
}

// checkTargetsUnfiltered starts a child the way the targets are started and
// fails when it carries a seccomp filter. A filter inherited from the loader
// makes the bpftime agent's syscalls in the tracee wait for the loader's
// supervisor thread, a cost a tracee started by the user never pays.
func checkTargetsUnfiltered() error {
	cmd := exec.Command("cat", "/proc/self/status")
	cmd.Env = targetEnv()
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("read the seccomp state of a target process: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(line, "Seccomp_filters:"); ok {
			if n := strings.TrimSpace(v); n != "0" {
				return fmt.Errorf("target processes inherit %s seccomp filter(s) from the benchmark process: the bpftime syscall server must be loaded in the loader process only", n)
			}
			return nil
		}
	}
	return errors.New("no Seccomp_filters line in /proc/self/status: cannot tell whether target processes are free of the loader's seccomp filter")
}

// runTargetUserspace executes the target binary with the bpftime agent
// injected via LD_PRELOAD and returns the ns/call value the binary prints.
func runTargetUserspace(binary string) (float64, error) {
	cmd := exec.Command(binary)
	cmd.Env = append(targetEnv(),
		fmt.Sprintf("LD_PRELOAD=%s", agentLibPath),
		"BPFTIME_VM_NAME=ubpf",
	)
	out, err := cmd.Output()
	if err != nil {
		return 0, err
	}
	// bpftime's bpf_printk writes to stdout, so the output may contain log
	// lines before the timing result. The binary always prints the float last.
	last := lastLine(string(out))
	return strconv.ParseFloat(last, 64)
}

// runTargetBaseline executes the target binary without bpftime injection.
func runTargetBaseline(binary string) (float64, error) {
	cmd := exec.Command(binary)
	cmd.Env = targetEnv()
	out, err := cmd.Output()
	if err != nil {
		return 0, err
	}
	return strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
}

// lastLine returns the last non-empty line of s, trimmed of whitespace.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return strings.TrimSpace(s)
}

// filterEnv returns a copy of env with all entries for the given keys removed.
func filterEnv(env []string, keys ...string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		name, _, _ := strings.Cut(e, "=")
		if !slices.Contains(keys, name) {
			out = append(out, e)
		}
	}
	return out
}

// startLoader starts an xcover tracer in userspace BPF mode in a child
// process, so that the targets this process starts are siblings of the loader
// and not its descendants. It returns after the loader's tracer.Init succeeded
// and the warmup elapsed, and stops the loader when the benchmark ends,
// failing the benchmark if the tracer returned an error.
func startLoader(tb testing.TB, binary, include string) {
	tb.Helper()

	self, err := os.Executable()
	if err != nil {
		tb.Fatalf("resolve the test binary: %v", err)
	}

	var stderr bytes.Buffer
	cmd := exec.Command(self, binary, include)
	// Dropping the syscall server sentinel makes the loader always load it.
	cmd.Env = append(filterEnv(os.Environ(), envLoader, envSyscallServerLoaded), envLoader+"=1")
	cmd.Stderr = &stderr
	// The loader runs until its stdin reaches end of file, which also
	// happens when this process dies.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		tb.Fatalf("loader stdin: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		tb.Fatalf("loader stdout: %v", err)
	}
	if err := cmd.Start(); err != nil {
		tb.Fatalf("start loader: %v", err)
	}

	// Drain stdout to end of file so the loader never blocks on a full pipe
	// and Wait is called only once the reads are done.
	ready := make(chan struct{})
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		sc := bufio.NewScanner(stdout)
		seen := false
		for sc.Scan() {
			if !seen && sc.Text() == loaderReadyLine {
				seen = true
				close(ready)
			}
		}
		// Keep reading past a line the scanner cannot hold.
		io.Copy(io.Discard, stdout) //nolint:errcheck
	}()

	exited := make(chan error, 1)
	go func() {
		<-drained
		exited <- cmd.Wait()
	}()

	stop := func() error {
		stdin.Close() //nolint:errcheck
		select {
		case err := <-exited:
			return err
		case <-time.After(loaderExitTimeout):
			cmd.Process.Kill() //nolint:errcheck
			<-exited           //nolint:errcheck
			return fmt.Errorf("no exit within %s, killed", loaderExitTimeout)
		}
	}

	select {
	case <-ready:
	case err := <-exited:
		tb.Fatalf("loader exited before it was ready: %v\n%s", err, stderr.String())
	case <-time.After(loaderReadyTimeout):
		err := stop()
		tb.Fatalf("loader not ready within %s (stop: %v)\n%s", loaderReadyTimeout, err, stderr.String())
	}

	tb.Cleanup(func() {
		if err := stop(); err != nil {
			tb.Errorf("stop loader: %v\n%s", err, stderr.String())
		}
	})

	if os.Getenv("XCOVER_PAUSE_TRACEE") == "1" {
		fmt.Printf("\n>>> SHM ready. In another terminal run:\n    catchsegv env LD_PRELOAD=%s BPFTIME_VM_NAME=ubpf BPFTIME_LOG_OUTPUT=console SPDLOG_LEVEL=debug %s\n>>> Press Enter when done.\n", agentLibPath, binary)
		if tty, err := os.Open("/dev/tty"); err == nil {
			buf := make([]byte, 1)
			tty.Read(buf) //nolint:errcheck
			tty.Close()
		}
	}
}

// runLoader is the body of the loader process started by startLoader. It
// runs the tracer for the executable and include pattern given as arguments
// until stdin reaches end of file, and returns the process exit code.
func runLoader() int {
	// On the first invocation this re-execs the process with the bpftime
	// syscall server preloaded; the re-exec'd process continues from here.
	if err := bpftime.EnsureSyscallServer(); err != nil {
		fmt.Fprintf(os.Stderr, "bpftime: load syscall-server: %v\n", err)
		return 1
	}
	if len(os.Args) != 3 {
		fmt.Fprintf(os.Stderr, "loader: want <binary> <include pattern>, got %q\n", os.Args[1:])
		return 1
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := zerolog.Nop()

	tracee := trace.NewUserTracee(
		trace.WithTraceeExePath(os.Args[1]),
		trace.WithTraceeSymPatternInclude(os.Args[2]),
		trace.WithTraceeLogger(logger),
	)
	tracer := trace.NewUserTracer(
		trace.WithTracerTracee(tracee),
		trace.WithTracerReport(false),
		trace.WithTracerStatus(false),
		trace.WithTracerLogger(logger),
		trace.WithTracerUserspaceBPF(true),
	)

	if err := tracer.Init(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "tracer init (userspace): %v\n", err)
		return 1
	}

	runErr := make(chan error, 1)
	go func() {
		runErr <- tracer.Run(ctx)
	}()

	// Run blocks until ctx is cancelled, so returning during the warmup
	// means the tracer is not running, whatever the error.
	select {
	case err := <-runErr:
		fmt.Fprintf(os.Stderr, "tracer run (userspace) ended during the warmup: %v\n", err)
		return 1
	case <-time.After(tracerWarmupUserspace):
	}
	fmt.Println(loaderReadyLine)

	io.Copy(io.Discard, os.Stdin) //nolint:errcheck
	cancel()
	// Run returns nil when it stops on cancellation alone.
	if err := <-runErr; err != nil {
		fmt.Fprintf(os.Stderr, "tracer run (userspace): %v\n", err)
		return 1
	}
	return 0
}

// BenchmarkBaseline measures plain function-call overhead with no probes
// attached. Reference point for computing userspace BPF overhead.
func BenchmarkBaseline(b *testing.B) {
	for i := 0; i < b.N; i++ {
		ns, err := runTargetBaseline(idleBinary)
		if err != nil {
			b.Fatal(err)
		}
		b.ReportMetric(ns, "ns/call")
		baselineSamples = append(baselineSamples, ns)
	}
}

// BenchmarkHit measures userspace BPF overhead on the steady-state hit path.
// No kernel trap — the BPF program runs inside the tracee via the bpftime
// agent.
func BenchmarkHit(b *testing.B) {
	startLoader(b, hitBinary, `^target_func$`)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ns, err := runTargetUserspace(hitBinary)
		if err != nil {
			b.Fatal(err)
		}
		b.ReportMetric(ns, "ns/call")
		hitSamples = append(hitSamples, ns)
	}
}

// BenchmarkIdle measures overhead on unprobed code while a probe is attached
// to a different function. Expected result: idle ≈ baseline.
func BenchmarkIdle(b *testing.B) {
	startLoader(b, idleBinary, `^target_func$`)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ns, err := runTargetUserspace(idleBinary)
		if err != nil {
			b.Fatal(err)
		}
		b.ReportMetric(ns, "ns/call")
		idleSamples = append(idleSamples, ns)
	}
}

// BenchmarkMiss measures userspace BPF overhead on the cold path.
// Every firing hits the slow path (map update + ringbuf reserve + submit).
func BenchmarkMiss(b *testing.B) {
	startLoader(b, missBinary, `^func_[0-9]+$`)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ns, err := runTargetUserspace(missBinary)
		if err != nil {
			b.Fatal(err)
		}
		b.ReportMetric(ns, "ns/call")
		missSamples = append(missSamples, ns)
	}
}
