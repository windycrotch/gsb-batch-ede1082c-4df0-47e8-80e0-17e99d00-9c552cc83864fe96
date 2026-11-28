package convert

import (
	"errors"
	"io"
	"math"

	"github.com/qiniu/audio"
)

// -------------------------------------------------------------------------------------

var cosTable = [65536]float64{}

func init() {
	for i := range cosTable {
		cosTable[i] = math.Cos(float64(i) * math.Pi / 2 / float64(len(cosTable)))
	}
}

func fastCos01(x float64) float64 {
	if x < 0 {
		x = -x
	}
	i := int(4 * float64(len(cosTable)) * x)
	if 4*len(cosTable) < i {
		i %= 4 * len(cosTable)
	}
	sign := 1
	switch {
	case i < len(cosTable):
	case i < len(cosTable)*2:
		i = len(cosTable)*2 - i
		sign = -1
	case i < len(cosTable)*3:
		i -= len(cosTable) * 2
		sign = -1
	default:
		i = len(cosTable)*4 - i
	}
	if i == len(cosTable) {
		return 0
	}
	return float64(sign) * cosTable[i]
}

func fastSin01(x float64) float64 {
	return fastCos01(x - 0.25)
}

func sinc01(x float64) float64 {
	if math.Abs(x) < 1e-8 {
		return 1
	}
	return fastSin01(x) / (x * 2 * math.Pi)
}

const (
	resamplingBufferSize = 4096
	maxSrcBlocks         = 4
)

// Resampling class.
type Resampling struct {
	source       io.ReadSeeker
	size         int64
	from         int
	to           int
	pos          int64
	srcPos       int64 // physical position of source; -1 if unknown
	srcBufL      map[int64][]float64
	srcBufR      map[int64][]float64
	lruSrcBlocks []int64

	frameBuf   [4]byte
	frameOff   int
	frameValid bool
}

// NewResampling func.
func NewResampling(source io.ReadSeeker, size int64, from, to int) *Resampling {
	r := &Resampling{
		source:  source,
		size:    size,
		from:    from,
		to:      to,
		srcPos:  -1,
		srcBufL: map[int64][]float64{},
		srcBufR: map[int64][]float64{},
	}
	return r
}

// Length func.
func (r *Resampling) Length() int64 {
	s := int64(float64(r.size) * float64(r.to) / float64(r.from))
	return s / 4 * 4
}

func (r *Resampling) touch(block int64) {
	for i, p := range r.lruSrcBlocks {
		if p == block {
			r.lruSrcBlocks = append(r.lruSrcBlocks[:i], r.lruSrcBlocks[i+1:]...)
			break
		}
	}
	r.lruSrcBlocks = append(r.lruSrcBlocks, block)
	for len(r.lruSrcBlocks) > maxSrcBlocks {
		p := r.lruSrcBlocks[0]
		r.lruSrcBlocks = r.lruSrcBlocks[1:]
		delete(r.srcBufL, p)
		delete(r.srcBufR, p)
	}
}

// loadBlock reads the block-th chunk of source data from an absolute offset.
// Always computing the physical offset before reading guarantees that a block
// loaded after an arbitrary Seek contains the data at that position, never a
// stale block's data.
func (r *Resampling) loadBlock(block int64) error {
	start := block * resamplingBufferSize * 4
	if r.srcPos != start {
		if _, err := r.source.Seek(start, io.SeekStart); err != nil {
			return err
		}
		r.srcPos = start
	}
	buf := make([]uint8, resamplingBufferSize*4)
	c := 0
	for c < len(buf) {
		n, err := r.source.Read(buf[c:])
		c += n
		if err != nil {
			if err == io.EOF {
				break
			}
			r.srcPos = -1
			return err
		}
		if n == 0 {
			break
		}
	}
	r.srcPos = start + int64(c)
	buf = buf[:c]
	sl := make([]float64, resamplingBufferSize)
	sr := make([]float64, resamplingBufferSize)
	for i := 0; i < len(buf)/4; i++ {
		sl[i] = float64(int16(buf[4*i])|(int16(buf[4*i+1])<<8)) / (1<<15 - 1)
		sr[i] = float64(int16(buf[4*i+2])|(int16(buf[4*i+3])<<8)) / (1<<15 - 1)
	}
	r.srcBufL[block] = sl
	r.srcBufR[block] = sr
	r.touch(block)
	return nil
}

func (r *Resampling) src(i int64) (float64, float64, error) {
	if i < 0 || r.size/4 <= int64(i) {
		return 0, 0, nil
	}
	block := i / resamplingBufferSize
	if _, ok := r.srcBufL[block]; !ok {
		if err := r.loadBlock(block); err != nil {
			return 0, 0, err
		}
	} else {
		r.touch(block)
	}
	ii := i % resamplingBufferSize
	return r.srcBufL[block][ii], r.srcBufR[block][ii], nil
}

func (r *Resampling) at(t int64) (float64, float64, error) {
	windowSize := 8.0
	tInSrc := float64(t) * float64(r.from) / float64(r.to)
	startN := int64(tInSrc - windowSize)
	if startN < 0 {
		startN = 0
	}
	if r.size/4 <= startN {
		startN = r.size/4 - 1
	}
	endN := int64(tInSrc + windowSize)
	if r.size/4 <= endN {
		endN = r.size/4 - 1
	}
	lv := 0.0
	rv := 0.0
	for n := startN; n <= endN; n++ {
		srcL, srcR, err := r.src(n)
		if err != nil {
			return 0, 0, err
		}
		d := tInSrc - float64(n)
		w := 0.5 + 0.5*fastCos01(d/(windowSize*2+1))
		s := sinc01(d/2) * w
		lv += srcL * s
		rv += srcR * s
	}
	if lv < -1 {
		lv = -1
	}
	if lv > 1 {
		lv = 1
	}
	if rv < -1 {
		rv = -1
	}
	if rv > 1 {
		rv = 1
	}
	return lv, rv, nil
}

// Read fills b with resampled data. Reads of arbitrary (including sub-frame)
// sizes are supported so that a Seek followed by a small Read returns exactly
// the bytes that a sequential read to the same position would have returned.
func (r *Resampling) Read(b []uint8) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	n := 0
	for n < len(b) {
		if r.frameValid {
			c := copy(b[n:], r.frameBuf[r.frameOff:])
			n += c
			r.frameOff += c
			r.pos += int64(c)
			if r.frameOff >= len(r.frameBuf) {
				r.frameValid = false
				r.frameOff = 0
			}
			continue
		}
		if r.pos >= r.Length() {
			if n > 0 {
				return n, nil
			}
			return 0, io.EOF
		}
		l, rr, err := r.at(r.pos / 4)
		if err != nil {
			return n, err
		}
		l16 := int16(l * (1<<15 - 1))
		r16 := int16(rr * (1<<15 - 1))
		r.frameBuf[0] = uint8(l16)
		r.frameBuf[1] = uint8(l16 >> 8)
		r.frameBuf[2] = uint8(r16)
		r.frameBuf[3] = uint8(r16 >> 8)
		r.frameOff = int(r.pos % 4)
		r.frameValid = true
	}
	return n, nil
}

// Seek func.
func (r *Resampling) Seek(offset int64, whence int) (int64, error) {
	var target int64
	switch whence {
	case io.SeekStart:
		target = offset
	case io.SeekCurrent:
		target = r.pos + offset
	case io.SeekEnd:
		target = r.Length() + offset
	default:
		return 0, errors.New("convert: invalid whence")
	}
	if target < 0 {
		target = 0
	}
	if r.Length() <= target {
		target = r.Length()
	}
	r.pos = target
	r.frameValid = false
	r.frameOff = 0
	return r.pos, nil
}

// -------------------------------------------------------------------------------------

type resampleDecoded struct {
	Resampling
	d audio.Decoded
}

// SampleRate returns the sample rate like 44100.
func (p *resampleDecoded) SampleRate() int {
	return p.to
}

// Channels returns the number of channels. One channel is mono playback.
// Two channels are stereo playback. No other values are supported.
func (p *resampleDecoded) Channels() int {
	return p.d.Channels()
}

// BytesPerSample returns the number of bytes per sample per channel.
// The usual value is 2. Only values 1 and 2 are supported.
func (p *resampleDecoded) BytesPerSample() int {
	return p.d.BytesPerSample()
}

// Resample resamples an audio.
func Resample(d audio.Decoded, sampleRate int) audio.Decoded {
	sampleRateFrom := d.SampleRate()
	if sampleRateFrom == sampleRate {
		return d
	}
	s := NewResampling(d, d.Length(), sampleRateFrom, sampleRate)
	return &resampleDecoded{*s, d}
}

// -------------------------------------------------------------------------------------
