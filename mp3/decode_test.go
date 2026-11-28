package mp3

import (
	"bytes"
	"io"
	"testing"

	"github.com/qiniu/x/bufiox"
)

// ---------------------------------------------------------------------------
// countingSeeker: the wrapper that fixes go-mp3's logical position tracking.
// ---------------------------------------------------------------------------

func TestCountingSeekerTracksLogicalPos(t *testing.T) {
	data := []byte("0123456789abcdefghij")
	cs := &countingSeeker{src: bytes.NewReader(data)}

	buf := make([]byte, 5)
	if _, err := io.ReadFull(cs, buf); err != nil {
		t.Fatal(err)
	}
	if cs.pos != 5 {
		t.Fatalf("pos after 5-byte read = %d, want 5", cs.pos)
	}
	if p, err := cs.Seek(0, io.SeekCurrent); err != nil || p != 5 {
		t.Fatalf("Seek(0, Current) = (%d, %v), want (5, nil)", p, err)
	}
	if n, err := cs.Seek(2, io.SeekStart); err != nil || n != 2 {
		t.Fatalf("Seek(2, Start) = (%d, %v)", n, err)
	}
	if cs.pos != 2 {
		t.Fatalf("pos after Seek(2, Start) = %d, want 2", cs.pos)
	}
	if n, err := cs.Seek(0, io.SeekEnd); err != nil || n != int64(len(data)) {
		t.Fatalf("Seek(0, End) = (%d, %v)", n, err)
	}
	if n, err := cs.Seek(-3, io.SeekEnd); err != nil || n != int64(len(data))-3 {
		t.Fatalf("Seek(-3, End) = (%d, %v)", n, err)
	}
	if cs.pos != int64(len(data))-3 {
		t.Fatalf("pos after Seek(-3, End) = %d", cs.pos)
	}
}

// TestCountingSeekerOverBufiox reproduces the original corruption scenario:
// the format sniffer hands go-mp3 a bufiox.Reader. Reading through it must not
// make the logical position jump ahead to the read-ahead point.
func TestCountingSeekerOverBufiox(t *testing.T) {
	data := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	b := bufiox.NewReader(bytes.NewReader(data))
	cs := &countingSeeker{src: b}

	buf := make([]byte, 4)
	if _, err := io.ReadFull(cs, buf); err != nil {
		t.Fatal(err)
	}
	if cs.pos != 4 {
		t.Fatalf("pos = %d, want 4", cs.pos)
	}
	// The raw bufio.Reader would report the read-ahead offset (>= len(data)).
	raw, _ := b.Seek(0, io.SeekCurrent)
	if p, err := cs.Seek(0, io.SeekCurrent); err != nil || p != 4 {
		t.Fatalf("Seek(0, Current) = (%d, %v), want (4, nil) (raw bufio reports %d)", p, err, raw)
	}
}

// ---------------------------------------------------------------------------
// decoded wrapper: Seek/Read bounds logic, driven by a fake decoder.
// ---------------------------------------------------------------------------

// fakeDecoder mimics the observable contract of go-mp3's Decoder over a
// synthesized byte stream. Seeking mid-frame is emulated by snapping down to a
// frame boundary, which is the behaviour the wrapper must tolerate.
type fakeDecoder struct {
	data         []byte
	frameBytes   int64
	pos          int64 // logical position reported by the underlying decoder
	seekCalls    int
	readAfterEOF bool
}

func newFakeDecoder(n int) *fakeDecoder {
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(i * 7)
	}
	return &fakeDecoder{data: data, frameBytes: 4}
}

func (f *fakeDecoder) Length() int64   { return int64(len(f.data)) }
func (f *fakeDecoder) SampleRate() int { return 44100 }
func (f *fakeDecoder) Read(p []byte) (int, error) {
	if f.pos >= int64(len(f.data)) {
		f.readAfterEOF = true
		return 0, io.EOF
	}
	n := copy(p, f.data[f.pos:])
	f.pos += int64(n)
	return n, nil
}
func (f *fakeDecoder) Seek(offset int64, whence int) (int64, error) {
	f.seekCalls++
	if offset < 0 {
		offset = 0
	}
	if offset > int64(len(f.data)) {
		offset = int64(len(f.data))
	}
	f.pos = offset
	return offset, nil
}

func TestDecodedSeekBounds(t *testing.T) {
	length := int64(4000 * 4)
	f := newFakeDecoder(int(length))
	d := newDecoded(f)
	if d.Length() != length {
		t.Fatalf("Length() = %d, want %d", d.Length(), length)
	}

	// Seek to the very end must not read past it and must report EOF.
	pos, err := d.Seek(0, io.SeekEnd)
	if err != nil || pos != length {
		t.Fatalf("Seek(0, End) = (%d, %v), want (%d, nil)", pos, err, length)
	}
	n, err := d.Read(make([]byte, 16))
	if n != 0 || err != io.EOF {
		t.Fatalf("Read at end = (%d, %v), want (0, EOF)", n, err)
	}
	if f.seekCalls != 0 {
		t.Fatalf("Seek-to-end must not seek the underlying decoder (calls=%d)", f.seekCalls)
	}

	// Seek past the end clamps to Length, then reads EOF.
	pos, err = d.Seek(length+100, io.SeekStart)
	if err != nil || pos != length {
		t.Fatalf("Seek(past end) = (%d, %v), want (%d, nil)", pos, err, length)
	}
	if n, err := d.Read(make([]byte, 16)); n != 0 || err != io.EOF {
		t.Fatalf("Read after seek past end = (%d, %v), want (0, EOF)", n, err)
	}

	// Seeking back from the end works and yields the tail.
	if _, err := d.Seek(-8, io.SeekEnd); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(d)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	want := f.data[length-8:]
	if !bytes.Equal(got, want) {
		t.Fatalf("tail read mismatch: got % x want % x", got, want)
	}
}

func TestDecodedReadNeverExceedsLength(t *testing.T) {
	// The underlying decoder over-reports: it hands back more bytes than
	// Length because its final frame is padded. The wrapper must stop at
	// Length.
	length := int64(100)
	f := newFakeDecoder(200) // underlying has 200 bytes but Length says 100
	d := &decoded{dec: f, length: length}

	got, err := io.ReadAll(d)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if int64(len(got)) != length {
		t.Fatalf("read %d bytes, want exactly Length()=%d", len(got), length)
	}
	if f.pos > length {
		t.Fatalf("read past Length: underlying pos = %d", f.pos)
	}
}

func TestDecodedSeekCurrentAndSmallReads(t *testing.T) {
	length := int64(4096)
	f := newFakeDecoder(int(length))
	d := newDecoded(f)

	// Sequential small reads advance the logical position.
	buf := make([]byte, 7)
	total := 0
	for total < 100 {
		n, err := d.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		total += n
	}
	pos, err := d.Seek(0, io.SeekCurrent)
	if err != nil || pos != int64(total) {
		t.Fatalf("Seek(0, Current) = (%d, %v), want (%d, nil)", pos, err, total)
	}

	// Seek backwards by a relative offset and verify bytes.
	back := int64(30)
	abs, err := d.Seek(-back, io.SeekCurrent)
	if err != nil || abs != int64(total)-back {
		t.Fatalf("Seek(-30, Current) = (%d, %v)", abs, err)
	}
	got, _ := io.ReadAll(d)
	if !bytes.Equal(got, f.data[abs:length]) {
		t.Fatalf("read after relative seek mismatch")
	}
}

func TestDecodedReadEmptyBuffer(t *testing.T) {
	d := newDecoded(newFakeDecoder(64))
	if n, err := d.Read(nil); n != 0 || err != nil {
		t.Fatalf("Read(nil) = (%d, %v), want (0, nil)", n, err)
	}
}
