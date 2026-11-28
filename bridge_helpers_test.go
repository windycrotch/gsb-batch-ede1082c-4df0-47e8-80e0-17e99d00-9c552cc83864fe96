package goff

import (
	"errors"
	"io"
	"io/ioutil"
	"sync"
	"unsafe"
)

// This file holds white-box test helpers: deterministic fake I/O objects that
// can fail on demand, and a couple of small utilities for counting video
// frames in an MP4 buffer.

var errInjected = errors.New("injected i/o failure")

// unsafePointerOf returns a pointer to the first byte of b. It is only used in
// tests to hand Go-owned buffers to the C trampolines.
func unsafePointerOf(b []byte) unsafe.Pointer {
	if len(b) == 0 {
		return nil
	}
	return unsafe.Pointer(&b[0])
}

// countingReadSeeker wraps an io.ReadSeeker and can fail on a chosen read.
type countingReadSeeker struct {
	inner io.ReadSeeker

	mu       sync.Mutex
	calls    int
	failAt   int // 1-based read call to fail on; 0 disables injection
	failWith error
	reads    int
}

func (c *countingReadSeeker) Read(p []byte) (int, error) {
	c.mu.Lock()
	c.calls++
	call := c.calls
	failAt := c.failAt
	failWith := c.failWith
	c.mu.Unlock()

	if failAt != 0 && call == failAt {
		err := failWith
		if err == nil {
			err = errInjected
		}
		return 0, err
	}

	n, err := c.inner.Read(p)
	c.mu.Lock()
	c.reads++
	c.mu.Unlock()
	return n, err
}

func (c *countingReadSeeker) Seek(offset int64, whence int) (int64, error) {
	return c.inner.Seek(offset, whence)
}

func (c *countingReadSeeker) setFailAt(n int) {
	c.mu.Lock()
	c.failAt = n
	c.mu.Unlock()
}

func (c *countingReadSeeker) readCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads
}

// failingWriteSeeker is a seekable in-memory sink that fails writes from a
// chosen call onwards.
type failingWriteSeeker struct {
	mu       sync.Mutex
	buf      []byte
	off      int64
	calls    int
	failAt   int // 1-based write call to fail on; 0 disables injection
	failWith error
	accepted int
}

func (f *failingWriteSeeker) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls++
	if f.failAt != 0 && f.calls >= f.failAt {
		err := f.failWith
		if err == nil {
			err = errInjected
		}
		return 0, err
	}
	needed := f.off + int64(len(p))
	if needed > int64(len(f.buf)) {
		grown := make([]byte, needed)
		copy(grown, f.buf)
		f.buf = grown
	}
	n := copy(f.buf[f.off:], p)
	f.off += int64(n)
	f.accepted += n
	return n, nil
}

func (f *failingWriteSeeker) Seek(offset int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch whence {
	case io.SeekStart:
		f.off = offset
	case io.SeekCurrent:
		f.off += offset
	case io.SeekEnd:
		f.off = int64(len(f.buf)) + offset
	default:
		return 0, errors.New("bad whence")
	}
	if f.off < 0 {
		f.off = 0
	}
	return f.off, nil
}

func (f *failingWriteSeeker) bytes() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]byte, len(f.buf))
	copy(out, f.buf)
	return out
}

func (f *failingWriteSeeker) written() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accepted
}

// readSeekerFromBytes is a plain in-memory ReadSeeker.
type readSeekerFromBytes struct {
	data []byte
	off  int64
}

func (r *readSeekerFromBytes) Read(p []byte) (int, error) {
	if r.off >= int64(len(r.data)) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += int64(n)
	return n, nil
}

func (r *readSeekerFromBytes) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		r.off = offset
	case io.SeekCurrent:
		r.off += offset
	case io.SeekEnd:
		r.off = int64(len(r.data)) + offset
	default:
		return 0, errors.New("bad whence")
	}
	if r.off < 0 {
		r.off = 0
	}
	return r.off, nil
}

// errAfterNReader returns its whole payload on the first read, then a single
// extra byte together with an error on subsequent reads. It exercises the
// "n > 0 and err != nil" case io.Reader explicitly allows.
type errAfterNReader struct {
	data      []byte
	failAfter int
	readOnce  bool
}

func (e *errAfterNReader) Read(p []byte) (int, error) {
	if !e.readOnce {
		e.readOnce = true
		return copy(p, e.data), nil
	}
	return 1, errInjected
}

func (e *errAfterNReader) Seek(offset int64, whence int) (int64, error) {
	return 0, nil
}

// memfileWriter is a minimal, concurrency-safe seekable sink used by the
// concurrency test (memfile itself is not goroutine-safe).
type memfileWriter struct {
	mu  sync.Mutex
	buf []byte
	off int64
}

func (m *memfileWriter) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	needed := m.off + int64(len(p))
	if needed > int64(len(m.buf)) {
		grown := make([]byte, needed)
		copy(grown, m.buf)
		m.buf = grown
	}
	n := copy(m.buf[m.off:], p)
	m.off += int64(n)
	return n, nil
}

func (m *memfileWriter) Seek(offset int64, whence int) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch whence {
	case io.SeekStart:
		m.off = offset
	case io.SeekCurrent:
		m.off += offset
	case io.SeekEnd:
		m.off = int64(len(m.buf)) + offset
	default:
		return 0, errors.New("bad whence")
	}
	if m.off < 0 {
		m.off = 0
	}
	return m.off, nil
}

func (m *memfileWriter) written() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.buf)
}

// sampleBytes loads testdata/sample.mp4 once per test process.
var (
	sampleOnce  sync.Once
	sampleData  []byte
	sampleError error
)

func loadSample() ([]byte, error) {
	sampleOnce.Do(func() {
		sampleData, sampleError = ioutil.ReadFile("testdata/sample.mp4")
	})
	return sampleData, sampleError
}

// countVideoFrames decodes the first video stream of an in-memory MP4 and
// reports how many frames it contains. It uses the same public goff API a real
// caller would, including reopening the in-memory output through NewReader.
func countVideoFrames(data []byte) (int, error) {
	bridge := NewReader(&readSeekerFromBytes{data: data}, int64(len(data)))
	defer bridge.Free()

	ctx := FormatAllocContext()
	// avformat_open_input frees the passed context when it fails and nulls its
	// own local pointer; the Go-side pointer then dangles, so it must not be
	// freed again on the error path.
	if err := ctx.OpenReader(bridge, nil, nil); err != nil {
		return 0, err
	}
	defer ctx.Free()
	if err := ctx.FindStreamInfo(nil); err != nil {
		return 0, err
	}

	streams := ctx.Streams()
	if len(streams) == 0 {
		return 0, errors.New("no streams in output")
	}
	videoStream := streams[0]

	decoder := videoStream.CodecParameters().CodecID().FindDecoder()
	if decoder == nil {
		return 0, errors.New("no decoder for output")
	}
	decoderCtx := decoder.AllocContext3()
	if decoderCtx == nil {
		return 0, errors.New("could not allocate decoder context")
	}
	defer decoderCtx.Free()
	videoStream.CodecParameters().ToContext(decoderCtx)
	if err := decoderCtx.Open2(decoder, nil); err != nil {
		return 0, err
	}

	frame := FrameAlloc()
	defer frame.Free()

	numFrames := 0
	drain := func() error {
		for {
			err := decoderCtx.ReceiveFrame(frame)
			if err != nil {
				if IsEAGAIN(err) || IsEOF(err) {
					return nil
				}
				return err
			}
			numFrames++
		}
	}

	var packet Packet
	defer packet.Unref()
	for {
		packet.Init()
		err := ctx.ReadFrame(&packet)
		if err != nil {
			if IsEOF(err) {
				break
			}
			return 0, err
		}
		if packet.StreamIndex() != videoStream.Index() {
			continue
		}
		packet.RescaleTs(videoStream.TimeBase(), decoderCtx.TimeBase())
		if err := decoderCtx.SendPacket(&packet); err != nil {
			return 0, err
		}
		if err := drain(); err != nil {
			return 0, err
		}
	}
	if err := drain(); err != nil {
		return 0, err
	}
	return numFrames, nil
}
