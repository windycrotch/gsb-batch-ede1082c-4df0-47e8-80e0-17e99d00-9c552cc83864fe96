// Copyright 2018 The ZikiChombo Authors. All rights reserved.  Use of this source
// code is governed by a license that can be found in the License file.

package wav

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"zikichombo.org/sound"
	"zikichombo.org/sound/freq"
	"zikichombo.org/sound/sample"
)

// Decoder encapsulates state for decoding and seeking
// a (pcm) wav file.
//
// A Decoder is safe for concurrent use.  Concurrent calls are
// serialized, so the observable effect is that of some sequential
// interleaving of the calls; each call sees the position established
// by all calls which completed before it.
type Decoder struct {
	mu sync.Mutex

	fmt    *Format
	dChunk *chunk

	r   ReadSeekerCloser
	buf []byte

	// bpf is the number of bytes in one frame (all channels).
	bpf int64
	// byteDepth is the number of bytes in one sample of one channel.
	byteDepth int

	// bufStart is the frame index of the first frame held in buf.
	bufStart int64
	// bufFrames is the number of complete frames held in buf.
	bufFrames int

	// pos is the frame index of the next frame to be returned by Receive.
	pos int64
	// nFrm is the total number of frames in the data chunk.
	nFrm int64

	closed bool
}

// ReadSeekerCloser is the underlying file abstraction used by a Decoder.
type ReadSeekerCloser interface {
	io.ReadSeeker
	io.Closer
}

// ErrDecoderClosed is returned by Decoder methods which would need to
// access the underlying file after the Decoder has been closed.
var ErrDecoderClosed = errors.New("wav: decoder closed")

// NewDecoder creates a decoder from a wav file (seekable, readable).
func NewDecoder(r ReadSeekerCloser) (*Decoder, error) {
	riff, fcc, e := readRiff(r)
	if e != nil {
		return nil, e
	}
	if fcc != _wave4Cc {
		return nil, errors.New("not a wave file")
	}
	fc, err := riff.findChunk(r, _fmt4Cc)
	if err != nil {
		return nil, err
	}

	f, e := ParseFormat(r, fc.length)
	if e != nil {
		return nil, e
	}
	if f.Channels() <= 0 {
		return nil, fmt.Errorf("wav: invalid number of channels: %d", f.Channels())
	}
	if f.Bytes() <= 0 {
		return nil, fmt.Errorf("wav: invalid sample codec %s", f.Codec)
	}
	dc, e := riff.findChunk(r, _dat4Cc)
	if e != nil {
		return nil, e
	}
	frameSize := f.Bytes() * f.Channels()
	if frameSize <= 0 {
		return nil, fmt.Errorf("wav: invalid frame size %d", frameSize)
	}
	nFrm := int64(dc.length) / int64(frameSize)

	bufSize := frameSize * 1024
	res := &Decoder{
		fmt:       f,
		dChunk:    dc,
		r:         r,
		buf:       make([]byte, bufSize),
		bpf:       int64(frameSize),
		byteDepth: f.Bytes(),
		bufStart:  0,
		nFrm:      nFrm,
	}
	return res, nil
}

// sound.Source methods

var _ sound.Source = (*Decoder)(nil)

func (d *Decoder) Codec() sample.Codec {
	return d.fmt.Codec
}

func (d *Decoder) SampleRate() freq.T {
	return d.fmt.SampleRate()
}

func (d *Decoder) Channels() int {
	return d.fmt.Channels()
}

// Receive implements sound.Source.
//
// The samples returned always come from the frames following the most
// recently established seek position (or the previously read frames if
// no seek has occurred).  At or past the end of the data chunk, Receive
// returns io.EOF and no samples.
func (d *Decoder) Receive(dst []float64) (int, error) {
	nC := d.Channels()
	if len(dst)%nC != 0 {
		return 0, sound.ErrChannelAlignment
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return 0, ErrDecoderClosed
	}
	nF := len(dst) / nC
	for i := 0; i < nF; i++ {
		if d.pos >= d.nFrm {
			if i == 0 {
				return 0, io.EOF
			}
			return i, nil
		}
		if d.pos < d.bufStart || d.pos >= d.bufStart+int64(d.bufFrames) {
			if err := d.fill(); err != nil {
				if i == 0 {
					if err == io.EOF {
						return 0, io.EOF
					}
					return 0, err
				}
				return i, nil
			}
		}
		off := int((d.pos - d.bufStart) * d.bpf)
		for c := 0; c < nC; c++ {
			var vs [1]float64
			start := off + c*d.byteDepth
			d.fmt.Codec.Decode(vs[:], d.buf[start:start+d.byteDepth])
			dst[c*nF+i] = vs[0]
		}
		d.pos++
	}
	return nF, nil
}

// fill reads the next block of audio into d.buf starting at frame d.pos.
// d.pos is not changed; decoding is done by Receive.
func (d *Decoder) fill() error {
	if d.pos >= d.nFrm {
		return io.EOF
	}
	off := d.dChunk.start + chunkHdrSize + d.pos*d.bpf
	if _, err := d.r.Seek(off, io.SeekStart); err != nil {
		return err
	}
	// Do not read past the end of the data chunk; trailing chunks (if
	// any) are not audio.
	want := int64(len(d.buf))
	if rem := (d.nFrm - d.pos) * d.bpf; rem < want {
		want = rem
	}
	if want <= 0 {
		return io.EOF
	}
	total := 0
	var readErr error
	for int64(total) < want {
		n, err := d.r.Read(d.buf[total:want])
		total += n
		if err != nil {
			readErr = err
			break
		}
		if n == 0 {
			break
		}
	}
	frames := total / int(d.bpf)
	if frames == 0 {
		if readErr != nil && readErr != io.EOF {
			return readErr
		}
		return io.EOF
	}
	d.bufStart = d.pos
	d.bufFrames = frames
	return nil
}

// sound.Seeker methods

// Pos returns the frame index which the next call to Receive will read.
func (d *Decoder) Pos() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pos
}

func (d *Decoder) When() time.Duration {
	return time.Duration(d.Pos()) * d.fdur()
}

func (d *Decoder) Len() int64 {
	return d.nFrm
}

func (d *Decoder) Duration() time.Duration {
	return time.Duration(d.Len()) * d.fdur()
}

// Seek positions the decoder at frame f.
//
// Seeking past the end of the data positions the decoder at the end,
// so that a subsequent Receive returns io.EOF.  Negative frame indices
// are rejected.
func (d *Decoder) Seek(f int64) error {
	if f < 0 {
		return fmt.Errorf("wav: cannot seek to negative frame %d", f)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ErrDecoderClosed
	}
	if f > d.nFrm {
		f = d.nFrm
	}
	d.pos = f
	// Invalidate any cached audio: the next Receive must read from the
	// seek destination, not from a buffer left over from before the seek.
	d.bufFrames = 0
	return nil
}

// Close releases the underlying file.  After Close, Receive and Seek
// return ErrDecoderClosed and no longer touch the underlying file.
// Close is idempotent.
func (d *Decoder) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	d.bufFrames = 0
	return d.r.Close()
}

func (d *Decoder) SeekDur(dur time.Duration) error {
	return d.Seek(int64(dur / d.fdur()))
}

func (d *Decoder) fdur() time.Duration {
	return d.SampleRate().Period()
}
