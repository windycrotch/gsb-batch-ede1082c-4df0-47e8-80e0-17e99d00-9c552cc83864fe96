package catnip

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noriah/catnip/dsp"
	"github.com/noriah/catnip/dsp/window"
	"github.com/noriah/catnip/input"
	"github.com/noriah/catnip/processor"
)

// fakeBackend / fakeSession drive catnip.Run without any real audio. The
// session keeps kicking the processor until its context is canceled, which is
// exactly what a real audio backend does.
type fakeBackend struct {
	mu       sync.Mutex
	startErr error
}

func (b *fakeBackend) setStartErr(err error) {
	b.mu.Lock()
	b.startErr = err
	b.mu.Unlock()
}

func (b *fakeBackend) Init() error  { return nil }
func (b *fakeBackend) Close() error { return nil }

func (b *fakeBackend) Devices() ([]input.Device, error) {
	return []input.Device{fakeDevice{}}, nil
}

func (b *fakeBackend) DefaultDevice() (input.Device, error) { return fakeDevice{}, nil }

func (b *fakeBackend) Start(input.SessionConfig) (input.Session, error) {
	b.mu.Lock()
	err := b.startErr
	b.mu.Unlock()

	if err != nil {
		return nil, err
	}

	return fakeSession{}, nil
}

type fakeDevice struct{}

func (fakeDevice) String() string { return "fake" }

type fakeSession struct{}

func (fakeSession) Start(ctx context.Context, dst [][]input.Sample, kickChan chan bool, mu *sync.Mutex) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case kickChan <- true:
		}
	}
}

// countingOutput counts frames and records any write that lands after the test
// declared the run to be over.
type countingOutput struct {
	writes atomic.Int64
	after  atomic.Int64
	closed atomic.Bool
}

func (o *countingOutput) Bins(int) int { return 16 }

func (o *countingOutput) Write([][]float64, int) error {
	if o.closed.Load() {
		o.after.Add(1)
	}
	o.writes.Add(1)
	return nil
}

func testConfig(backend string, out processor.Output) *Config {
	return &Config{
		Backend:      backend,
		SampleRate:   44100,
		SampleSize:   256,
		ChannelCount: 2,
		ProcessRate:  1000,
		Output:       out,
		Windower:     window.Lanczos(),
		Analyzer: dsp.NewAnalyzer(dsp.AnalyzerConfig{
			SampleRate: 44100,
			SampleSize: 256,
			BinMethod:  dsp.MaxSampleValue(),
		}),
	}
}

const fakeBackendName = "catnip-test-fake"

var (
	registerFakeOnce sync.Once
	sharedFake       = &fakeBackend{}
)

func fakeBackendForTest() *fakeBackend {
	registerFakeOnce.Do(func() {
		input.RegisterBackend(fakeBackendName, sharedFake)
	})
	return sharedFake
}

// assertNoFramesAfter marks the output closed and checks that nothing was
// written afterwards.
func assertNoFramesAfter(t *testing.T, out *countingOutput) {
	t.Helper()

	out.closed.Store(true)
	settled := out.writes.Load()

	time.Sleep(50 * time.Millisecond)

	if grew := out.writes.Load() - settled; grew != 0 {
		t.Fatalf("%d frames written after Run returned", grew)
	}
	if after := out.after.Load(); after != 0 {
		t.Fatalf("%d frames written after Run returned", after)
	}
}

// A failing SetupFunc (e.g. the terminal could not be initialized) must return
// an error and must not leave the processor goroutine writing frames.
func TestRunSetupFailureStopsProcessor(t *testing.T) {
	out := &countingOutput{}
	fakeBackendForTest()

	cfg := testConfig(fakeBackendName, out)
	setupErr := errors.New("display init failed")
	cfg.SetupFunc = func() error { return setupErr }

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := Run(cfg, ctx); !errors.Is(err, setupErr) {
		t.Fatalf("Run error = %v, want %v", err, setupErr)
	}

	assertNoFramesAfter(t, out)
}

// A failing StartFunc must tear down the processor as well.
func TestRunStartFailureStopsProcessor(t *testing.T) {
	out := &countingOutput{}
	fakeBackendForTest()

	cfg := testConfig(fakeBackendName, out)
	startErr := errors.New("display start failed")
	cfg.StartFunc = func(ctx context.Context) (context.Context, error) {
		return ctx, startErr
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := Run(cfg, ctx); !errors.Is(err, startErr) {
		t.Fatalf("Run error = %v, want %v", err, startErr)
	}

	assertNoFramesAfter(t, out)
}

// A backend that refuses to start must surface a readable error and leave no
// processor running.
func TestRunBackendStartFailure(t *testing.T) {
	out := &countingOutput{}

	fake := fakeBackendForTest()
	fake.setStartErr(errors.New("no audio device"))
	defer fake.setStartErr(nil)

	cfg := testConfig(fakeBackendName, out)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err := Run(cfg, ctx)
	if err == nil || !strings.Contains(err.Error(), "failed to start the input backend") {
		t.Fatalf("Run error = %v, want backend start failure", err)
	}

	assertNoFramesAfter(t, out)
}

// The baseline: a normal run keeps producing frames, and once the context is
// canceled Run returns and frames stop.
func TestRunBaselineProducesFramesAndStops(t *testing.T) {
	out := &countingOutput{}
	fakeBackendForTest()

	cfg := testConfig(fakeBackendName, out)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)

	done := make(chan error, 1)
	go func() { done <- Run(cfg, ctx) }()

	deadline := time.Now().Add(3 * time.Second)
	for out.writes.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	if out.writes.Load() < 3 {
		cancel()
		<-done
		t.Fatalf("only %d frames before timeout", out.writes.Load())
	}

	cancel()

	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned %v after cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}

	assertNoFramesAfter(t, out)
}
