package probe

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gobpfgo/gobpfgo/bpf"
	"github.com/gobpfgo/gobpfgo/libbpf"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestIsNoisyAttachFailure(t *testing.T) {
	tests := []struct {
		name string
		msg  string
		want bool
	}{
		{
			name: "multi-uprobe attach failure",
			msg:  "libbpf: prog 'handle_user_function': failed to attach multi-uprobe: Invalid argument",
			want: true,
		},
		{
			name: "legacy uprobe event registration failure",
			msg:  "libbpf: failed to add legacy uprobe event for /bin/foo:0x1000: -2",
			want: true,
		},
		{
			name: "legacy uprobe event id lookup failure",
			msg:  "libbpf: failed to determine legacy uprobe event id for /bin/foo:0x1000: -2",
			want: true,
		},
		{
			name: "legacy uprobe perf_event_open failure",
			msg:  "libbpf: legacy uprobe perf_event_open() failed: -1",
			want: true,
		},
		{
			name: "unrelated warning is not filtered",
			msg:  "libbpf: elf: failed to open /bin/foo as ELF file: invalid data",
			want: false,
		},
		{
			name: "empty message is not filtered",
			msg:  "",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isNoisyAttachFailure(tt.msg); got != tt.want {
				t.Errorf("isNoisyAttachFailure(%q) = %v, want %v", tt.msg, got, tt.want)
			}
		})
	}
}

func TestWithFuncCount(t *testing.T) {
	p := NewProbe(WithFuncCount(50000))
	if p.funcCount != 50000 {
		t.Errorf("funcCount = %d, want 50000", p.funcCount)
	}
	if p := NewProbe(); p.funcCount != 0 {
		t.Errorf("default funcCount = %d, want 0", p.funcCount)
	}
}

// openEmbeddedModule opens the embedded BPF object without loading it. Opening
// only parses the ELF, so it needs no privileges; map attributes can still be
// changed at this stage.
func openEmbeddedModule(t *testing.T) *bpf.Object {
	t.Helper()
	data, err := probeFS.ReadFile(filepath.Join(outputPath, ProbePath))
	require.NoError(t, err)
	name := ProgName
	mod, err := bpf.OpenMem(data, &libbpf.BpfObjectOpenOpts{ObjectName: &name})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mod.Close() })
	return mod
}

// TestResizeSeenFuncs asserts the pre-load resize Init applies to seen_funcs:
// the capacity equals the traced function count exactly, and a non-positive
// count keeps the max_entries compiled into the object.
func TestResizeSeenFuncs(t *testing.T) {
	tests := []struct {
		name      string
		funcCount int
		want      func(compiled uint32) uint32
	}{
		{name: "zero keeps the object default", funcCount: 0, want: func(c uint32) uint32 { return c }},
		{name: "negative keeps the object default", funcCount: -1, want: func(c uint32) uint32 { return c }},
		{name: "exactly the function count", funcCount: 1, want: func(uint32) uint32 { return 1 }},
		{name: "above the object default", funcCount: 50000, want: func(uint32) uint32 { return 50000 }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mod := openEmbeddedModule(t)
			seenFuncs := mod.Map(seenFuncsBPFMapName)
			require.NotNil(t, seenFuncs)
			compiled := seenFuncs.MaxEntries()
			require.NotZero(t, compiled)

			require.NoError(t, resizeSeenFuncs(seenFuncs, tt.funcCount))
			require.Equal(t, tt.want(compiled), seenFuncs.MaxEntries())
		})
	}
}

// TestEmbeddedObjectHasDropsMap pins the drops counter layout Probe.Drops
// reads: a one-slot array of u64.
func TestEmbeddedObjectHasDropsMap(t *testing.T) {
	mod := openEmbeddedModule(t)
	drops := mod.Map(dropsBPFMapName)
	require.NotNil(t, drops)
	require.Equal(t, libbpf.BPF_MAP_TYPE_ARRAY, drops.Type())
	require.Equal(t, uint32(1), drops.MaxEntries())
	require.Equal(t, uint32(8), drops.ValueSize())
}

// TestEmbeddedObjectHasNoPrintk pins that the default BPF object keeps
// bpf_printk off the hot path: no helper call to BPF_FUNC_trace_printk (6) or
// BPF_FUNC_trace_vprintk (177) in the uprobe program. Only insns with
// src_reg 0 are helper calls; src_reg 1 marks a BPF-to-BPF pseudo call.
// Build with BPF_DEBUG=1 to opt in.
func TestEmbeddedObjectHasNoPrintk(t *testing.T) {
	data, err := probeFS.ReadFile(filepath.Join(outputPath, ProbePath))
	require.NoError(t, err)

	f, err := elf.NewFile(bytes.NewReader(data))
	require.NoError(t, err)
	defer f.Close()

	sec := f.Section("uprobe/" + ProgName)
	require.NotNil(t, sec, "program section not found")
	code, err := sec.Data()
	require.NoError(t, err)

	const bpfCall, tracePrintk, traceVprintk = 0x85, 6, 177
	for i := 0; i+8 <= len(code); i += 8 {
		if code[i] != bpfCall || code[i+1]>>4 != 0 {
			continue
		}
		switch helper := binary.LittleEndian.Uint32(code[i+4 : i+8]); helper {
		case tracePrintk, traceVprintk:
			t.Fatalf("default BPF object calls printk helper %d at insn %d", helper, i/8)
		}
	}
}

func TestNewProbePID(t *testing.T) {
	require.Equal(t, -1, NewProbe().pid, "default must trace every process")
	require.Equal(t, 1234, NewProbe(WithPID(1234)).pid)
}

func TestWithRingBufSize(t *testing.T) {
	require.Equal(t, uint32(1<<20), NewProbe(WithRingBufSize(1<<20)).RingBufSize())
	require.Equal(t, uint32(0), NewProbe().RingBufSize(), "default must keep the compiled size")
}

// TestValidateRingBufSize pins the rule the parent enforces before the daemon
// forks: the kernel rejects a ring buffer that is not a power-of-two multiple
// of the page size with EINVAL, and libbpf would otherwise round the value up
// silently. Every refusal names the rule.
func TestValidateRingBufSize(t *testing.T) {
	pageSize := os.Getpagesize()
	rule := fmt.Sprintf("must be a power of two, a multiple of the %d byte page size, greater than zero and at most %d", pageSize, uint64(1)<<31)
	tests := []struct {
		name    string
		size    uint64
		wantErr bool
	}{
		{name: "zero is refused", size: 0, wantErr: true},
		{name: "not a power of two is refused", size: 102400, wantErr: true},
		{name: "below the page size is refused", size: 2048, wantErr: true},
		{name: "one page is accepted", size: uint64(pageSize)},
		{name: "the 2 GiB bound is accepted", size: 1 << 31},
		{name: "above the bound is refused", size: 1 << 32, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRingBufSize(tt.size)
			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, fmt.Sprintf("invalid ring buffer size %d: %s", tt.size, rule))
		})
	}
}

// TestResizeEventsRingBuf asserts the pre-load resize Init applies to the
// events ring buffer: zero keeps the max_entries compiled into the object and
// a valid size replaces it unchanged.
func TestResizeEventsRingBuf(t *testing.T) {
	tests := []struct {
		name string
		size uint32
		want func(compiled uint32) uint32
	}{
		{name: "zero keeps the object default", size: 0, want: func(c uint32) uint32 { return c }},
		{name: "a valid size replaces the default", size: 1 << 20, want: func(uint32) uint32 { return 1 << 20 }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mod := openEmbeddedModule(t)
			events := mod.Map(evtRingBufBPFMapName)
			require.NotNil(t, events)
			compiled := events.MaxEntries()
			require.NotZero(t, compiled)

			require.NoError(t, resizeEventsRingBuf(events, tt.size))
			require.Equal(t, tt.want(compiled), events.MaxEntries())
		})
	}
}

// TestEmbeddedObjectRingBufDefault pins the events map the object ships with:
// a 16 MiB BPF ring buffer, which the default --ringbuf-size mirrors.
func TestEmbeddedObjectRingBufDefault(t *testing.T) {
	mod := openEmbeddedModule(t)
	events := mod.Map(evtRingBufBPFMapName)
	require.NotNil(t, events)
	require.Equal(t, libbpf.BPF_MAP_TYPE_RINGBUF, events.Type())
	require.Equal(t, uint32(1<<24), events.MaxEntries())
}

// TestLoadError pins the load failure text: the size the kernel was asked to
// allocate is always named, the --ringbuf-size hint follows ENOMEM only, and
// the errno stays reachable through errors.Is. The cause is the *libbpf.Error
// that (*bpf.Object).Load returns, which unwraps to its errno.
func TestLoadError(t *testing.T) {
	const prefix = "failed to load bpf module handle_user_function with a 16777216 byte events ring buffer: "
	const hint = "; lower --ringbuf-size"

	tests := []struct {
		name     string
		errno    unix.Errno
		wantHint bool
	}{
		{name: "ENOMEM names the size and hints at the flag", errno: unix.ENOMEM, wantHint: true},
		{name: "EPERM names the size without the hint", errno: unix.EPERM},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cause := &libbpf.Error{Op: "bpf_object__load", Errno: tt.errno}
			err := loadError(ProgName, 1<<24, cause)
			require.True(t, strings.HasPrefix(err.Error(), prefix), err.Error())
			require.Equal(t, tt.wantHint, strings.HasSuffix(err.Error(), hint), err.Error())
			require.Equal(t, tt.wantHint, errors.Is(err, unix.ENOMEM))
			require.ErrorIs(t, err, tt.errno)
		})
	}
}

// fakeEvtBuf is a ring buffer whose Poll returns scripted results. onPoll
// runs on every call with the number of calls made so far.
type fakeEvtBuf struct {
	polls  int
	result func(poll int) (int, error)
	onPoll func(poll int)

	consumes      int
	consumeErr    error
	consumeResult func(consume int) int
}

func (f *fakeEvtBuf) Poll(int) (int, error) {
	f.polls++
	if f.onPoll != nil {
		f.onPoll(f.polls)
	}
	if f.result == nil {
		return 0, nil
	}
	return f.result(f.polls)
}

// Consume counts its calls and returns consumeErr, with the record count
// consumeResult scripts for that call, if set.
func (f *fakeEvtBuf) Consume() (int, error) {
	f.consumes++
	if f.consumeResult == nil {
		return 0, f.consumeErr
	}
	return f.consumeResult(f.consumes), f.consumeErr
}

// newEvtBufProbe returns a probe whose poll loop the tests drive with a
// fakeEvtBuf. EvtBuf stays nil, which CloseEventBuf accepts.
func newEvtBufProbe(t *testing.T, opts ...Option) *Probe {
	t.Helper()
	p := NewProbe(opts...)
	p.evtBufStop = make(chan struct{})
	return p
}

// TestPollEventBufPause pins when the poll loop pauses: only in userspace
// mode, and only after a poll that returned records.
func TestPollEventBufPause(t *testing.T) {
	records := func(int) (int, error) { return 1, nil }

	t.Run("kernel mode never pauses", func(t *testing.T) {
		// Paused, these polls would take over a second; unpaused they take
		// microseconds, so the bound is loose.
		const polls = 1000
		p := newEvtBufProbe(t)
		rb := &fakeEvtBuf{result: records, onPoll: func(poll int) {
			if poll == polls {
				close(p.evtBufStop)
			}
		}}

		start := time.Now()
		require.NoError(t, p.pollEventBuf(rb))
		require.Less(t, time.Since(start), polls*evtRingBufPollPause/2)
		require.Equal(t, polls, rb.polls)
	})

	t.Run("userspace mode pauses after a poll that returned records", func(t *testing.T) {
		const polls = 20
		p := newEvtBufProbe(t, WithUserspaceBPF())
		rb := &fakeEvtBuf{result: records, onPoll: func(poll int) {
			if poll == polls {
				close(p.evtBufStop)
			}
		}}

		start := time.Now()
		require.NoError(t, p.pollEventBuf(rb))
		// The last poll's pause ends on stop, so only the ones before count.
		require.GreaterOrEqual(t, time.Since(start), (polls-1)*evtRingBufPollPause)
		require.Equal(t, polls, rb.polls)
	})

	t.Run("userspace mode does not pause after an empty poll", func(t *testing.T) {
		// Paused, these polls would take over a second.
		const polls = 1000
		p := newEvtBufProbe(t, WithUserspaceBPF())
		rb := &fakeEvtBuf{onPoll: func(poll int) {
			if poll == polls {
				close(p.evtBufStop)
			}
		}}

		start := time.Now()
		require.NoError(t, p.pollEventBuf(rb))
		require.Less(t, time.Since(start), polls*evtRingBufPollPause/2)
		require.Equal(t, polls, rb.polls)
	})
}

// TestPollEventBufStop checks that CloseEventBuf ends the poll loop from the
// userspace mode pause, and that the ECANCELED a callback returns once
// stopped is a clean stop.
func TestPollEventBufStop(t *testing.T) {
	t.Run("close during the userspace pause", func(t *testing.T) {
		p := newEvtBufProbe(t, WithUserspaceBPF())
		polled := make(chan struct{})
		var once sync.Once
		rb := &fakeEvtBuf{
			result: func(int) (int, error) { return 1, nil },
			onPoll: func(int) { once.Do(func() { close(polled) }) },
		}

		done := make(chan error, 1)
		go func() { done <- p.pollEventBuf(rb) }()
		<-polled
		p.CloseEventBuf()

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("poll loop did not return after CloseEventBuf")
		}
	})

	t.Run("callback cancelled by stop", func(t *testing.T) {
		for _, opts := range [][]Option{nil, {WithUserspaceBPF()}} {
			p := newEvtBufProbe(t, opts...)
			rb := &fakeEvtBuf{result: func(int) (int, error) {
				close(p.evtBufStop)
				return 0, &libbpf.Error{Op: "ring_buffer__poll", Errno: unix.ECANCELED}
			}}

			require.NoError(t, p.pollEventBuf(rb))
			require.Equal(t, 1, rb.polls)
		}
	})
}

// TestPollEventBufError checks that a poll interrupted by a signal is retried
// and that any other poll error is returned.
func TestPollEventBufError(t *testing.T) {
	for _, opts := range [][]Option{nil, {WithUserspaceBPF()}} {
		p := newEvtBufProbe(t, opts...)
		rb := &fakeEvtBuf{result: func(poll int) (int, error) {
			if poll < 3 {
				return 0, &libbpf.Error{Op: "ring_buffer__poll", Errno: unix.EINTR}
			}
			return 0, &libbpf.Error{Op: "ring_buffer__poll", Errno: unix.EINVAL}
		}}

		err := p.pollEventBuf(rb)
		require.ErrorIs(t, err, unix.EINVAL)
		require.ErrorContains(t, err, "error polling ring buffer events")
		require.Equal(t, 3, rb.polls)
	}
}

// TestDrainEventBuf checks that the final drain waits for a running poll,
// consumes the ring, once in kernel mode, and ends the poll loop without
// closing evtBufStop, which would cancel the callbacks delivering the
// consumed records.
func TestDrainEventBuf(t *testing.T) {
	for _, userspace := range []bool{false, true} {
		var opts []Option
		if userspace {
			opts = append(opts, WithUserspaceBPF())
		}
		p := newEvtBufProbe(t, opts...)
		polling := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		rb := &fakeEvtBuf{
			result: func(int) (int, error) { return 1, nil },
			onPoll: func(int) {
				once.Do(func() {
					close(polling)
					<-release
				})
			},
		}

		pollDone := make(chan error, 1)
		go func() { pollDone <- p.pollEventBuf(rb) }()
		<-polling

		drainDone := make(chan error, 1)
		go func() { drainDone <- p.drainEventBuf(rb) }()
		require.Eventually(t, p.evtBufDrained.Load, 5*time.Second, time.Millisecond)
		select {
		case <-drainDone:
			t.Fatal("drain consumed while a poll was running")
		default:
		}
		close(release)

		for _, done := range []chan error{drainDone, pollDone} {
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("drain or poll loop did not return")
			}
		}
		if userspace {
			require.Greater(t, rb.consumes, 1)
		} else {
			require.Equal(t, 1, rb.consumes)
		}
		require.Equal(t, 1, rb.polls, "no poll may start once the drain was requested")
		select {
		case <-p.evtBufStop:
			t.Fatal("drain must leave evtBufStop open")
		default:
		}
	}

	// Under bpftime a record reserved but not yet submitted makes Consume
	// return (0, nil) while committed records sit behind it.
	t.Run("userspace mode consumes past a busy record", func(t *testing.T) {
		const busy, late = 3, 6
		p := newEvtBufProbe(t, WithUserspaceBPF())
		var lastRecord time.Time
		rb := &fakeEvtBuf{consumeResult: func(consume int) int {
			if consume != busy+1 && consume != late {
				return 0
			}
			lastRecord = time.Now()
			return 2
		}}

		require.NoError(t, p.drainEventBuf(rb))
		require.Greater(t, rb.consumes, late)
		require.GreaterOrEqual(t, time.Since(lastRecord), evtRingBufDrainQuietPeriod)
	})

	// A poll that outlasts the quiet period leaves the drain one Consume: had
	// the clock started after the lock, the drain would wait the period again.
	t.Run("userspace mode counts the wait for a running poll as quiet", func(t *testing.T) {
		p := newEvtBufProbe(t, WithUserspaceBPF())
		polling := make(chan struct{})
		release := make(chan struct{})
		rb := &fakeEvtBuf{onPoll: func(int) {
			close(polling)
			<-release
		}}

		pollDone := make(chan error, 1)
		go func() { pollDone <- p.pollEventBuf(rb) }()
		<-polling

		drainDone := make(chan error, 1)
		go func() { drainDone <- p.drainEventBuf(rb) }()
		require.Eventually(t, p.evtBufDrained.Load, 5*time.Second, time.Millisecond)
		time.Sleep(evtRingBufDrainQuietPeriod)
		close(release)

		require.NoError(t, <-drainDone)
		require.NoError(t, <-pollDone)
		require.Equal(t, 1, rb.consumes)
	})

	// A running poll that delivers records earns no quiet credit: one
	// Consume would stop at a record reserved but not yet submitted.
	t.Run("userspace mode restarts the quiet period after a running poll with records", func(t *testing.T) {
		p := newEvtBufProbe(t, WithUserspaceBPF())
		polling := make(chan struct{})
		release := make(chan struct{})
		var polled time.Time
		rb := &fakeEvtBuf{
			result: func(int) (int, error) {
				polled = time.Now()
				return 1, nil
			},
			onPoll: func(int) {
				close(polling)
				<-release
			},
		}

		pollDone := make(chan error, 1)
		go func() { pollDone <- p.pollEventBuf(rb) }()
		<-polling

		drainDone := make(chan error, 1)
		go func() { drainDone <- p.drainEventBuf(rb) }()
		require.Eventually(t, p.evtBufDrained.Load, 5*time.Second, time.Millisecond)
		time.Sleep(evtRingBufDrainQuietPeriod)
		close(release)

		require.NoError(t, <-drainDone)
		require.NoError(t, <-pollDone)
		require.Greater(t, rb.consumes, 1)
		require.GreaterOrEqual(t, time.Since(polled), evtRingBufDrainQuietPeriod)
	})

	t.Run("kernel mode consumes once", func(t *testing.T) {
		p := newEvtBufProbe(t)
		rb := &fakeEvtBuf{consumeResult: func(int) int { return 0 }}

		require.NoError(t, p.drainEventBuf(rb))
		require.Equal(t, 1, rb.consumes)
	})

	t.Run("consume error", func(t *testing.T) {
		p := newEvtBufProbe(t)
		rb := &fakeEvtBuf{consumeErr: &libbpf.Error{Op: "ring_buffer__consume", Errno: unix.EINVAL}}

		err := p.drainEventBuf(rb)
		require.ErrorIs(t, err, unix.EINVAL)
		require.ErrorContains(t, err, "error consuming ring buffer events")
	})
}
