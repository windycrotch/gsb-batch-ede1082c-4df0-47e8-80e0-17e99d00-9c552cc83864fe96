// Copyright 2018 The ZikiChombo Authors. All rights reserved.  Use of this source
// code is governed by a license that can be found in the License file.

package wav

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"zikichombo.org/sound/freq"
	"zikichombo.org/sound/sample"
)

// seqSource is a deterministic sound.Source over a channel-major (de-
// interleaved) slice of samples.  If failAfter >= 0, Receive returns
// failErr once that many frames have been delivered.
type seqSource struct {
	ch   int
	rate freq.T
	data []float64 // channel-major: data[c*nFrames+f]
	pos  int       // frames delivered

	failAfter int
	failErr   error
}

var errInjected = errors.New("injected source failure")

func (s *seqSource) Channels() int      { return s.ch }
func (s *seqSource) SampleRate() freq.T { return s.rate }
func (s *seqSource) Close() error       { return nil }

func (s *seqSource) Len() int64 { return int64(len(s.data) / s.ch) }

func (s *seqSource) Receive(dst []float64) (int, error) {
	if s.failAfter >= 0 && s.pos >= s.failAfter {
		return 0, s.failErr
	}
	nF := len(dst) / s.ch
	avail := s.Len() - int64(s.pos)
	if int64(nF) > avail {
		nF = int(avail)
	}
	if s.failAfter >= 0 && int64(s.pos+nF) > int64(s.failAfter) {
		nF = s.failAfter - s.pos
	}
	if nF <= 0 {
		return 0, io.EOF
	}
	// data is channel-major: data[c*Len()+f].
	total := int(s.Len())
	for c := 0; c < s.ch; c++ {
		copy(dst[c*nF:(c+1)*nF], s.data[c*total+s.pos:c*total+s.pos+nF])
	}
	s.pos += nF
	return nF, nil
}

// testSignal returns nFrames frames of ch channels, channel-major as
// expected by sound.Sink.Send / sound.Source.Receive.
func testSignal(nFrames, ch int) []float64 {
	d := make([]float64, nFrames*ch)
	for f := 0; f < nFrames; f++ {
		base := (float64(f%1000) - 500) / 1100
		for c := 0; c < ch; c++ {
			d[c*nFrames+f] = base + float64(c)*0.001
		}
	}
	return d
}

// sigAt reads the value of frame f, channel c from a channel-major slice.
func sigAt(sig []float64, nFrames, ch, f, c int) float64 {
	return sig[c*nFrames+f]
}

func tmpPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "audio.wav")
}

func checkDecoded(t *testing.T, dec *Decoder, want []float64, nFrames, ch int, codec sample.Codec) {
	t.Helper()
	got := make([]float64, nFrames*ch)
	n, err := dec.Receive(got)
	if err != nil && err != io.EOF {
		t.Fatalf("receive: %v", err)
	}
	if n != nFrames {
		t.Fatalf("decoded %d frames, want %d", n, nFrames)
	}
	tol := 0.01
	if codec == sample.SFloat32L {
		tol = 1e-6
	}
	for c := 0; c < ch; c++ {
		for f := 0; f < nFrames; f++ {
			gotV := got[c*nFrames+f]
			wantV := sigAt(want, nFrames, ch, f, c)
			if math.Abs(gotV-wantV) > tol {
				t.Fatalf("frame %d ch %d = %f, want %f", f, c, gotV, wantV)
			}
		}
	}
	// A further receive is at EOF.
	buf := make([]float64, ch)
	if n, err := dec.Receive(buf); n != 0 || err != io.EOF {
		t.Errorf("receive at end = (%d, %v), want (0, EOF)", n, err)
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	cases := []struct {
		name  string
		ch    int
		codec sample.Codec
		nFrm  int
	}{
		{"mono16", 1, sample.SInt16L, 3000},
		{"stereo16", 2, sample.SInt16L, 3001},
		{"mono8", 1, sample.SByte, 2048},
		{"mono24", 1, sample.SInt24L, 2049},
		{"mono32", 1, sample.SInt32L, 2050},
		{"monofloat", 1, sample.SFloat32L, 4097},
		{"stereofloat", 2, sample.SFloat32L, 4099},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := tmpPath(t)
			want := testSignal(tc.nFrm, tc.ch)

			// Save always uses Float32; for non-float codecs drive the
			// encoder directly so those codec paths are exercised.
			if tc.codec == sample.SFloat32L {
				src := &seqSource{ch: tc.ch, rate: 44100 * freq.Hertz, data: want, failAfter: -1}
				if err := Save(src, path); err != nil {
					t.Fatalf("save: %v", err)
				}
			} else {
				f, err := os.Create(path)
				if err != nil {
					t.Fatal(err)
				}
				ft := NewFormat(tc.ch, 44100*freq.Hertz, tc.codec)
				enc, err := NewEncoder(ft, f)
				if err != nil {
					t.Fatal(err)
				}
				if err := enc.Send(want); err != nil {
					t.Fatal(err)
				}
				if err := enc.Close(); err != nil {
					t.Fatal(err)
				}
			}

			dec, err := Load(path)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			defer dec.Close()
			if dec.Channels() != tc.ch {
				t.Errorf("channels = %d, want %d", dec.Channels(), tc.ch)
			}
			if dec.SampleRate() != 44100*freq.Hertz {
				t.Errorf("rate = %s", dec.SampleRate())
			}
			if dec.Len() != int64(tc.nFrm) {
				t.Errorf("len = %d, want %d", dec.Len(), tc.nFrm)
			}
			checkFileLengths(t, path, dec)
			checkDecoded(t, dec, want, tc.nFrm, tc.ch, tc.codec)
		})
	}
}

// dataChunk locates the data chunk in a wav file, returning the offset
// of its payload and the declared length.
func dataChunk(t *testing.T, b []byte) (off int, length uint32) {
	t.Helper()
	if len(b) < 12 {
		t.Fatalf("file too short: %d", len(b))
	}
	for p := 12; p+8 <= len(b); {
		id := string(b[p : p+4])
		sz := binary.LittleEndian.Uint32(b[p+4 : p+8])
		if id == "data" {
			return p + 8, sz
		}
		p += 8 + int(sz) + int(sz&1)
	}
	t.Fatalf("no data chunk")
	return 0, 0
}

// checkFileLengths verifies the RIFF size and data chunk size recorded
// in the file agree with the actual bytes on disk and with the number
// of frames the decoder reports.
func checkFileLengths(t *testing.T, path string, dec *Decoder) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	riffLen := binary.LittleEndian.Uint32(b[4:8])
	off, dataLen := dataChunk(t, b)
	if int(dataLen) != len(b)-off {
		t.Errorf("data length %d != actual audio bytes %d", dataLen, len(b)-off)
	}
	if int(riffLen) != len(b)-8 {
		t.Errorf("riff length %d != file length-8 %d", riffLen, len(b)-8)
	}
	frameSize := dec.Channels() * dec.Codec().Bytes()
	if int64(dataLen) != dec.Len()*int64(frameSize) {
		t.Errorf("data length %d != frames*frameSize %d", dataLen, dec.Len()*int64(frameSize))
	}
}

// TestSaveFailureRetry checks that a save failing partway through does
// not leave a file that looks like a complete wav, and that a retry to
// the same path produces lengths matching the frames actually written,
// with no stale tail bytes from the failed attempt.
func TestSaveFailureRetry(t *testing.T) {
	path := tmpPath(t)

	// First write a long complete file so a failed retry has an existing
	// file of a different size to contend with.
	long := testSignal(5000, 1)
	if err := Save(&seqSource{ch: 1, rate: 44100 * freq.Hertz, data: long, failAfter: -1}, path); err != nil {
		t.Fatalf("initial save: %v", err)
	}

	// Fail partway through the retry.
	short := testSignal(700, 1)
	bad := &seqSource{ch: 1, rate: 44100 * freq.Hertz, data: short, failAfter: 300, failErr: errInjected}
	if err := Save(bad, path); !errors.Is(err, errInjected) {
		t.Fatalf("save err = %v, want %v", err, errInjected)
	}

	// The path must not now hold a wav with mismatched lengths: either it
	// does not load, or it is fully self consistent.
	if dec, err := Load(path); err == nil {
		checkFileLengths(t, path, dec)
		// It must be the old complete file, untouched.
		if dec.Len() != 5000 {
			t.Errorf("after failed save len = %d, want previous 5000", dec.Len())
		}
		dec.Close()
	}

	// Retry with a different (shorter) length to the same path.
	if err := Save(&seqSource{ch: 1, rate: 44100 * freq.Hertz, data: short, failAfter: -1}, path); err != nil {
		t.Fatalf("retry save: %v", err)
	}
	dec, err := Load(path)
	if err != nil {
		t.Fatalf("load retried: %v", err)
	}
	defer dec.Close()
	if dec.Len() != int64(len(short)) {
		t.Fatalf("len = %d, want %d", dec.Len(), len(short))
	}
	checkFileLengths(t, path, dec)
	checkDecoded(t, dec, short, len(short), 1, sample.SFloat32L)

	// No leftover temp files in the directory.
	ents, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range ents {
		if e.Name() != filepath.Base(path) {
			t.Errorf("unexpected leftover file %q", e.Name())
		}
	}
}

// TestEncoderWriteFailure checks that when writing fails mid-encode the
// resulting file is not a plausible complete wav, and that a fresh
// encoder can rewrite the same path cleanly.
func TestEncoderWriteFailure(t *testing.T) {
	path := tmpPath(t)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	ft := NewFormat(1, 44100*freq.Hertz, sample.SInt16L)
	enc, err := NewEncoder(ft, f)
	if err != nil {
		t.Fatal(err)
	}
	sig := testSignal(4096, 1)
	if err := enc.Send(sig); err != nil {
		t.Fatal(err)
	}
	f.Close() // simulate the underlying file failing under the encoder
	if err := enc.Send(sig); err == nil {
		t.Fatal("expected send error after underlying close")
	}
	if err := enc.Close(); err == nil {
		t.Fatal("expected close error after failure")
	}
	// The header lengths were never finalized, so the file must not
	// report audio frames.
	if dec, err := Load(path); err == nil {
		if dec.Len() != 0 {
			t.Errorf("failed encoding reports %d frames, want 0", dec.Len())
		}
		dec.Close()
	}

	// Retry from scratch on the same path.
	f2, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	enc2, err := NewEncoder(ft, f2)
	if err != nil {
		t.Fatal(err)
	}
	if err := enc2.Send(sig); err != nil {
		t.Fatal(err)
	}
	if err := enc2.Close(); err != nil {
		t.Fatal(err)
	}
	dec, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	if dec.Len() != 4096 {
		t.Fatalf("len = %d, want 4096", dec.Len())
	}
	checkFileLengths(t, path, dec)
	checkDecoded(t, dec, sig, 4096, 1, sample.SInt16L)
}

func TestSeekToEnd(t *testing.T) {
	path := tmpPath(t)
	sig := testSignal(3000, 2)
	if err := Save(&seqSource{ch: 2, rate: 48000 * freq.Hertz, data: sig, failAfter: -1}, path); err != nil {
		t.Fatal(err)
	}
	dec, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	buf := make([]float64, 2)
	for _, f := range []int64{dec.Len(), dec.Len() + 1, dec.Len() + 1000} {
		if err := dec.Seek(f); err != nil {
			t.Fatalf("seek %d: %v", f, err)
		}
		if n, err := dec.Receive(buf); n != 0 || err != io.EOF {
			t.Fatalf("seek %d receive = (%d, %v), want (0, EOF)", f, n, err)
		}
	}
	if err := dec.Seek(-1); err == nil {
		t.Error("negative seek should fail")
	}
}

func TestSeekReceiveAlternate(t *testing.T) {
	n, ch := 5000, 2
	sig := testSignal(n, ch)
	path := tmpPath(t)
	if err := Save(&seqSource{ch: ch, rate: 44100 * freq.Hertz, data: sig, failAfter: -1}, path); err != nil {
		t.Fatal(err)
	}
	dec, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	buf := make([]float64, ch)
	frames := []int64{0, 1, 1023, 1024, 1025, 2048, 3000, 4999, 17, 1024, 4096}
	period := dec.SampleRate().Period()
	for _, f := range frames {
		if err := dec.Seek(f); err != nil {
			t.Fatal(err)
		}
		if dec.Pos() != f {
			t.Fatalf("pos after seek = %d, want %d", dec.Pos(), f)
		}
		if want := period * time.Duration(f); dec.When() != want {
			t.Fatalf("when after seek = %s, want %s", dec.When(), want)
		}
		k, err := dec.Receive(buf)
		if err != nil {
			t.Fatalf("receive after seek %d: %v", f, err)
		}
		if k != 1 {
			t.Fatalf("receive got %d frames", k)
		}
		for c := 0; c < ch; c++ {
			want := sigAt(sig, n, ch, int(f), c)
			if math.Abs(buf[c]-want) > 1e-6 {
				t.Fatalf("frame %d ch %d = %f, want %f", f, c, buf[c], want)
			}
		}
		// Pos/When must reflect the next frame, not the one just read.
		if dec.Pos() != f+1 {
			t.Fatalf("pos after receive = %d, want %d", dec.Pos(), f+1)
		}
		if want := period * time.Duration(f+1); dec.When() != want {
			t.Fatalf("when after receive = %s, want %s", dec.When(), want)
		}
	}
}

// TestConcurrentSeekReceive hammers a single Decoder from many
// goroutines.  Because Seek and Receive are separate calls, another
// goroutine may move the position between them, so a mismatch only
// proves a bug if the returned sample is not a real signal value; we
// also verify no panic/race and that received values are always valid
// frames.  Run with -race.
func TestConcurrentSeekReceive(t *testing.T) {
	n, ch := 8000, 1
	sig := testSignal(n, ch)
	path := tmpPath(t)
	if err := Save(&seqSource{ch: ch, rate: 44100 * freq.Hertz, data: sig, failAfter: -1}, path); err != nil {
		t.Fatal(err)
	}
	dec, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()

	valid := make(map[float32]bool, n)
	for f := 0; f < n; f++ {
		valid[float32(sigAt(sig, n, ch, f, 0))] = true
	}

	var wg sync.WaitGroup
	var bad atomic.Int64
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			buf := make([]float64, ch)
			x := uint64(seed)*2654435761 + 12345
			for i := 0; i < 2000; i++ {
				x = x*6364136223846793005 + 1442695040888963407
				f := int64(x % uint64(n))
				if err := dec.Seek(f); err != nil {
					bad.Add(1)
					return
				}
				k, err := dec.Receive(buf)
				if err == io.EOF {
					// Another goroutine may have moved the position to the
					// end after our Seek; EOF is then correct.
					continue
				}
				if err != nil || k != 1 {
					bad.Add(1)
					return
				}
				if !valid[float32(buf[0])] {
					bad.Add(1)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("%d concurrent seek/receive operations failed", bad.Load())
	}
}

// TestSequentialSeekReceiveWhileObserving runs a single reader that
// expects exact frames while other goroutines only observe Pos/When/Len,
// confirming observation never corrupts reads.
func TestSequentialSeekReceiveWhileObserving(t *testing.T) {
	n := 4096
	sig := testSignal(n, 1)
	path := tmpPath(t)
	if err := Save(&seqSource{ch: 1, rate: 44100 * freq.Hertz, data: sig, failAfter: -1}, path); err != nil {
		t.Fatal(err)
	}
	dec, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if p := dec.Pos(); p < 0 || p > dec.Len() {
					t.Errorf("pos out of range: %d", p)
					return
				}
				_ = dec.When()
			}
		}()
	}
	buf := make([]float64, 1)
	for i := 0; i < 2000; i++ {
		f := int64(i % n)
		if err := dec.Seek(f); err != nil {
			t.Fatal(err)
		}
		if _, err := dec.Receive(buf); err != nil {
			t.Fatal(err)
		}
		if math.Abs(buf[0]-sig[f]) > 1e-6 {
			t.Fatalf("frame %d = %f, want %f", f, buf[0], sig[f])
		}
	}
	close(stop)
	wg.Wait()
}

// TestCloseBlocksIO checks that no underlying file access happens after
// Close.
func TestCloseBlocksIO(t *testing.T) {
	path := tmpPath(t)
	sig := testSignal(100, 1)
	if err := Save(&seqSource{ch: 1, rate: 44100 * freq.Hertz, data: sig, failAfter: -1}, path); err != nil {
		t.Fatal(err)
	}
	dec, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Errorf("second close: %v", err)
	}
	buf := make([]float64, 1)
	if _, err := dec.Receive(buf); !errors.Is(err, ErrDecoderClosed) {
		t.Errorf("receive after close err = %v, want ErrDecoderClosed", err)
	}
	if err := dec.Seek(0); !errors.Is(err, ErrDecoderClosed) {
		t.Errorf("seek after close err = %v, want ErrDecoderClosed", err)
	}
}

// TestConcurrentSaveSamePath saves different signals to one path from
// many goroutines.  At least one must succeed; every failing one must
// return an explicit error; the surviving file must be self consistent
// and contain exactly one of the signals.
func TestConcurrentSaveSamePath(t *testing.T) {
	path := tmpPath(t)
	const goroutines = 8
	var wg sync.WaitGroup
	var success atomic.Int64
	errs := make([]error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			sig := testSignal(1000+g*137, 1)
			err := Save(&seqSource{ch: 1, rate: 44100 * freq.Hertz, data: sig, failAfter: -1}, path)
			errs[g] = err
			if err == nil {
				success.Add(1)
			}
		}(g)
	}
	wg.Wait()
	if success.Load() == 0 {
		t.Fatalf("no concurrent save succeeded; errors: %v", errs)
	}
	for g, err := range errs {
		if err != nil && !errors.Is(err, ErrSaveInProgress) {
			t.Errorf("goroutine %d: unexpected error %v", g, err)
		}
	}
	dec, err := Load(path)
	if err != nil {
		t.Fatalf("load after concurrent save: %v", err)
	}
	defer dec.Close()
	checkFileLengths(t, path, dec)
	got := make([]float64, dec.Len())
	if _, err := dec.Receive(got); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	matched := false
	for g := 0; g < goroutines; g++ {
		want := testSignal(1000+g*137, 1)
		if len(want) != len(got) {
			continue
		}
		ok := true
		for i := range want {
			if math.Abs(want[i]-got[i]) > 1e-6 {
				ok = false
				break
			}
		}
		if ok {
			matched = true
			break
		}
	}
	if !matched {
		t.Fatalf("concurrent save produced a mixed file of %d frames", len(got))
	}
}
