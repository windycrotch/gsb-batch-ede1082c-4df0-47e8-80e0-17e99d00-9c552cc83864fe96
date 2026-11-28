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

type threadedProcessor struct {
	channelCount int
	processRate  int

	// bars is read by the channel workers and written by Process, so it is
	// accessed atomically.
	bars atomic.Int64

	fftBufs [][]complex128
	barBufs [][]float64

	peaks []float64
	kicks []chan bool

	// frameDone receives one token per channel that finished processing the
	// frame currently in flight. Process drains exactly channelCount tokens.
	frameDone chan struct{}

	workers sync.WaitGroup
	done    chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	mu     *sync.Mutex

	// processMu keeps at most one frame in flight, regardless of who calls
	// Process.
	processMu sync.Mutex

	// stateMu guards ctx/cancel and the started flag, which Start and Stop both
	// touch; stopped latches a stop so no further frames can be produced.
	stateMu sync.Mutex
	started bool
	stopped atomic.Bool

	// Double-buffer the audio samples so we can read on it again while the code
	// is processing it.
	inputBufs [][]input.Sample

	plans []*fft.Plan

	anlz  dsp.Analyzer
	smth  dsp.Smoother
	out   Output
	wndwr window.Function
}

func NewThreaded(cfg Config) *threadedProcessor {
	vis := &threadedProcessor{
		channelCount: cfg.ChannelCount,
		processRate:  cfg.ProcessRate,
		fftBufs:      make([][]complex128, cfg.ChannelCount),
		barBufs:      make([][]float64, cfg.ChannelCount),
		peaks:        make([]float64, cfg.ChannelCount),
		kicks:        make([]chan bool, cfg.ChannelCount),
		frameDone:    make(chan struct{}, cfg.ChannelCount),
		ctx:          context.Background(),
		inputBufs:    cfg.Buffers,
		plans:        make([]*fft.Plan, cfg.ChannelCount),
		anlz:         cfg.Analyzer,
		smth:         cfg.Smoother,
		out:          cfg.Output,
		wndwr:        cfg.Windower,
	}

	for idx := range vis.barBufs {
		vis.barBufs[idx] = make([]float64, cfg.SampleSize)
		vis.fftBufs[idx] = make([]complex128, cfg.SampleSize/2+1)
		vis.kicks[idx] = make(chan bool, 1)

		fft.InitPlan(&vis.plans[idx], vis.inputBufs[idx], vis.fftBufs[idx])
	}

	return vis
}

func (vis *threadedProcessor) channelProcessor(ch int, kick <-chan bool) {
	defer vis.workers.Done()

	buffer := vis.inputBufs[ch]
	plan := vis.plans[ch]
	barBuf := vis.barBufs[ch]
	fftBuf := vis.fftBufs[ch]

	windower := vis.wndwr
	if windower == nil {
		windower = window.Lanczos()
	}

	for {
		select {
		case <-vis.ctx.Done():
			return
		case <-kick:
		}

		// Do not start work that a concurrent stop has already invalidated.
		if vis.stopped.Load() || vis.ctx.Err() != nil {
			return
		}

		windower(buffer)
		plan.Execute()

		end := int(vis.bars.Load())
		if end > len(barBuf) {
			end = len(barBuf)
		}

		for i := 0; i < end; i++ {
			v := vis.anlz.ProcessBin(i, fftBuf)
			if vis.smth != nil {
				v = vis.smth.SmoothBin(ch, i, v)
			}

			barBuf[i] = v
		}

		// Tell Process this channel finished the frame.
		select {
		case vis.frameDone <- struct{}{}:
		case <-vis.ctx.Done():
			return
		}
	}
}

func (vis *threadedProcessor) Start(ctx context.Context, kickChan chan bool, mu *sync.Mutex) context.Context {
	newCtx, cancel := context.WithCancel(ctx)

	if mu == nil {
		mu = &sync.Mutex{}
	}

	vis.stateMu.Lock()
	if vis.started {
		// Start is only meaningful once; do not spawn more workers.
		vis.stateMu.Unlock()
		cancel()
		return newCtx
	}

	vis.ctx, vis.cancel, vis.mu = newCtx, cancel, mu

	if vis.stopped.Load() {
		// Stop was called before Start; there is nothing left to run.
		vis.started = true
		vis.stateMu.Unlock()

		return newCtx
	}

	vis.started = true
	vis.workers.Add(len(vis.kicks))

	for i, kick := range vis.kicks {
		go vis.channelProcessor(i, kick)
	}

	// The threaded processor also needs its own frame loop; otherwise nothing
	// ever calls Process and no frame is produced.
	done := make(chan struct{})
	vis.done = done
	vis.stateMu.Unlock()

	go vis.run(newCtx, kickChan, done)

	return newCtx
}

// run drives Process at the configured rate (or on every kick when no rate is
// set), mirroring the non-threaded processor.
func (vis *threadedProcessor) run(ctx context.Context, kickChan chan bool, done chan struct{}) {
	defer close(done)

	rate := vis.processRate
	if rate <= 0 {
		rate = 1
	}

	dur := time.Second / time.Duration(rate)
	ticker := time.NewTicker(dur)
	defer ticker.Stop()

	for {
		if ctx.Err() != nil || vis.stopped.Load() {
			return
		}

		vis.Process()

		select {
		case <-ctx.Done():
			return
		case <-kickChan:
		case <-ticker.C:
		}
		ticker.Reset(dur)
	}
}

// Stop halts the processor. It is safe to call more than once. Stop blocks
// until every channel goroutine and the frame loop have exited.
func (vis *threadedProcessor) Stop() {
	vis.stopped.Store(true)

	vis.stateMu.Lock()
	cancel := vis.cancel
	started := vis.started
	done := vis.done
	vis.stateMu.Unlock()

	if cancel != nil {
		cancel()
	}

	if started {
		vis.workers.Wait()
	}

	if done != nil {
		<-done
	}
}

// Process runs one draw refresh with the visualizer on the termbox screen.
func (vis *threadedProcessor) Process() {
	if vis.stopped.Load() {
		return
	}

	vis.processMu.Lock()
	defer vis.processMu.Unlock()

	if vis.stopped.Load() {
		return
	}

	if n := vis.out.Bins(vis.channelCount); n != int(vis.bars.Load()) {
		bars := vis.anlz.Recalculate(n)
		old := int(vis.bars.Load())

		if bars != old {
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

		vis.bars.Store(int64(bars))
	}

	// Hand the current frame to each channel worker. If a stop races with this,
	// abandon the frame rather than blocking forever on a worker that exited.
	sent := 0
	for _, kick := range vis.kicks {
		select {
		case kick <- true:
			sent++
		case <-vis.ctx.Done():
			return
		}
	}

	// Wait for exactly the frames we handed out.
	for sent > 0 {
		select {
		case <-vis.frameDone:
			sent--
		case <-vis.ctx.Done():
			return
		}
	}

	if vis.stopped.Load() || vis.ctx.Err() != nil {
		return
	}

	vis.out.Write(vis.barBufs, vis.channelCount)
}
