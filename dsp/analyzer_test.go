package dsp

import (
	"math"
	"testing"
)

const (
	analyzerSampleRate = 44100.0
	analyzerSampleSize = 1024
)

func newTestAnalyzer() *analyzer {
	return NewAnalyzer(AnalyzerConfig{
		SampleRate: analyzerSampleRate,
		SampleSize: analyzerSampleSize,
		BinMethod:  MaxSampleValue(),
	}).(*analyzer)
}

func testFFTBuf() []complex128 {
	buf := make([]complex128, analyzerSampleSize/2+1)
	for idx := range buf {
		buf[idx] = complex(float64(idx), 0)
	}
	return buf
}

// Every computed bin must read a sane, non-empty range inside the FFT output,
// no matter which bin counts preceded the current one.
func TestRecalculateBoundsWithinFFT(t *testing.T) {
	az := newTestAnalyzer()
	fftBuf := testFFTBuf()

	for _, counts := range [][]int{
		{50},
		{50, 10},
		{10, 500},
		{500, 3},
		{3, 50},
		{1},
		{0},
		{analyzerSampleSize},
		{analyzerSampleSize * 2},
	} {
		for _, n := range counts {
			got := az.Recalculate(n)

			if got < 0 || got >= az.fftSize {
				t.Fatalf("Recalculate(%d) = %d, out of range for fftSize %d", n, got, az.fftSize)
			}

			for idx := 0; idx < got; idx++ {
				b := az.bins[idx]

				if b.floorFFT < 0 || b.floorFFT >= az.fftSize {
					t.Fatalf("counts %v: bin %d floor %d out of [0,%d)", counts, idx, b.floorFFT, az.fftSize)
				}

				if b.ceilFFT < 0 || b.ceilFFT > az.fftSize {
					t.Fatalf("counts %v: bin %d ceil %d out of [0,%d]", counts, idx, b.ceilFFT, az.fftSize)
				}

				// Must not panic and must not read a reversed range.
				if v := az.ProcessBin(idx, fftBuf); math.IsNaN(v) || math.IsInf(v, 0) {
					t.Fatalf("counts %v: bin %d produced %v", counts, idx, v)
				}
			}
		}
	}
}

// Recalculating to a smaller division after a larger one must not leave any
// old bin boundary behind for the smaller run.
func TestRecalculateNoStaleBins(t *testing.T) {
	az := newTestAnalyzer()

	az.Recalculate(200)
	az.Recalculate(8)

	if az.BinCount() != 8 {
		t.Fatalf("BinCount = %d, want 8", az.BinCount())
	}

	// Everything from index 8 up was never distributed for this division and
	// must be zeroed out.
	for idx := 8; idx < len(az.bins); idx++ {
		if b := az.bins[idx]; b.floorFFT != 0 || b.ceilFFT != 0 {
			t.Fatalf("stale bin %d survived recalculation: %+v", idx, b)
		}
	}

	for idx := 0; idx < 8; idx++ {
		b := az.bins[idx]
		if b.floorFFT >= b.ceilFFT {
			t.Fatalf("bin %d has empty range [%d,%d)", idx, b.floorFFT, b.ceilFFT)
		}
	}
}

// Bins that were never distributed must not be readable as data.
func TestProcessBinOutOfRangeIsZero(t *testing.T) {
	az := newTestAnalyzer()
	az.Recalculate(10)

	fftBuf := testFFTBuf()

	if v := az.ProcessBin(10, fftBuf); v != 0 {
		t.Fatalf("ProcessBin beyond BinCount = %v, want 0", v)
	}
	if v := az.ProcessBin(len(az.bins), fftBuf); v != 0 {
		t.Fatalf("ProcessBin beyond storage = %v, want 0", v)
	}
	if v := az.ProcessBin(-1, fftBuf); v != 0 {
		t.Fatalf("ProcessBin(-1) = %v, want 0", v)
	}
}
