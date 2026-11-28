package mp3

import (
	"errors"
	"io"

	"github.com/qiniu/audio"

	mp3 "github.com/hajimehoshi/go-mp3"
)

// -------------------------------------------------------------------------------------

// countingSeeker wraps the underlying source so that go-mp3 observes a logical
// position that tracks the bytes actually handed to it. Without this, the
// buffered reader used by the format sniffer makes Seek(0, io.SeekCurrent)
// report the physical (read-ahead) offset instead of the logical one, which
// corrupts go-mp3's internal frame index and every subsequent read.
type countingSeeker struct {
	src io.ReadSeeker
	pos int64
}

func (c *countingSeeker) Read(p []byte) (int, error) {
	n, err := c.src.Read(p)
	c.pos += int64(n)
	return n, err
}

func (c *countingSeeker) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		if offset == 0 {
			return c.pos, nil
		}
		offset += c.pos
		whence = io.SeekStart
	case io.SeekEnd:
		end, err := c.src.Seek(0, io.SeekEnd)
		if err != nil {
			return 0, err
		}
		c.pos = end
		if offset != 0 {
			n, err := c.src.Seek(end+offset, io.SeekStart)
			if err != nil {
				return 0, err
			}
			c.pos = n
			return n, nil
		}
		return end, nil
	case io.SeekStart:
	default:
		return c.pos, errors.New("mp3: invalid whence")
	}
	n, err := c.src.Seek(offset, io.SeekStart)
	if err != nil {
		return 0, err
	}
	c.pos = n
	return n, nil
}

// -------------------------------------------------------------------------------------

// innerDecoder is the subset of go-mp3's *mp3.Decoder the wrapper relies on.
// Keeping it an interface lets the position handling be tested without a real
// mp3 file.
type innerDecoder interface {
	Read([]byte) (int, error)
	Seek(offset int64, whence int) (int64, error)
	Length() int64
	SampleRate() int
}

type decoded struct {
	dec    innerDecoder
	pos    int64
	length int64
}

func newDecoded(dec innerDecoder) *decoded {
	return &decoded{dec: dec, length: dec.Length()}
}

// SampleRate returns the sample rate like 44100.
func (p *decoded) SampleRate() int {
	return p.dec.SampleRate()
}

// Channels returns the number of channels. One channel is mono playback.
// Two channels are stereo playback. No other values are supported.
func (p *decoded) Channels() int {
	return 2
}

// BytesPerSample returns the number of bytes per sample per channel.
// The usual value is 2. Only values 1 and 2 are supported.
func (p *decoded) BytesPerSample() int {
	return 2
}

// Length returns the total size in bytes of the decoded stream.
func (p *decoded) Length() int64 {
	return p.length
}

// Read never returns more bytes than remain before Length, even though the
// underlying decoder may still hold a buffered frame past the end.
func (p *decoded) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	if p.pos >= p.length {
		return 0, io.EOF
	}
	if rem := p.length - p.pos; int64(len(b)) > rem {
		b = b[:rem]
	}
	n, err := p.dec.Read(b)
	p.pos += int64(n)
	if p.pos >= p.length {
		// Report the final bytes without an error; the next Read returns EOF.
		return n, nil
	}
	return n, err
}

// Seek repositions the decoded stream. The returned offset is the logical byte
// position within the decoded data, clamped to [0, Length].
func (p *decoded) Seek(offset int64, whence int) (int64, error) {
	var target int64
	switch whence {
	case io.SeekStart:
		target = offset
	case io.SeekCurrent:
		target = p.pos + offset
	case io.SeekEnd:
		target = p.length + offset
	default:
		return p.pos, errors.New("mp3: invalid whence")
	}
	if target < 0 {
		target = 0
	}
	if target > p.length {
		target = p.length
	}
	if target == p.pos {
		return p.pos, nil
	}
	if target == p.length {
		// Seeking exactly to the end must not attempt to decode a frame past
		// the end (the underlying decoder would return EOF from Seek).
		p.pos = target
		return p.pos, nil
	}
	if _, err := p.dec.Seek(target, io.SeekStart); err != nil {
		return p.pos, err
	}
	p.pos = target
	return p.pos, nil
}

// Decode decodes a mp3 audio.
func Decode(r io.ReadSeeker) (audio.Decoded, error) {
	dec, err := mp3.NewDecoder(&countingSeeker{src: r})
	if err != nil {
		return nil, err
	}
	return newDecoded(dec), nil
}

// DecodeConfig is not implemented.
func DecodeConfig(r io.ReadSeeker) (cfg audio.Config, err error) {
	err = audio.ErrFormat
	return
}

func init() {
	audio.RegisterFormat("mp3", "ID3", Decode, DecodeConfig)
	audio.RegisterFormat("mp3", "\xff\xfb", Decode, DecodeConfig)
}

// -------------------------------------------------------------------------------------
