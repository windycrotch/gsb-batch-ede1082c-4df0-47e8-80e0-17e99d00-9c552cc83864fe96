// Copyright 2018 The ZikiChombo Authors. All rights reserved.  Use of this source
// code is governed by a license that can be found in the License file.

package wav

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"

	"zikichombo.org/sound"
	"zikichombo.org/sound/freq"
	"zikichombo.org/sound/sample"
)

// Encoder encapsulates state for encoding a (pcm) wav file.
//
// An Encoder is not safe for concurrent use.
type Encoder struct {
	w *os.File
	h *hdr
	f *Format
	b []byte // scratch buffer for one batch of frames
	p int    // number of bytes currently used in b
	n int64  // number of samples (not frames) encoded

	failed bool
	closed bool
	err    error
}

// NewEncoder creates a new encoder with the specified
// format to the writer/seeker w.
//
// If NewEncoder returns an error, no valid wav data can be produced
// through the returned encoder; the bytes written to w before the
// error are not a complete wav file.
func NewEncoder(f *Format, w *os.File) (*Encoder, error) {
	if f.Channels() <= 0 {
		return nil, fmt.Errorf("wav: invalid number of channels: %d", f.Channels())
	}
	if f.Bytes() <= 0 {
		return nil, fmt.Errorf("wav: invalid sample codec %s", f.Codec)
	}
	enc := &Encoder{w: w, f: f, h: &hdr{}}
	// Rewrite the file from the beginning.  This makes retrying an
	// encoding over a file left over from a previous, possibly failed,
	// attempt safe: no stale audio or headers survive.
	if _, err := w.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if err := w.Truncate(0); err != nil {
		return nil, err
	}
	if err := enc.header(); err != nil {
		enc.invalidate()
		return nil, err
	}
	enc.b = make([]byte, f.Bytes()*f.Channels()*1024)
	return enc, nil
}

// header writes the initial (zero length) wav headers.
func (e *Encoder) header() error {
	if err := e.h.Write(e.w); err != nil {
		return err
	}
	if err := e.f.Write(e.w); err != nil {
		return err
	}
	d := &chunk{fourCc: _dat4Cc}
	return d.writeHdr(e.w)
}

var _e *Encoder
var _f sound.Sink = _e

// Codec Implements sound.Sink.
func (e *Encoder) Codec() sample.Codec {
	return e.f.Codec
}

// Channels implements sound.Sink.
func (e *Encoder) Channels() int {
	return e.f.Channels()
}

func (e *Encoder) SampleRate() freq.T {
	return e.f.freq
}

func writeFull(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if n > 0 {
			b = b[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// fail records the first error encountered by the encoder and makes a
// best effort to ensure that the bytes written so far are not a
// complete looking wav file.
func (e *Encoder) fail(err error) error {
	if err == nil {
		return nil
	}
	if e.err == nil {
		e.err = err
	}
	e.failed = true
	_ = e.w.Truncate(0)
	return err
}

// invalidate makes a best effort to ensure that whatever has been
// written so far is not mistaken for a complete wav file.
func (e *Encoder) invalidate() {
	e.failed = true
	_ = e.w.Truncate(0)
}

// Put adds the sound sample s to the encoded stream, returning
// an error if there is a problem.
func (e *Encoder) put(s float64) error {
	if e.failed {
		return e.err
	}
	bd := int(e.f.Codec.Bytes())
	e.f.Codec.Encode(e.b[e.p:e.p+bd], []float64{s})
	e.n++
	e.p += bd
	if e.p == len(e.b) {
		return e.flush()
	}
	return nil
}

// flush writes the buffered samples to the underlying file.
func (e *Encoder) flush() error {
	if e.p == 0 {
		return nil
	}
	if err := writeFull(e.w, e.b[:e.p]); err != nil {
		return e.fail(err)
	}
	e.p = 0
	return nil
}

func (e *Encoder) Send(src []float64) error {
	nC := e.Channels()
	if len(src)%nC != 0 {
		return sound.ErrChannelAlignment
	}
	if e.closed {
		if e.err != nil {
			return e.err
		}
		return fmt.Errorf("wav: send on closed encoder")
	}
	nF := len(src) / nC
	// src is channel-deinterleaved (d[c*nF+f]); wav data is stored
	// frame-interleaved, so write sample by sample across channels for
	// each frame in turn.
	for f := 0; f < nF; f++ {
		for c := 0; c < nC; c++ {
			if err := e.put(src[c*nF+f]); err != nil {
				return err
			}
		}
	}
	return nil
}

// audioBytes returns the number of bytes of audio encoded so far.
func (e *Encoder) audioBytes() int64 {
	return e.n * int64(e.f.Bytes())
}

// Close closes the encoder and underlying file,
// returning an error if there is a problem.
//
// For wav files, the end of an encoding stream requires seeking and
// writing meta data in the headers.  If any step of encoding fails,
// Close leaves the file truncated to zero length, so that a partially
// written file is never mistaken for a complete wav file.
func (e *Encoder) Close() error {
	if e.closed {
		return e.err
	}
	e.closed = true
	if e.failed {
		e.invalidate()
		_ = e.w.Close()
		return e.err
	}
	if err := e.flush(); err != nil {
		e.invalidate()
		_ = e.w.Close()
		return err
	}
	audio := e.audioBytes()
	riffLen := uint32(audio) + uint32(e.f.chunkSize()) + uint32(chunkHdrSize) + 4
	var b [4]byte
	if _, err := e.w.Seek(4, io.SeekStart); err != nil {
		return e.abortOnClose(err)
	}
	binary.LittleEndian.PutUint32(b[:], riffLen)
	if err := writeFull(e.w, b[:]); err != nil {
		return e.abortOnClose(err)
	}
	dataLenOff := int64(hdrChunkSize+e.f.chunkSize()+chunkHdrSize) - 4
	if _, err := e.w.Seek(dataLenOff, io.SeekStart); err != nil {
		return e.abortOnClose(err)
	}
	binary.LittleEndian.PutUint32(b[:], uint32(audio))
	if err := writeFull(e.w, b[:]); err != nil {
		return e.abortOnClose(err)
	}
	// Drop any bytes left over from a previous, longer write to the same
	// file so that the data chunk matches the number of frames encoded.
	want := int64(hdrChunkSize+e.f.chunkSize()+chunkHdrSize) + audio
	if err := e.w.Truncate(want); err != nil {
		return e.abortOnClose(err)
	}
	if err := e.w.Close(); err != nil {
		return e.fail(err)
	}
	return nil
}

// abortOnClose invalidates the file and closes it after a late failure.
func (e *Encoder) abortOnClose(err error) error {
	e.fail(err)
	e.invalidate()
	_ = e.w.Close()
	return err
}

// abort discards the encoding, ensuring that the file does not look
// like a complete wav file, and closes the underlying file.
func (e *Encoder) abort() error {
	if e.closed {
		return e.err
	}
	e.closed = true
	e.failed = true
	_ = e.w.Truncate(0)
	_ = e.w.Close()
	if e.err != nil {
		return e.err
	}
	return nil
}
