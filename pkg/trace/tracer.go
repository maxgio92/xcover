package trace

import (
	"bytes"
	"context"
	"encoding/binary"
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"

	"github.com/maxgio92/xcover/internal/settings"
	"github.com/maxgio92/xcover/internal/utils"
	"github.com/maxgio92/xcover/pkg/coverage"
	"github.com/maxgio92/xcover/pkg/healthcheck"
	"github.com/maxgio92/xcover/pkg/probe"
)

const (
	// bpfUprobeMultiAttachMaxOffsets is the number of offsets attached per
	// uprobe_multi link. libbpf passes the offsets and cookies arrays to the
	// kernel by pointer with a count, so bpf_attr size is not a constraint; the
	// kernel caps a single link at MAX_UPROBE_MULTI_CNT (1<<20) entries. The
	// batch stays well below that cap while keeping the per-syscall arrays
	// bounded.
	bpfUprobeMultiAttachMaxOffsets = 1 << 16

	// bpftime keeps the path of a uprobe's binary in the handler slot when
	// it is shorter than bpftimeInlinePathLen bytes (name in its
	// runtime/src/handler/table.rs) and otherwise in one of
	// bpftimeLongPathSlots cells per shared segment (names in
	// runtime/src/shm/segment.rs). The attach that finds no free cell fails
	// with ENOSPC.
	bpftimeInlinePathLen = 72
	bpftimeLongPathSlots = 32

	// exeLinkName is the name of the symlink to the traced binary inside the
	// private directory shortExeLink creates.
	exeLinkName = "exe"
)

var (
	ReportFileName = fmt.Sprintf("%s-report.json", settings.CmdName)
	// HealthCheckSockPath is kept as an alias of settings.HealthCheckSockPath
	// for existing callers; internal/settings is the source of truth so
	// consumers that only need the path (e.g. e2e tests) can reference it
	// without importing this package and its BPF dependencies.
	HealthCheckSockPath = settings.HealthCheckSockPath
)

type Event struct {
	Cookie cookie
}

// Probe is the set of BPF probe operations UserTracer drives. It is
// satisfied by *probe.Probe and exists so tests can inject a fake through
// WithTracerProbe without a BPF-capable kernel.
type Probe interface {
	Init(ctx context.Context) error
	Attach(ctx context.Context, exePath string, offsets, cookies []uint64) error
	InitEventBuf(ctx context.Context) (chan []byte, error)
	// PollEventBuf polls the events buffer until DrainEventBuf or
	// CloseEventBuf, returning nil, or until a poll fails, returning that
	// error.
	PollEventBuf() error
	// DrainEventBuf ends the poll loop and delivers the records still in the
	// events buffer to the events channel, blocking while that channel is
	// full. Nothing is sent on the channel after it returns.
	DrainEventBuf() error
	CloseEventBuf()
	DetachLinks()
	CloseBPFMod()
	// Drops returns how many calls the BPF program could not record. A call
	// is lost when the ring buffer was full or the seen_funcs insert was
	// rejected.
	Drops() (uint64, error)
	// CheckPIDFilter reports whether the kernel applies the uprobe_multi PID
	// filter to the whole thread group: nil when it does,
	// probe.ErrPIDFilterByThread when it matches one thread only, and another
	// error when the check was inconclusive. It must run after Init.
	CheckPIDFilter() error
}

type UserTracer struct {
	// Tracer objects.
	probe Probe
	// Tracee objects.
	tracee *UserTracee
	// User functions being acknowledged.
	ack sync.Map
	// Cookies with no matching function, recorded so each is warned about once.
	unknown sync.Map
	// User functions being consumed.
	consumed uint64
	// pidFilterErr is the CheckPIDFilter outcome recorded at attach time, so
	// the undercount warning repeats next to the report.
	pidFilterErr error
	// HealthCheck server.
	hcServer *healthcheck.HealthCheckServer
	// exeLinkDir is the private directory shortExeLink created, empty when
	// the probes attach to the executable path itself.
	exeLinkDir string

	*UserTracerOptions
}

func NewUserTracer(opts ...UserTracerOpt) *UserTracer {
	tracer := &UserTracer{
		UserTracerOptions: &UserTracerOptions{pid: -1},
	}
	for _, opt := range opts {
		opt(tracer)
	}

	return tracer
}

func (t *UserTracer) validateTracee() error {
	if t.tracee == nil {
		return ErrTraceeNil
	}
	if t.tracee.exePath == "" {
		return ErrTraceeExePathEmpty
	}
	if len(t.tracee.funcs) == 0 {
		return ErrTraceeFuncListEmpty
	}

	return nil
}

func (t *UserTracer) Init(ctx context.Context) (err error) {
	if t.writer == nil {
		t.writer = os.Stdout
	}

	t.logger = t.logger.With().Str("component", "tracer").Logger()

	t.logger.Info().Msg("initializing tracer")

	// Start the listener before initializing the BPF module
	// and the tracee, because we want to notify the tracer
	// is alive as soon as possible.
	t.hcServer = healthcheck.NewHealthCheckServer(HealthCheckSockPath, t.logger)
	if err := t.hcServer.InitializeListener(ctx); err != nil {
		return err
	}
	// Run only shuts the listener down once it starts, so every later Init
	// failure must do it here or the socket file outlives the process.
	defer func() {
		if err == nil {
			return
		}
		if serr := t.hcServer.ShutdownListener(); serr != nil {
			t.logger.Warn().Err(serr).Msg("failed to stop listener")
		}
	}()

	// Initialize the tracee first: it resolves the symbols and function
	// offsets, and the probe needs the resulting function count to size the
	// seen_funcs map before loading the BPF object. The tracee does not depend
	// on the probe, so initializing it first is safe.
	if err := t.tracee.Init(ctx); err != nil {
		return errors.Wrapf(err, "failed to init tracer")
	}
	if err := t.validateTracee(); err != nil {
		return err
	}

	if t.probe == nil {
		t.probe = t.defaultProbe(len(t.tracee.funcs))
	}
	if err := t.probe.Init(ctx); err != nil {
		return errors.Wrap(err, "error initializing BPF probe")
	}

	return nil
}

// defaultProbe builds the kernel (or bpftime) BPF probe sized for funcCount
// traced functions.
func (t *UserTracer) defaultProbe(funcCount int) Probe {
	probeOpts := []probe.Option{
		probe.WithLogger(t.logger),
		probe.WithFuncCount(funcCount),
		probe.WithPID(t.pid),
		probe.WithRingBufSize(t.ringBufSize),
	}
	if t.userspaceBPF {
		probeOpts = append(probeOpts, probe.WithUserspaceBPF())
	}
	return probe.NewProbe(probeOpts...)
}

func (t *UserTracer) Run(ctx context.Context) error {
	// Stop the listener and remove the socket on every exit path, including
	// early error returns: otherwise the socket file outlives the process.
	defer func() {
		if err := t.hcServer.ShutdownListener(); err != nil {
			t.logger.Warn().Err(err).Msg("failed to stop listener")
		}
	}()

	// Registered before CloseBPFMod so the link outlives the uprobes that
	// name it.
	defer t.removeExeLink()

	// Defers run LIFO: CloseBPFMod must be registered before CloseEventBuf so
	// it runs second, after the ring buffer reader is closed. DrainEventBuf,
	// called on every path once polling has started, ends the poll loop.
	// CloseEventBuf then closes the reader.
	// Registering CloseBPFMod before attach also detaches the links created
	// by the batches that succeeded when a later batch or InitEventBuf fails.
	defer t.probe.CloseBPFMod()

	// Attach one uprobe per function to trace. Fail before signalling
	// readiness so `wait` never reports ready for a tracer with no probes.
	t.logger.Debug().Msg("attaching trace to selected functions")
	t.checkPIDFilter()
	if err := t.attachProbe(ctx); err != nil {
		return err
	}

	eventsCh, err := t.probe.InitEventBuf(ctx)
	if err != nil {
		return errors.Wrap(err, "error initializing probe events buffer")
	}
	defer t.probe.CloseEventBuf()

	stop := make(chan struct{})
	wg, pollErr := t.startPipeline(eventsCh, stop)

	// Signal via the UDS that the tracer is ready,
	// that is, it's consuming function events.
	t.logger.Info().Msg("tracing functions")
	t.hcServer.NotifyReadiness()

	// Print status bar.
	go t.printStatusBar(ctx, eventsCh)

	return t.waitAndReport(ctx, pollErr, stop, wg)
}

// startPipeline starts polling the ring buffer and spawns the goroutine that
// consumes events from it until stop is closed. Both are tracked by the
// returned WaitGroup, so on shutdown the caller can wait for the consumer to
// drain and for the poller to have reported its outcome. The returned channel
// receives the poll failure, if any; a poller stopped by DrainEventBuf sends
// nothing.
func (t *UserTracer) startPipeline(eventsCh <-chan []byte, stop <-chan struct{}) (*sync.WaitGroup, <-chan error) {
	var wg sync.WaitGroup

	// PollEventBuf blocks until DrainEventBuf, so it runs in its own goroutine.
	pollErr := make(chan error, 1)
	wg.Go(func() {
		if err := t.probe.PollEventBuf(); err != nil {
			pollErr <- err
		}
	})

	t.logger.Debug().Msg("consuming events from ring buffer")

	wg.Go(func() {
		t.processEvents(eventsCh, stop)
	})

	return &wg, pollErr
}

// waitAndReport blocks until ctx is cancelled or the ring buffer poll fails,
// detaches the uprobes, has the probe deliver
// what is left in the ring while the consumer is still receiving, closes
// stop so the consumer empties the events channel, waits for it, then writes
// the coverage report. After a poll or drain failure, whether it ends the
// wait or happens during shutdown, the report still covers the events
// consumed so far and the error is returned. The health check listener
// is stopped by Run's deferred ShutdownListener call.
func (t *UserTracer) waitAndReport(ctx context.Context, pollErr <-chan error, stop chan<- struct{}, wg *sync.WaitGroup) error {
	var runErr error
	pollFailed := func(err error) {
		runErr = errors.Wrap(err, "ring buffer poll failed, the report is incomplete")
		t.logger.Error().Err(err).Msg("ring buffer poll failed")
	}
	select {
	case <-ctx.Done():
		t.logger.Debug().Msg("received signal")
	case err := <-pollErr:
		pollFailed(err)
	}

	// Detach before draining: in kernel mode the ring is then no longer
	// written, so one pass over it is complete. Under bpftime the drain
	// keeps reading for a quiet period instead; see Probe.DrainEventBuf.
	t.probe.DetachLinks()
	// The consumer keeps receiving until stop is closed, so a drain that
	// fills the events channel is not blocked forever.
	drainErr := t.probe.DrainEventBuf()
	close(stop)

	// Waiting for the consumer to drain and the poller to return.
	wg.Wait()
	// The poller runs until the drain, so it can still fail after
	// cancellation was observed; that report is short as well.
	if runErr == nil {
		select {
		case err := <-pollErr:
			pollFailed(err)
		default:
		}
	}
	if drainErr != nil && runErr == nil {
		runErr = errors.Wrap(drainErr, "ring buffer drain failed, the report is incomplete")
		t.logger.Error().Err(drainErr).Msg("ring buffer drain failed")
	}
	t.logger.Info().Msg("terminating...")

	t.warnDrops()
	t.warnPIDFilter()
	// A poll failure already explains missing hits.
	if runErr == nil {
		t.warnNoHits()
	}

	return stderrors.Join(runErr, t.writeReport(ReportFileName))
}

// warnDrops reads the BPF drop counter and warns when calls could not be
// recorded because the ring buffer was full or the seen_funcs insert was
// rejected: their functions may be missing from the report.
func (t *UserTracer) warnDrops() {
	drops, err := t.probe.Drops()
	if err != nil {
		t.logger.Warn().Err(err).Msg("failed to read the dropped calls counter")
		return
	}
	if drops > 0 {
		t.logger.Warn().Uint64("dropped", drops).
			Msg("calls not recorded: the ring buffer was full (raise --ringbuf-size) or the seen_funcs map rejected the insert (narrow the probe set with --scope or --exclude); the report may undercount coverage")
	}
}

// checkPIDFilter asks the probe whether the kernel applies the --pid filter
// to the whole thread group and warns when it does not, or when the check was
// inconclusive. It runs only for an active filter in kernel mode: bpftime
// never enforces the pid and the run command refuses that combination. The
// outcome is kept so waitAndReport repeats the warning next to the report,
// like the drop counter.
func (t *UserTracer) checkPIDFilter() {
	if t.pid <= 0 || t.userspaceBPF {
		return
	}
	t.pidFilterErr = t.probe.CheckPIDFilter()
	t.warnPIDFilter()
}

// warnPIDFilter warns that the report may undercount when checkPIDFilter
// found a kernel that filters uprobe_multi by thread, or could not tell.
func (t *UserTracer) warnPIDFilter() {
	if t.pidFilterErr == nil {
		return
	}
	ev := t.logger.Warn().Str("kernel", kernelRelease()).Int("pid", t.pid)
	if errors.Is(t.pidFilterErr, probe.ErrPIDFilterByThread) {
		ev.Msg("the kernel filters uprobe_multi by thread instead of thread group (missing commit 46ba0e49b642), so only hits from the main thread of the traced process are recorded; the report may undercount, use a kernel with the fix (6.6.35, 6.9.5, 6.10 or newer) or drop --pid")
		return
	}
	ev.Err(t.pidFilterErr).Msg("could not check whether the kernel filters uprobe_multi by thread group; the report may undercount on a multithreaded target, use a kernel with commit 46ba0e49b642 (6.6.35, 6.9.5, 6.10 or newer) or drop --pid")
}

// warnNoHits warns when a userspace mode session acked no function. The
// bpftime agent attaches inside the traced process and xcover gets no error
// when it does not, so an empty session is the only sign that the process
// may have run untraced. It cannot be told apart from a program that called
// no traced function. Kernel mode has no such cause and stays silent.
func (t *UserTracer) warnNoHits() {
	if !t.userspaceBPF || utils.LenSyncMap(&t.ack) > 0 {
		return
	}
	t.logger.Warn().
		Msg("no function was hit: in userspace mode a process is traced when it starts with the bpftime agent preloaded (LD_PRELOAD=$(xcover agent extract)) while xcover is running, as the same user that runs xcover; the traced process may have run untraced, see docs/userspace-bpf.md")
}

// kernelRelease returns the running kernel release from uname, or "unknown"
// when uname fails.
func kernelRelease() string {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return "unknown"
	}
	return unix.ByteSliceToString(u.Release[:])
}

// attachProbe attaches the probe to every tracee function in uprobe_multi
// sized batches and returns the first batch failure; links created by earlier
// batches are left for CloseBPFMod to destroy.
//
// The probe receives the executable as an absolute path: the loader searches
// PATH for a name without a slash on the single uprobe path, so a bare name
// would not mean the file in the current directory. In userspace mode a path
// too long for the probe count is replaced by a short symlink to the same
// file, see shortExeLink; the tracee keeps the path as given for the report.
func (t *UserTracer) attachProbe(ctx context.Context) error {
	batchSize := bpfUprobeMultiAttachMaxOffsets

	exePath, err := filepath.Abs(t.tracee.exePath)
	if err != nil {
		return errors.Wrapf(err, "error resolving the absolute path of %s", t.tracee.exePath)
	}

	offsets, cookies := t.tracee.GetFuncProbes()

	if t.userspaceBPF && len(exePath) >= bpftimeInlinePathLen && len(offsets) > bpftimeLongPathSlots {
		if exePath, err = t.shortExeLink(exePath); err != nil {
			return err
		}
	}

	for i := 0; i < len(offsets); i += batchSize {
		end := min(i+batchSize, len(offsets))

		if err := t.probe.Attach(ctx, exePath, offsets[i:end], cookies[i:end]); err != nil {
			return errors.Wrap(err, "error attaching probe")
		}
	}

	return nil
}

// shortExeLink creates a symlink to exePath in a new private directory under
// the temporary directory and returns the link, for a binary whose path
// bpftime cannot hold once per uprobe. The bpftime agent stats the link inside
// the tracee and matches a module by device and inode (matcher in
// attach/common/src/lib.rs, id and stat_id in attach/common/src/raw.rs), so
// the uprobes fire in a process started through any path to the file, as long
// as that process can resolve the link. A tracee that cannot see the
// directory, for example one with a private /tmp, attaches no uprobe and
// xcover gets no error. removeExeLink removes the directory.
func (t *UserTracer) shortExeLink(exePath string) (string, error) {
	target, err := filepath.EvalSymlinks(exePath)
	if err != nil {
		return "", errors.Wrapf(err, "error resolving the symbolic links of %s", exePath)
	}

	// The bpftime agent resolves the link from the working directory of the
	// tracee, so a relative TMPDIR must not reach it.
	tmpDir, err := filepath.Abs(os.TempDir())
	if err != nil {
		return "", errors.Wrap(err, "error resolving the absolute path of the temporary directory")
	}

	// MkdirTemp creates the directory with mode 0700 and a random name, so
	// no other user can plant the link.
	dir, err := os.MkdirTemp(tmpDir, settings.CmdName+"-")
	if err != nil {
		return "", errors.Wrap(err, "error creating the directory of the short link to the executable")
	}
	t.exeLinkDir = dir

	link := filepath.Join(dir, exeLinkName)
	if len(link) >= bpftimeInlinePathLen {
		t.removeExeLink()
		return "", errors.Errorf("bpftime attaches at most %d uprobes to a binary whose absolute path is %d bytes or longer, and the short link %s that xcover makes to %s is %d bytes. Set TMPDIR to a shorter directory, or narrow the probe set to %d functions with --include or --exclude", bpftimeLongPathSlots, bpftimeInlinePathLen, link, exePath, len(link), bpftimeLongPathSlots)
	}
	if err := os.Symlink(target, link); err != nil {
		t.removeExeLink()
		return "", errors.Wrap(err, "error creating the short link to the executable")
	}
	t.logger.Debug().Str("link", link).Str("target", target).Msg("attaching through a short link to the executable")

	return link, nil
}

// removeExeLink removes the directory shortExeLink created, if any.
func (t *UserTracer) removeExeLink() {
	if t.exeLinkDir == "" {
		return
	}
	if err := os.RemoveAll(t.exeLinkDir); err != nil {
		t.logger.Warn().Err(err).Str("path", t.exeLinkDir).Msg("failed to remove the short link to the executable")
		return
	}
	t.exeLinkDir = ""
}

// processEvents handles events until stop is closed, then handles what the
// events channel still holds, so every event is acked before the report is
// written. A closed events channel ends it at once, since a receive from one
// never blocks. The caller closes stop after Probe.DrainEventBuf returned,
// so the channel has no sender left by then.
func (t *UserTracer) processEvents(events <-chan []byte, stop <-chan struct{}) {
	for {
		select {
		case data, ok := <-events:
			if !ok {
				return
			}
			t.handleEvent(data)
		case <-stop:
			t.drainEvents(events)
			return
		}
	}
}

// drainEvents handles events until the channel is empty. With no sender left
// an empty channel is final.
func (t *UserTracer) drainEvents(events <-chan []byte) {
	for {
		select {
		case data, ok := <-events:
			if !ok {
				return
			}
			t.handleEvent(data)
		default:
			return
		}
	}
}

// TODO: decouple handle from handler functions as argument.
func (t *UserTracer) handleEvent(data []byte) {
	atomic.AddUint64(&t.consumed, 1)

	event, err := t.decodeEvent(data)
	if err != nil {
		t.logger.Err(err).Msg("failed to read event")
		return
	}

	if t.tracee == nil {
		return
	}

	fun, ok := t.lookupFunc(event.Cookie)
	if !ok {
		return
	}
	t.ackFunc(event.Cookie, fun)
}

// decodeEvent deserializes the raw ring buffer bytes into an Event.
func (t *UserTracer) decodeEvent(data []byte) (Event, error) {
	var event Event

	buf := bytes.NewBuffer(data)
	err := binary.Read(buf, binary.LittleEndian, &event)

	return event, err
}

// lookupFunc resolves the function traced by cookie. A miss is warned about
// once per cookie instead of failing, so a single unmatched cookie neither
// stops the consumer nor floods the log; the caller must not ack it.
func (t *UserTracer) lookupFunc(ck cookie) (funcInfo, bool) {
	fun, ok := t.tracee.funcs[ck]
	if !ok {
		if _, seen := t.unknown.LoadOrStore(ck, struct{}{}); !seen {
			t.logger.Warn().Err(ErrFuncNotFoundForCookie).Uint64("cookie", uint64(ck)).Msg("failed getting function from cookie")
		}
	}

	return fun, ok
}

// ackFunc records the first observation of fun and prints its demangled name
// when verbose output is enabled. Subsequent events for the same cookie are
// no-ops.
func (t *UserTracer) ackFunc(ck cookie, fun funcInfo) {
	if _, ok := t.ack.Load(ck); !ok {
		if t.verbose && t.writer != nil {
			fmt.Fprintln(t.writer, fun.demangled)
		}
		t.ack.Store(ck, struct{}{})
	}
}

func (t *UserTracer) writeReport(reportPath string) error {
	if !t.report {
		return nil
	}

	report := t.buildReport()

	file, err := os.Create(reportPath)
	if err != nil {
		return errors.Wrap(err, "failed to create report file")
	}

	// Close before logging success: a failed close means the file on disk
	// may not hold what was written.
	werr := report.WriteReport(file)
	if cerr := file.Close(); cerr != nil {
		werr = stderrors.Join(werr, errors.Wrap(cerr, "failed to close report file"))
	}
	if werr != nil {
		return errors.Wrap(werr, "failed to write report")
	}

	t.logger.Info().Str("path", reportPath).Msg("report generated")

	return nil
}

// buildReport assembles the coverage report from the traced function set and
// the acked cookies. Lists are sorted so that identical sessions produce
// byte-identical reports apart from generated_at. Acked cookies that no
// longer resolve to a function are skipped and do not count as coverage.
// Names are the raw symbol names; a function entry carries the demangled
// name only when it differs, so Go and C reports keep their shape.
func (t *UserTracer) buildReport() *coverage.CoverageReport {
	traced := make([]string, 0, len(t.tracee.funcs))
	functions := make([]coverage.FunctionCoverage, 0, len(t.tracee.funcs))
	for ck, fn := range t.tracee.funcs {
		_, hit := t.ack.Load(ck)
		traced = append(traced, fn.name)
		fc := coverage.FunctionCoverage{Name: fn.name, Offset: fn.offset, Hit: hit}
		if fn.demangled != fn.name {
			fc.Demangled = fn.demangled
		}
		functions = append(functions, fc)
	}
	sort.Strings(traced)
	// Offsets are unique: funcs is keyed by offset, so no tie-break is needed.
	sort.Slice(functions, func(i, j int) bool { return functions[i].Offset < functions[j].Offset })

	ack := make([]string, 0, len(functions))
	t.ack.Range(func(k, v any) bool {
		if fun, ok := t.tracee.funcs[k.(cookie)]; ok {
			ack = append(ack, fun.name)
		}
		return true
	})
	sort.Strings(ack)

	covByFunc := float64(len(ack)) / float64(len(t.tracee.funcs)) * 100

	return coverage.NewCoverageReport(
		coverage.WithReportFuncsAck(ack),
		coverage.WithReportFuncsTraced(traced),
		coverage.WithReportFuncsCov(covByFunc),
		coverage.WithReportExePath(t.tracee.exePath),
		coverage.WithReportPID(t.pid),
		coverage.WithReportBuildID(t.tracee.exeBuildID()),
		coverage.WithReportKernel(kernelRelease()),
		coverage.WithReportXcoverVersion(settings.Version),
		coverage.WithReportGeneratedAt(time.Now().UTC().Format(time.RFC3339)),
		coverage.WithReportFunctions(functions),
	)
}
