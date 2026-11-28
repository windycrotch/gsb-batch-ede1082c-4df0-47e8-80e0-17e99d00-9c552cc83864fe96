package main

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/noriah/catnip/dsp"
	"github.com/noriah/catnip/processor"
	"github.com/noriah/catnip/util"
)

// Constants
const (
	// ScalingWindow in seconds
	ScalingWindow = 1.5
	// PeakThreshold is the threshold to not draw if the peak is less.
	PeakThreshold = 0.001
)

// RawOutput handles printing our raw data.
type RawOutput struct {
	Smoother     dsp.Smoother
	trackZero    int
	binCount     int
	invertDraw   bool
	mirrorOutput bool
	window       *util.MovingWindow

	// writeMu serializes Write calls and guards the per-frame state below, so
	// two writers can never interleave their output on stdout.
	writeMu sync.Mutex
}

var _ processor.Output = &RawOutput{}

func NewRawOutput() *RawOutput {
	return &RawOutput{
		binCount: 50,
	}
}

// Init initializes the display.
// Should be called before any other display method.
func (d *RawOutput) Init(sampleRate float64, sampleSize int) error {
	// make a large buffer as this could be as big as the screen width/height.

	windowSize := ((int(ScalingWindow * sampleRate)) / sampleSize) * 2
	d.window = util.NewMovingWindow(windowSize)

	return nil
}

// Close will stop display and clean up the terminal.
func (d *RawOutput) Close() error {
	return nil
}

func (d *RawOutput) SetBinCount(count int) {
	d.binCount = count
}

func (d *RawOutput) SetMirrorOutput(mirror bool) {
	d.mirrorOutput = mirror
}

func (d *RawOutput) SetInvertDraw(invert bool) {
	d.invertDraw = invert
}

// Start display is bad.
func (d *RawOutput) Start(ctx context.Context) context.Context {
	return ctx
}

// Stop display not work.
func (d *RawOutput) Stop() error {
	return nil
}

// Write takes data and draws one complete line per frame.
//
// The whole frame is formatted into a single buffer and emitted with one
// write, so an interrupt that lands while a frame is being printed can only
// happen before the line or after it — never in the middle of it.
func (d *RawOutput) Write(buffers [][]float64, channels int) error {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()

	// Init is expected first, but a nil window should never take the process
	// down or silently drop a frame; fall back to a tiny scaling window.
	if d.window == nil {
		d.window = util.NewMovingWindow(1)
	}

	// Never trust the caller's channel count over what we actually hold.
	if channels > len(buffers) {
		channels = len(buffers)
	}
	if channels < 0 {
		channels = 0
	}

	bins := d.Bins(channels)

	// The analyzer may not have produced the requested number of bins (for
	// example when the output was reconfigured). Never read past what each
	// channel actually holds; clamp once so every channel prints the same
	// number of values.
	for i := 0; i < channels; i++ {
		if len(buffers[i]) < bins {
			bins = len(buffers[i])
		}
	}

	peak := 0.0

	for i := 0; i < channels; i++ {
		for _, val := range buffers[i][:bins] {
			if val > peak {
				peak = val
			}
		}
	}

	scale := 1.0

	if peak >= PeakThreshold {
		d.trackZero = 0

		// do some scaling if we are above the PeakThreshold
		d.window.Update(peak)

	} else {
		if d.trackZero++; d.trackZero == 5 {
			d.window.Recalculate()
		}
	}

	vMean, vSD := d.window.Stats()

	if t := vMean + (2.0 * vSD); t > 1.0 {
		scale = t
	}

	scale = 100.0 / scale

	var line strings.Builder
	line.Grow(channels*bins*8 + 1)

	for xSet := 0; xSet < channels; xSet++ {
		chBins := buffers[xSet]

		for xBar := 0; xBar < bins; xBar++ {

			xBin := xBar

			if d.mirrorOutput {
				xBin = (xBar * (1 - xSet)) + (((bins - 1) - xBar) * xSet)
			}

			if d.invertDraw {
				xBin = bins - 1 - xBin
			}

			fmt.Fprintf(&line, "%6.3f ", chBins[xBin]*scale)
		}
	}

	fmt.Println(line.String())

	return nil
}

// Bins returns the number of bars we will draw.
func (d *RawOutput) Bins(chCount int) int {
	return d.binCount
}
