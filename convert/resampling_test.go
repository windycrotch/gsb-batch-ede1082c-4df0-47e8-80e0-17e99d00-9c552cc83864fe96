package convert

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"github.com/qiniu/audio"
	"github.com/qiniu/audio/wav"
)

// stereo16Bytes synthesizes deterministic 16-bit stereo PCM data. Everything
// is generated in memory so the tests never touch real audio files.
func stereo16Bytes(frames int) []byte {
	b := make([]byte, frames*4)
	for i := 0; i < frames; i++ {
		binary.LittleEndian.PutUint16(b[4*i:], uint16(int16((i*37)%60000-30000)))
		binary.LittleEndian.PutUint16(b[4*i+2:], uint16(int16((i*91)%60000-30000)))
	}
	return b
}

// rawSource is a trivial io.ReadSeeker over an in-memory payload.
type rawSource struct{ *bytes.Reader }

func newSource(data []byte) *rawSource { return &rawSource{bytes.NewReader(data)} }

func newResampler(t *testing.T, frames, from, to int) (*Resampling, []byte) {
	t.Helper()
	src := stereo16Bytes(frames)
	r := NewResampling(newSource(src), int64(len(src)), from, to)
	return r, src
}

// baseline drains a fresh resampler so later comparisons are independent of
// any cache or position state.
func baseline(t *testing.T, frames, from, to int) []byte {
	t.Helper()
	r, _ := newResampler(t, frames, from, to)
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("baseline ReadAll: %v", err)
	}
	return out
}

func TestResampleSequential(t *testing.T) {
	frames := 40000 // ~10 source cache blocks of 4096 frames
	want := baseline(t, frames, 44100, 22050)
	r, _ := newResampler(t, frames, 44100, 22050)

	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("sequential output differs from baseline (%d vs %d bytes)", len(got), len(want))
	}
	if int64(len(got)) != r.Length() {
		t.Fatalf("read %d bytes, Length() = %d", len(got), r.Length())
	}
}

func TestResampleSeekMiddle(t *testing.T) {
	frames := 40000
	want := baseline(t, frames, 44100, 22050)

	for _, off := range []int64{0, 4, 1000, 40000, int64(len(want) / 2), int64(len(want) - 4)} {
		r, _ := newResampler(t, frames, 44100, 22050)
		pos, err := r.Seek(off, io.SeekStart)
		if err != nil || pos != off {
			t.Fatalf("Seek(%d) = (%d, %v)", off, pos, err)
		}
		got, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("ReadAll after Seek(%d): %v", off, err)
		}
		if !bytes.Equal(got, want[off:]) {
			t.Fatalf("after Seek(%d): got %d bytes want %d, equal=%v",
				off, len(got), len(want)-int(off), bytes.Equal(got, want[off:]))
		}
	}
}

func TestResampleSeekEnd(t *testing.T) {
	frames := 40000
	want := baseline(t, frames, 44100, 22050)

	r, _ := newResampler(t, frames, 44100, 22050)
	pos, err := r.Seek(0, io.SeekEnd)
	if err != nil || pos != int64(len(want)) {
		t.Fatalf("Seek(0, End) = (%d, %v), want (%d, nil)", pos, err, len(want))
	}
	n, err := r.Read(make([]byte, 16))
	if n != 0 || err != io.EOF {
		t.Fatalf("Read at end = (%d, %v), want (0, EOF)", n, err)
	}

	// Seek back relative to the end and verify the tail.
	pos, err = r.Seek(-2000, io.SeekEnd)
	if err != nil || pos != int64(len(want)-2000) {
		t.Fatalf("Seek(-2000, End) = (%d, %v)", pos, err)
	}
	got, _ := io.ReadAll(r)
	if !bytes.Equal(got, want[len(want)-2000:]) {
		t.Fatalf("tail after SeekEnd mismatch")
	}
}

// TestResampleSeekAcrossBlocks jumps back and forth across many source cache
// blocks (each 4096 stereo frames), interleaving seeks and reads. This forces
// LRU evictions and re-loads and must still match the sequential baseline.
func TestResampleSeekAcrossBlocks(t *testing.T) {
	frames := 60000 // ~15 blocks
	want := baseline(t, frames, 44100, 22050)

	r, _ := newResampler(t, frames, 44100, 22050)

	// Offsets chosen to land on different source blocks. Output offset maps to
	// source frame ~= out/2 * (from/to) = out for a 2:1 ratio.
	offsets := []int64{
		0,
		4 * 4096,      // block 2
		4 * 4096 * 10, // block 20 area
		4 * 4096 * 3,  // back to block 6
		4 * 4096 * 12, // forward, evicts earlier blocks
		4 * 4096 * 1,  // far back: must reload, not panic
		4 * 4096 * 14, // near the end
	}
	for i, off := range offsets {
		if off >= int64(len(want)) {
			off = int64(len(want)) / 4 * 4
		}
		pos, err := r.Seek(off, io.SeekStart)
		if err != nil || pos != off {
			t.Fatalf("step %d: Seek(%d) = (%d, %v)", i, off, pos, err)
		}
		// Read a small chunk from this position, compare with the baseline.
		buf := make([]byte, 1500)
		n, err := r.Read(buf)
		if err != nil && err != io.EOF {
			t.Fatalf("step %d: Read: %v", i, err)
		}
		tail := want[off:]
		if n > len(tail) {
			n = len(tail)
		}
		if !bytes.Equal(buf[:n], tail[:n]) {
			t.Fatalf("step %d: read at %d differs from baseline", i, off)
		}
		// Keep reading the rest of the stream from here and verify it too.
		rest, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("step %d: ReadAll: %v", i, err)
		}
		if !bytes.Equal(rest, tail[n:]) {
			t.Fatalf("step %d: remainder after %d differs (got %d want %d)",
				i, off+int64(n), len(rest), len(tail)-n)
		}
	}
}

// TestResampleEvictedBlockReload ensures that after a block has been evicted
// from the LRU cache, revisiting it reloads from the source rather than
// panicking or returning stale data.
func TestResampleEvictedBlockReload(t *testing.T) {
	frames := 4096 * 12
	want := baseline(t, frames, 44100, 22050)
	r, _ := newResampler(t, frames, 44100, 22050)

	blockBytes := int64(4096 * 4) // source bytes per 4096-frame block
	get := func(block int) []byte {
		off := blockBytes * int64(block)
		if off >= int64(len(want)) {
			off = int64(len(want)) - 4
		}
		if _, err := r.Seek(off, io.SeekStart); err != nil {
			t.Fatalf("Seek block %d: %v", block, err)
		}
		buf := make([]byte, 512)
		n, err := r.Read(buf)
		if err != nil && err != io.EOF {
			t.Fatalf("Read block %d: %v", block, err)
		}
		return buf[:n]
	}

	// Touch 0..7 to blow past the 4-block cache, then revisit block 0 and 1.
	for b := 0; b < 8; b++ {
		get(b)
	}
	for _, b := range []int{0, 1, 0, 1} {
		got := get(b)
		off := blockBytes * int64(b)
		wantChunk := want[off:]
		if len(wantChunk) > len(got) {
			wantChunk = wantChunk[:len(got)]
		}
		if !bytes.Equal(got, wantChunk) {
			t.Fatalf("revisited block %d returned stale/wrong data", b)
		}
	}
}

func TestResampleSmallReads(t *testing.T) {
	frames := 20000
	want := baseline(t, frames, 44100, 22050)
	r, _ := newResampler(t, frames, 44100, 22050)

	var got []byte
	buf := make([]byte, 3) // deliberately unaligned, sub-frame
	for {
		n, err := r.Read(buf)
		got = append(got, buf[:n]...)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("small-read output differs: got %d want %d", len(got), len(want))
	}
}

// TestResampleFromWAV exercises the full wav -> Resample chain described in the
// bug report: seek then read must equal the sequential reference.
func TestResampleFromWAV(t *testing.T) {
	raw := makeWAVBytes(t, 30000)
	dec, err := wav.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("wav.Decode: %v", err)
	}
	base := NewResampling(dec, dec.Length(), 44100, 48000)
	want, err := io.ReadAll(base)
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}

	dec2, err := wav.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("wav.Decode: %v", err)
	}
	r := NewResampling(dec2, dec2.Length(), 44100, 48000)

	for _, off := range []int64{0, 100, int64(len(want) / 3), int64(len(want) / 2)} {
		off = off / 4 * 4
		if _, err := r.Seek(off, io.SeekStart); err != nil {
			t.Fatalf("Seek(%d): %v", off, err)
		}
		got, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("ReadAll after Seek(%d): %v", off, err)
		}
		if !bytes.Equal(got, want[off:]) {
			t.Fatalf("wav->resample after Seek(%d) differs", off)
		}
	}
}

func TestResampleImplementsDecoded(t *testing.T) {
	// Resample wraps a decoded stream and must still satisfy audio.Decoded.
	var _ audio.Decoded = Resample(dummyDecoded{}, 22050)
}

// dummyDecoded is a minimal audio.Decoded with a trivial source.
type dummyDecoded struct{ *bytes.Reader }

func (dummyDecoded) SampleRate() int     { return 44100 }
func (dummyDecoded) Channels() int       { return 2 }
func (dummyDecoded) BytesPerSample() int { return 2 }
func (dummyDecoded) Length() int64       { return 400 }
func (dummyDecoded) Read(p []byte) (int, error) {
	return 0, io.EOF
}
func (dummyDecoded) Seek(off int64, whence int) (int64, error) {
	return 0, nil
}

// makeWAVBytes builds an in-memory 16-bit stereo wav so the integration test
// stays self-contained.
func makeWAVBytes(t *testing.T, frames int) []byte {
	t.Helper()
	const bytesPerFrame = 4
	dataSize := frames * bytesPerFrame
	var b bytes.Buffer
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, uint32(36+dataSize))
	b.WriteString("WAVE")
	b.WriteString("fmt ")
	binary.Write(&b, binary.LittleEndian, uint32(16))
	binary.Write(&b, binary.LittleEndian, uint16(1))
	binary.Write(&b, binary.LittleEndian, uint16(2))
	binary.Write(&b, binary.LittleEndian, uint32(44100))
	binary.Write(&b, binary.LittleEndian, uint32(44100*bytesPerFrame))
	binary.Write(&b, binary.LittleEndian, uint16(bytesPerFrame))
	binary.Write(&b, binary.LittleEndian, uint16(16))
	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, uint32(dataSize))
	b.Write(stereo16Bytes(frames))
	return b.Bytes()
}
