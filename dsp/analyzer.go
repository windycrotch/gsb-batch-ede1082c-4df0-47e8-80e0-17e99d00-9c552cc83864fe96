// Package dsp provides audio analysis
//
// Some notes:
//
// https://dlbeer.co.nz/articles/fftvis.html
// https://www.cg.tuwien.ac.at/courses/WissArbeiten/WS2010/processing.pdf
// https://github.com/hvianna/audioMotion-analyzer/blob/master/src/audioMotion-analyzer.js#L1053
// https://dsp.stackexchange.com/questions/6499/help-calculating-understanding-the-mfccs-mel-frequency-cepstrum-coefficients
// https://stackoverflow.com/questions/3694918/how-to-extract-frequency-associated-with-fft-values-in-python
//   - https://stackoverflow.com/a/27191172
package dsp

import "math"

type BinMethod func(int, float64, float64) float64

type AnalyzerConfig struct {
	SampleRate    float64   // audio sample rate
	SampleSize    int       // number of samples per slice
	SquashLow     bool      // squash the low end the spectrum
	SquashLowOld  bool      // squash the low end using the old method
	DontNormalize bool      // dont run math.Log on output
	BinMethod     BinMethod // method used for calculating bin value
}

type Analyzer interface {
	BinCount() int
	ProcessBin(int, []complex128) float64
	Recalculate(int) int
}

// analyzer is an audio spectrum in a buffer
type analyzer struct {
	cfg         AnalyzerConfig // the analyzer config
	bins        []bin          // bins for processing
	binCount    int            // number of bins we look at
	fftSize     int            // number of fft bins
	distributed bool           // whether bins were built for binCount
}

// Bin is a helper struct for spectrum
type bin struct {
	powVal   float64 // powpow
	eqVal    float64 // equalizer value
	floorFFT int     // floor fft index
	ceilFFT  int     // ceiling fft index
	// widthFFT int     // fft floor-ceiling index delta
}

// frequencies are the dividing frequencies
var frequencies = []float64{
	// sub sub bass
	20.0, // 0
	// sub bass
	60.0, // 1
	// bass
	250.0, // 2
	// midrange
	4000.0, // 3
	// treble
	8000.0, // 4
	// brilliance
	22050.0, // 5
	// everything else
}

// Average all the samples together.
func AverageSamples() BinMethod {
	return func(count int, current, new float64) float64 {
		return current + (new / float64(count))
	}
}

// Sum all the samples together.
func SumSamples() BinMethod {
	return func(_ int, current, new float64) float64 {
		return current + new
	}
}

// Return the maximum value of all the samples.
func MaxSampleValue() BinMethod {
	return func(_ int, current, new float64) float64 {
		if current < new {
			return new
		}
		return current
	}
}

// Return the minimum value of all the samples that is not zero.
func MinNonZeroSampleValue() BinMethod {
	return func(_ int, current, new float64) float64 {
		if current == 0.0 {
			return new
		}

		if new == 0.0 {
			return current
		}

		if current > new {
			return new
		}

		return current
	}
}

func NewAnalyzer(cfg AnalyzerConfig) Analyzer {
	return &analyzer{
		cfg:     cfg,
		bins:    make([]bin, cfg.SampleSize),
		fftSize: cfg.SampleSize/2 + 1,
	}
}

// BinCount returns the number of bins each stream has
func (az *analyzer) BinCount() int {
	return az.binCount
}

func (az *analyzer) ProcessBin(idx int, src []complex128) float64 {
	if idx < 0 || idx >= len(az.bins) || idx >= az.binCount {
		// Nothing sensible to read for a bin we never distributed.
		return 0.0
	}

	bin := az.bins[idx]

	fftFloor, fftCeil := bin.floorFFT, bin.ceilFFT

	// Clamp the bounds against both the analyzer's FFT size and the actual
	// source slice. A ceil left over from a previous (larger) division used to
	// slice past the end of src and panic.
	if fftCeil > len(src) {
		fftCeil = len(src)
	}
	if fftCeil > az.fftSize {
		fftCeil = az.fftSize
	}
	if fftFloor < 0 {
		fftFloor = 0
	}
	if fftFloor > az.fftSize {
		fftFloor = az.fftSize
	}

	if fftFloor >= fftCeil {
		// Degenerate (or stale) range: never slice backwards or panic.
		return 0.0
	}

	src = src[fftFloor:fftCeil]
	mag := 0.0
	count := len(src)
	for _, cmplx := range src {
		power := math.Hypot(real(cmplx), imag(cmplx))
		mag = az.cfg.BinMethod(count, mag, power)
	}

	if az.cfg.SquashLow {
		// squash the low low end a bit.
		if az.cfg.SquashLowOld {
			if f := az.freqToIdx(400.0, math.Floor); fftFloor < f {
				mag *= 0.65 * (float64(fftFloor+1) / float64(f))
			}
		} else {
			if f := az.freqToIdx(1000.0, math.Floor); fftFloor < f {
				val := math.Min(float64(f), float64(fftFloor+2))

				mag *= 0.55 * (math.Min(1.0, (val / float64(f))))
			}
		}
	}

	if mag < 0.0 {
		return 0.0
	}

	if !az.cfg.DontNormalize {
		mag = math.Log(mag)
	}

	if mag < 0.0 {
		return 0.0
	}

	return mag
}

// Recalculate rebuilds our frequency bins
func (az *analyzer) Recalculate(binCount int) int {
	if az.fftSize == 0 {
		az.fftSize = az.cfg.SampleSize/2 + 1
	}

	if binCount < 0 {
		binCount = 0
	}

	// A bin needs at least one fft bin to read, so cap just below fftSize.
	if binCount >= az.fftSize {
		binCount = az.fftSize - 1
	}

	if binCount == az.binCount && az.distributed {
		return binCount
	}

	az.binCount = binCount

	// Wipe every bin that is about to be (re)used before distributing, so no
	// floor/ceil from the previous division survives into the new one.
	for idx := range az.bins {
		az.bins[idx] = bin{}
	}

	// clean the binCount
	for idx := range az.bins[:binCount] {
		az.bins[idx].powVal = 0.65
		az.bins[idx].eqVal = 1.0
	}

	az.distribute(binCount)
	az.distributed = true

	bassCut := az.freqToIdx(frequencies[2], math.Floor)
	fBassCut := float64(bassCut)

	// set widths
	for idx, b := range az.bins[:binCount] {
		if b.ceilFFT >= az.fftSize {
			az.bins[idx].ceilFFT = az.fftSize - 1
		}

		// az.bins[idx].widthFFT = b.ceilFFT - b.floorFFT

		if b.ceilFFT <= bassCut {
			az.bins[idx].powVal *= math.Max(0.5, float64(b.ceilFFT)/fBassCut)
		}

	}

	return binCount
}

// distribute builds the floor/ceil FFT indices for the first bins bins.
//
// The next division point is only used as an upper bound for the last bin; it
// is deliberately not stored in az.bins so that nothing past the last real bin
// is ever written.
func (az *analyzer) distribute(bins int) {
	if bins <= 0 {
		return
	}

	if bins > len(az.bins) {
		bins = len(az.bins)
	}

	lo := frequencies[1]
	hi := math.Min(az.cfg.SampleRate/2, frequencies[4])

	loLog := math.Log10(lo)
	hiLog := math.Log10(hi)

	cF := (hiLog - loLog) / float64(bins)

	cCoef := 100.0 / float64(bins+1)

	// floorIdx returns the FFT index of the idx-th division point.
	floorIdx := func(idx int) int {
		frequency := math.Pow(10.0, float64(idx)*cF+loLog)
		return az.freqToIdx(frequency, math.Floor)
	}

	const invalidFloor = -1
	prevFloor := invalidFloor

	for idx := 0; idx < bins; idx++ {
		fftIdx := floorIdx(idx)

		if prevFloor != invalidFloor && prevFloor >= fftIdx {
			fftIdx = prevFloor + 1
			if fftIdx > az.fftSize-1 {
				// Running out of spectrum: keep the last valid index so a
				// floorFFT can never point past the FFT output.
				fftIdx = az.fftSize - 1
			}
		}

		az.bins[idx].floorFFT = fftIdx
		az.bins[idx].eqVal = math.Log2(float64(fftIdx)+14) * cCoef
		// az.bins[idx].eqVal = 1.0

		if idx > 0 {
			az.bins[idx-1].ceilFFT = fftIdx
		}

		prevFloor = fftIdx
	}

	// The topmost bin extends to the next (virtual) division point, capped at
	// the end of the spectrum.
	top := floorIdx(bins)
	if top <= prevFloor {
		top = prevFloor + 1
	}
	if top > az.fftSize {
		top = az.fftSize
	}

	az.bins[bins-1].ceilFFT = top
}

type mathFunc func(float64) float64

func (az *analyzer) freqToIdx(freq float64, round mathFunc) int {
	b := int(round(freq / (az.cfg.SampleRate / float64(az.cfg.SampleSize))))

	if b < az.fftSize {
		return b
	}

	return az.fftSize - 1
}
