package processor

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noriah/catnip/dsp"
	"github.com/noriah/catnip/input"
)

const (
	stopTestSampleSize = 64
	stopTestChannels   = 2
	stopTestSampleRate = 44100.0
)

// countingOutput records every Write call and the shape of what it received.
type countingOutput struct {
	writes   atomic.Int64
	binCalls atomic.Int64
	bins     atomic.Int64
	lastLen  atomic.Int64
	lastBins atomic.Int64
}

func newCountingOutput(bins int) *countingOutput {
	out := &countingOutput{}
	out.bins.Store(int64(bins))
	return out
}

func (o *countingOutput) Bins(int) int {
	o.binCalls.Add(1)
	return int(o.bins.Load())
}

func (o *countingOutput) Write(bufs [][]float64, channels int) error {
	o.writes.Add(1)
	o.binCalls.Add(0)

	if len(bufs) > 0 {
		o.lastLen.Store(int64(len(bufs[0])))
	}
	o.lastBins.Store(int64(channels))
	return nil
}

func newTestProcessor(t *testing.T, out Output) *processor {
	t.Helper()

	cfg := Config{
		SampleRate:   stopTestSampleRate,
		SampleSize:   stopTestSampleSize,
		ChannelCount: stopTestChannels,
		ProcessRate:  1000,
		Buffers:      input.MakeBuffers(stopTestChannels, stopTestSampleSize),
		Output:       out,
		Analyzer: dsp.NewAnalyzer(dsp.AnalyzerConfig{
			SampleRate: stopTestSampleRate,
			SampleSize: stopTestSampleSize,
			BinMethod:  dsp.MaxSampleValue(),
		}),
	}

	return New(cfg)
}

// After Stop returns, no further frames may reach the output.
func TestProcessorStopStopsFrames(t *testing.T) {
	out := newCountingOutput(32)
	vis := newTestProcessor(t, out)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	kick := make(chan bool, 1)
	mu := &sync.Mutex{}

	vis.Start(ctx, kick, mu)

	// Let a few frames through.
	for i := 0; i < 5; i++ {
		select {
		case kick <- true:
		case <-time.After(time.Second):
			t.Fatal("processor did not consume a kick")
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for out.writes.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	vis.Stop()

	// Anything after this point would be a frame produced after stopping.
	before := out.writes.Load()

	// Poke the channel to make sure a queued kick cannot produce a frame.
	for i := 0; i < 10; i++ {
		select {
		case kick <- true:
		default:
		}

		vis.Process()
	}
	time.Sleep(20 * time.Millisecond)

	if after := out.writes.Load(); after != before {
		t.Fatalf("writes after Stop: before=%d after=%d", before, after)
	}
}

// Calling Stop repeatedly (including concurrently) must be harmless.
func TestProcessorStopIdempotent(t *testing.T) {
	out := newCountingOutput(16)
	vis := newTestProcessor(t, out)

	ctx := context.Background()
	kick := make(chan bool, 1)

	vis.Start(ctx, kick, &sync.Mutex{})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			vis.Stop()
		}()
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("concurrent Stop calls deadlocked")
	}

	vis.Stop()
	vis.Process()
}

// Process called before Start (and without a mutex) must not panic.
func TestProcessorProcessBeforeStart(t *testing.T) {
	out := newCountingOutput(8)
	vis := newTestProcessor(t, out)

	vis.Process()

	if out.writes.Load() != 1 {
		t.Fatalf("writes = %d, want 1", out.writes.Load())
	}
}

// Stress cancellation racing with frames: the number of writes must never grow
// once the processing goroutine has been observed to exit.
func TestProcessorStopRace(t *testing.T) {
	for run := 0; run < 25; run++ {
		out := newCountingOutput(24)
		vis := newTestProcessor(t, out)

		ctx := context.Background()
		kick := make(chan bool, 1)

		vis.Start(ctx, kick, &sync.Mutex{})

		for i := 0; i < 3; i++ {
			select {
			case kick <- true:
			default:
			}
		}

		// Stop while the loop is hot.
		time.Sleep(time.Duration(run%3) * time.Millisecond)
		vis.Stop()

		settled := out.writes.Load()
		for i := 0; i < 50; i++ {
			select {
			case kick <- true:
			default:
			}
			time.Sleep(time.Millisecond)
		}

		if after := out.writes.Load(); after != settled {
			t.Fatalf("run %d: writes grew after Stop: %d -> %d", run, settled, after)
		}
	}
}

// When the output asks for a different bin count mid-run, frames must keep
// being produced and the analyzer must be recalculated without panicking.
func TestProcessorBinCountChangeKeepsFraming(t *testing.T) {
	out := newCountingOutput(12)
	vis := newTestProcessor(t, out)

	vis.Process()

	if got := out.writes.Load(); got != 1 {
		t.Fatalf("first frame count = %d, want 1", got)
	}

	out.bins.Store(3)
	vis.Process()

	if got := out.writes.Load(); got != 2 {
		t.Fatalf("after shrinking, frame count = %d, want 2", got)
	}

	// Larger than the FFT can serve: the analyzer clamps, and we still get a
	// complete frame instead of a panic.
	out.bins.Store(stopTestSampleSize * 4)
	vis.Process()

	if got := out.writes.Load(); got != 3 {
		t.Fatalf("after growing past fft size, frame count = %d, want 3", got)
	}
}

// The threaded processor has its own lifecycle; a stop must drain its workers
// and never leave Process blocked on a kick queue.
func TestThreadedProcessorStop(t *testing.T) {
	out := newCountingOutput(16)

	cfg := Config{
		SampleRate:   stopTestSampleRate,
		SampleSize:   stopTestSampleSize,
		ChannelCount: stopTestChannels,
		ProcessRate:  1000,
		Buffers:      input.MakeBuffers(stopTestChannels, stopTestSampleSize),
		Output:       out,
		Smoother: dsp.NewSmoother(dsp.SmootherConfig{
			SampleSize:      stopTestSampleSize,
			SampleRate:      stopTestSampleRate,
			ChannelCount:    stopTestChannels,
			SmoothingFactor: 0.5,
		}),
		Analyzer: dsp.NewAnalyzer(dsp.AnalyzerConfig{
			SampleRate: stopTestSampleRate,
			SampleSize: stopTestSampleSize,
			BinMethod:  dsp.MaxSampleValue(),
		}),
	}

	vis := NewThreaded(cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The threaded processor has its own frame loop; drive a couple of frames
	// explicitly as well so we do not depend on ticker timing.
	vis.Start(ctx, make(chan bool, 1), &sync.Mutex{})

	for i := 0; i < 3; i++ {
		vis.Process()
	}

	if out.writes.Load() == 0 {
		t.Fatal("threaded processor produced no frames")
	}

	done := make(chan struct{})
	go func() {
		vis.Stop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("threaded Stop hung")
	}

	// Nothing may be written once Stop has returned.
	settled := out.writes.Load()

	// A Process that starts after Stop must not block on the workers or write.
	processDone := make(chan struct{})
	go func() {
		vis.Process()
		close(processDone)
	}()

	select {
	case <-processDone:
	case <-time.After(3 * time.Second):
		t.Fatal("threaded Process hung after Stop")
	}

	time.Sleep(20 * time.Millisecond)

	if after := out.writes.Load(); after != settled {
		t.Fatalf("threaded writes after Stop changed: %d -> %d", settled, after)
	}
}
