package wav

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"
)

// makeWAV builds a self-contained 16-bit stereo PCM wav in memory. No real
// audio file or sound card is involved, so the tests run fully offline.
//
// If tail is non-empty it is appended after the data chunk. This mimics wav
// files that carry extra chunks after the audio data and is what the
// "seek past the end must still be EOF" tests rely on.
func makeWAV(frames int, tail []byte) []byte {
	const (
		channels      = 2
		bitsPerSample = 16
		bytesPerFrame = channels * bitsPerSample / 8
	)
	dataSize := frames * bytesPerFrame

	var b bytes.Buffer
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, uint32(4+(8+16)+(8+dataSize)+len(tail)))
	b.WriteString("WAVE")

	b.WriteString("fmt ")
	binary.Write(&b, binary.LittleEndian, uint32(16))
	binary.Write(&b, binary.LittleEndian, uint16(1)) // PCM
	binary.Write(&b, binary.LittleEndian, uint16(channels))
	binary.Write(&b, binary.LittleEndian, uint32(44100))
	binary.Write(&b, binary.LittleEndian, uint32(44100*bytesPerFrame))
	binary.Write(&b, binary.LittleEndian, uint16(bytesPerFrame))
	binary.Write(&b, binary.LittleEndian, uint16(bitsPerSample))

	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, uint32(dataSize))
	for i := 0; i < frames; i++ {
		binary.Write(&b, binary.LittleEndian, int16((i*37)%60000-30000))
		binary.Write(&b, binary.LittleEndian, int16((i*91)%60000-30000))
	}
	b.Write(tail)
	return b.Bytes()
}

// payload returns the raw PCM bytes of a wav produced by makeWAV.
func payload(frames int) []byte {
	raw := makeWAV(frames, nil)
	dataSize := frames * 4
	// header is 44 bytes for the layout above
	return raw[44 : 44+dataSize]
}

func mustDecode(t *testing.T, raw []byte) *stream {
	t.Helper()
	d, err := Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	return d.(*stream)
}

func TestSequentialRead(t *testing.T) {
	frames := 1000
	raw := makeWAV(frames, nil)
	d := mustDecode(t, raw)

	if got, want := d.Length(), int64(frames*4); got != want {
		t.Fatalf("Length() = %d, want %d", got, want)
	}
	got, err := io.ReadAll(d)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	want := payload(frames)
	if !bytes.Equal(got, want) {
		t.Fatalf("sequential read mismatch: got %d bytes, want %d", len(got), len(want))
	}
}

func TestSeekMiddleThenRead(t *testing.T) {
	frames := 1000
	d := mustDecode(t, makeWAV(frames, nil))
	want := payload(frames)

	for _, off := range []int64{0, 4, 100, 1000, 2000, int64(len(want) - 4)} {
		pos, err := d.Seek(off, io.SeekStart)
		if err != nil {
			t.Fatalf("Seek(%d): %v", off, err)
		}
		if pos != off {
			t.Fatalf("Seek(%d) = %d", off, pos)
		}
		got, err := io.ReadAll(d)
		if err != nil {
			t.Fatalf("ReadAll after Seek(%d): %v", off, err)
		}
		if !bytes.Equal(got, want[off:]) {
			t.Fatalf("after Seek(%d): got %d bytes, want %d; equal=%v",
				off, len(got), len(want)-int(off), bytes.Equal(got, want[off:]))
		}
	}
}

func TestSeekEndThenRead(t *testing.T) {
	frames := 500
	d := mustDecode(t, makeWAV(frames, nil))
	want := int64(frames * 4)

	pos, err := d.Seek(0, io.SeekEnd)
	if err != nil {
		t.Fatalf("Seek(0, End): %v", err)
	}
	if pos != want {
		t.Fatalf("Seek(0, End) = %d, want %d", pos, want)
	}
	n, err := d.Read(make([]byte, 16))
	if n != 0 || err != io.EOF {
		t.Fatalf("Read at end = (%d, %v), want (0, EOF)", n, err)
	}

	// Seek relative to the end and read the tail.
	pos, err = d.Seek(-8, io.SeekEnd)
	if err != nil || pos != want-8 {
		t.Fatalf("Seek(-8, End) = (%d, %v), want (%d, nil)", pos, err, want-8)
	}
	got, err := io.ReadAll(d)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, payload(frames)[want-8:]) {
		t.Fatalf("tail read mismatch: % x", got)
	}
}

// TestSeekPastEndThenReadEOF is the key regression: seeking past the data
// chunk must NOT let Read consume the trailing bytes ("LIST...") that follow
// it in the file.
func TestSeekPastEndThenReadEOF(t *testing.T) {
	tail := []byte("LIST\x04\x00\x00\x00junk")
	d := mustDecode(t, makeWAV(100, tail))
	want := int64(100 * 4)

	for _, off := range []int64{want + 1, want + 4, want + 1000} {
		pos, err := d.Seek(off, io.SeekStart)
		if err != nil {
			t.Fatalf("Seek(%d): %v", off, err)
		}
		// The reported position is clamped to the data size.
		if pos != want {
			t.Fatalf("Seek(%d) = %d, want clamped %d", off, pos, want)
		}
		n, err := d.Read(make([]byte, 64))
		if n != 0 || err != io.EOF {
			t.Fatalf("Read after Seek(%d) = (%d, %v), want (0, EOF)", off, n, err)
		}
	}

	// Reading sequentially up to the boundary must never cross into the tail.
	d.Seek(0, io.SeekStart)
	got, _ := io.ReadAll(d)
	if !bytes.Equal(got, payload(100)) {
		t.Fatalf("sequential read leaked tail bytes: got %d bytes", len(got))
	}
}

func TestSeekCurrent(t *testing.T) {
	frames := 200
	d := mustDecode(t, makeWAV(frames, nil))
	want := payload(frames)

	buf := make([]byte, 100)
	if _, err := io.ReadFull(d, buf); err != nil {
		t.Fatal(err)
	}
	pos, err := d.Seek(0, io.SeekCurrent)
	if err != nil || pos != 100 {
		t.Fatalf("Seek(0, Current) = (%d, %v), want (100, nil)", pos, err)
	}
	pos, err = d.Seek(-40, io.SeekCurrent)
	if err != nil || pos != 60 {
		t.Fatalf("Seek(-40, Current) = (%d, %v), want (60, nil)", pos, err)
	}
	got, _ := io.ReadAll(d)
	if !bytes.Equal(got, want[60:]) {
		t.Fatalf("read after SeekCurrent mismatch")
	}
}

func TestSmallChunkedReads(t *testing.T) {
	frames := 300
	d := mustDecode(t, makeWAV(frames, nil))
	want := payload(frames)

	// Read in tiny, deliberately unaligned chunks.
	var got []byte
	buf := make([]byte, 3)
	for {
		n, err := d.Read(buf)
		got = append(got, buf[:n]...)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("small-chunk read mismatch: got %d, want %d", len(got), len(want))
	}
}
