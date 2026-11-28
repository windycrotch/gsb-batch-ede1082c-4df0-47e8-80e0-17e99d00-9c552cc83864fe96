package processor

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/noriah/catnip/dsp"
	"github.com/noriah/catnip/dsp/window"
	"github.com/noriah/catnip/fft"
	"github.com/noriah/catnip/input"
)

type Output interface {
	Bins(int) int
	Write([][]float64, int) error
}

type Processor interface {
	Start(ctx context.Context, kickChan chan bool, mu *sync.Mutex) context.Context
	Stop()
	Process()
}

type Config struct {
	SampleRate   float64          // rate at which samples are read
	SampleSize   int              // number of samples per buffer
	ChannelCount int              // number of channels
	ProcessRate  int              // target framerate
	Buffers      [][]input.Sample // sample buffers
	Analyzer     dsp.Analyzer     // audio analyzer
	Output       Output           // data output
	Smoother     dsp.Smoother     // time smoother
	Windower     window.Function  // data windower
}

type processor struct {
	channelCount int
	processRate  int

	bars int

	fftBufs [][]complex128
	barBufs [][]float64

	// Double-buffer the audio samples so we can read on it again while the code
	// is processing it.
	inputBufs [][]input.Sample

	plans []*fft.Plan

	mu        *sync.Mutex
	ctx       context.Context
	ctxCancel context.CancelFunc
	done      chan struct{}

	// started guards the fields above that Start and Stop both touch, so that
	// repeated (possibly concurrent) calls behave.
	stateMu sync.Mutex
	started bool

	// processMu keeps at most one frame in flight when Process is called from
	// more than one goroutine (the frame loop plus a direct caller).
	processMu sync.Mutex

	// stopped is latched by Stop. Once set, Process refuses to begin a new
	// frame and the run loop exits, which is what guarantees that no frame is
	// produced after a stop.
	stopped atomic.Bool

	anlz  dsp.Analyzer
	out   Output
	smth  dsp.Smoother
	wndwr window.Function
}

func New(cfg Config) *processor {

	vis := &processor{
		channelCount: cfg.ChannelCount,
		processRate:  cfg.ProcessRate,
		fftBufs:      make([][]complex128, cfg.ChannelCount),
		barBufs:      make([][]float64, cfg.ChannelCount),
		inputBufs:    cfg.Buffers,
		plans:        make([]*fft.Plan, cfg.ChannelCount),
		mu:           &sync.Mutex{},
		anlz:         cfg.Analyzer,
		out:          cfg.Output,
		smth:         cfg.Smoother,
		wndwr:        cfg.Windower,
	}

	for idx := range vis.barBufs {
		vis.barBufs[idx] = make([]float64, cfg.SampleSize)
		vis.fftBufs[idx] = make([]complex128, cfg.SampleSize/2+1)

		fft.InitPlan(&vis.plans[idx], vis.inputBufs[idx], vis.fftBufs[idx])
	}

	return vis
}

func (vis *processor) Start(ctx context.Context, kickChan chan bool, mu *sync.Mutex) context.Context {
	newCtx, cancel := context.WithCancel(ctx)

	if mu == nil {
		mu = &sync.Mutex{}
	}

	vis.stateMu.Lock()
	if vis.started {
		// Start is only meaningful once; a second call must not spawn a second
		// processing goroutine.
		vis.stateMu.Unlock()
		cancel()
		return newCtx
	}

	vis.ctxCancel = cancel
	vis.ctx = newCtx
	vis.mu = mu

	if vis.stopped.Load() {
		// Stop was called before Start; there is nothing left to run.
		done := make(chan struct{})
		close(done)
		vis.done = done
		vis.started = true
		vis.stateMu.Unlock()

		return newCtx
	}

	done := make(chan struct{})
	vis.done = done
	vis.started = true
	vis.stateMu.Unlock()

	go vis.run(newCtx, kickChan, done)

	return newCtx
}

// Stop halts the processor. It is safe to call more than once and from any
// goroutine. Stop blocks until the processing goroutine has finished, so once
// it returns no further frames can be written to the output.
func (vis *processor) Stop() {
	vis.stopped.Store(true)

	vis.stateMu.Lock()
	cancel := vis.ctxCancel
	done := vis.done
	started := vis.started
	vis.stateMu.Unlock()

	if cancel != nil {
		cancel()
	}

	// Only wait for a goroutine that was actually started.
	if started && done != nil {
		<-done
	}
}

func (vis *processor) run(ctx context.Context, kickChan chan bool, done chan struct{}) {
	defer close(done)

	if vis.processRate <= 0 {
		// if we do not have a framerate set, allow at most 1 second per sampling
		vis.processRate = 1
	}

	dur := time.Second / time.Duration(vis.processRate)
	ticker := time.NewTicker(dur)
	defer ticker.Stop()

	for {
		// Never begin a new frame once the context is canceled or the processor
		// has been stopped. Without this check a cancellation that races with
		// the ticker leaks one extra frame to the output.
		if ctx.Err() != nil || vis.stopped.Load() {
			return
		}

		vis.Process()

		select {
		case <-ctx.Done():
			return
		case <-kickChan:
		case <-ticker.C:
			// default:
		}
		ticker.Reset(dur)
	}
}

// Process runs processing on sample sets and calls Write on the output once per sample set.
func (vis *processor) Process() {
	// A stopped processor must not start a new frame.
	if vis.stopped.Load() {
		return
	}

	vis.processMu.Lock()
	defer vis.processMu.Unlock()

	if vis.stopped.Load() {
		return
	}

	vis.mu.Lock()
	for idx := range vis.barBufs {
		if vis.wndwr != nil {
			vis.wndwr(vis.inputBufs[idx])
		}
		vis.plans[idx].Execute()
	}
	vis.mu.Unlock()

	if n := vis.out.Bins(vis.channelCount); n != vis.bars {
		bars := vis.anlz.Recalculate(n)

		// Values past the new bin count are leftovers from the previous
		// division. Clear them so that nothing from the old frame can be
		// mistaken for a value of this one.
		if bars != vis.bars {
			clearFrom := bars
			if clearFrom < 0 {
				clearFrom = 0
			}

			for _, buf := range vis.barBufs {
				for bIdx := clearFrom; bIdx < len(buf); bIdx++ {
					buf[bIdx] = 0
				}
			}
		}

		vis.bars = bars
	}

	for idx, fftBuf := range vis.fftBufs {
		buf := vis.barBufs[idx]

		end := vis.bars
		if end > len(buf) {
			end = len(buf)
		}

		for bIdx := 0; bIdx < end; bIdx++ {
			buf[bIdx] = vis.anlz.ProcessBin(bIdx, fftBuf)
		}
	}

	if vis.smth != nil {
		vis.smth.SmoothBuffers(vis.barBufs)
	}

	// A stop that arrived before this frame began must not write anything. A
	// frame that was already under way when the stop arrived is still written
	// whole (never a partial line) but is the last one: the run loop and any
	// later Process call return without starting another.
	if vis.stopped.Load() || vis.contextCanceled() {
		return
	}

	// The output decides how many values it wants from each buffer; the
	// processor guarantees every slot past the computed bin count is zero (see
	// the Recalculate branch above), so nothing stale can be read.
	vis.out.Write(vis.barBufs, vis.channelCount)
}

// contextCanceled reports whether the context Start was given has been
// canceled, i.e. the caller asked us to stop.
func (vis *processor) contextCanceled() bool {
	vis.stateMu.Lock()
	ctx := vis.ctx
	vis.stateMu.Unlock()

	return ctx != nil && ctx.Err() != nil
}
