// Copyright 2026 The Oto Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mux_test

import (
	"bytes"
	"io"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ebitengine/oto/v3/internal/mux"
)

// The tests play 48 kHz stereo float32: 8 bytes a frame.
const bytesPerFrame = 8

// newMux returns a mux for the tests.
//
// The tests run in synctest bubbles, and wait for the mux's loop to fill the
// players' buffers with synctest.Wait, so their results depend on no
// machine's scheduler, and they move the clock the mux reads with time.Sleep.
func newMux(t *testing.T) *mux.Mux {
	t.Helper()

	m := mux.New(48000, 2, mux.FormatFloat32LE)
	// The mux's loop must end before the synctest bubble does. It sees Stop
	// the next time it waits, which can be after it sleeps a moment, as it
	// does once a source has ended; in the bubble the sleep takes no time.
	t.Cleanup(func() {
		m.Stop()
		time.Sleep(time.Second)
	})
	return m
}

// newBufferedPlayer plays frames frames of sound on m, once the player has
// read all of them from its source. It is called in a synctest bubble.
func newBufferedPlayer(t *testing.T, m *mux.Mux, frames int) *mux.Player {
	t.Helper()

	p := newPlayer(t, m, bytes.NewReader(bytes.Repeat([]byte{0, 0, 0x80, 0x3f}, frames*2)))
	p.SetBufferSize(frames * bytesPerFrame)
	p.Play()
	synctest.Wait()
	if got, want := p.BufferedSize(), frames*bytesPerFrame; got != want {
		t.Fatalf("the player buffered %d bytes; want %d", got, want)
	}
	return p
}

// readFrames mixes frames frames from m, as a driver reads.
func readFrames(m *mux.Mux, frames int) {
	m.ReadFloat32s(make([]float32, frames*2))
}

// frameTime is how long frames frames take to play.
func frameTime(frames int) time.Duration {
	return time.Duration(frames) * time.Second / 48000
}

// The tests' driver reports that frame 1,440 of the mix is played 960 frames,
// 20 ms, from now.
const (
	reportedFrame = 1440
	delay         = 960
)

func reportPlayed(m *mux.Mux) {
	m.SetPlayed(reportedFrame, time.Now().Add(frameTime(delay)))
}

func TestUnplayedSizeIsBufferedSizeWithoutAReport(t *testing.T) {
	synctest.Test(t, testUnplayedSizeIsBufferedSizeWithoutAReport)
}

func testUnplayedSizeIsBufferedSizeWithoutAReport(t *testing.T) {
	m := newMux(t)
	p := newBufferedPlayer(t, m, 4800)
	readFrames(m, 480)
	if got, want := p.UnplayedSize(), p.BufferedSize(); got != want {
		t.Errorf("UnplayedSize() = %d; want BufferedSize(), %d", got, want)
	}
}

func TestUnplayedSizeCountsWhatIsNotPlayedYet(t *testing.T) {
	synctest.Test(t, testUnplayedSizeCountsWhatIsNotPlayedYet)
}

func testUnplayedSizeCountsWhatIsNotPlayedYet(t *testing.T) {
	m := newMux(t)
	p := newBufferedPlayer(t, m, 4800)
	readFrames(m, reportedFrame)
	reportPlayed(m)

	// The delay's worth of what is sent is not played yet.
	if got, want := p.UnplayedSize(), p.BufferedSize()+delay*bytesPerFrame; got != want {
		t.Errorf("at the report: UnplayedSize() = %d; want BufferedSize() and the delay, %d", got, want)
	}
	// It is played as the clock moves on.
	time.Sleep(frameTime(400))
	if got, want := p.UnplayedSize(), p.BufferedSize()+(delay-400)*bytesPerFrame; got != want {
		t.Errorf("400 frames after the report: UnplayedSize() = %d; want %d", got, want)
	}
	// No more than is mixed is played, however long the device goes without a
	// read.
	time.Sleep(frameTime(800))
	if got, want := p.UnplayedSize(), p.BufferedSize(); got != want {
		t.Errorf("1,200 frames after the report: UnplayedSize() = %d; want BufferedSize(), %d", got, want)
	}
}

func TestUnplayedSizeCountsWhatIsSentBeforePause(t *testing.T) {
	synctest.Test(t, testUnplayedSizeCountsWhatIsSentBeforePause)
}

func testUnplayedSizeCountsWhatIsSentBeforePause(t *testing.T) {
	m := newMux(t)
	p := newBufferedPlayer(t, m, 4800)
	readFrames(m, reportedFrame)
	reportPlayed(m)
	p.Pause()

	// What was sent before Pause is still to be played, and is played as the
	// device plays on.
	if got, want := p.UnplayedSize(), p.BufferedSize()+delay*bytesPerFrame; got != want {
		t.Errorf("right after Pause: UnplayedSize() = %d; want %d", got, want)
	}
	time.Sleep(frameTime(delay))
	if got, want := p.UnplayedSize(), p.BufferedSize(); got != want {
		t.Errorf("a delay after Pause: UnplayedSize() = %d; want BufferedSize(), %d", got, want)
	}
}

func TestUnplayedSizeKeepsWhatIsSentWhileUnreported(t *testing.T) {
	synctest.Test(t, testUnplayedSizeKeepsWhatIsSentWhileUnreported)
}

func testUnplayedSizeKeepsWhatIsSentWhileUnreported(t *testing.T) {
	m := newMux(t)
	p := newBufferedPlayer(t, m, 4800)
	readFrames(m, reportedFrame)

	// Frame 0 of the mix is played now, so all that is sent is unplayed.
	m.SetPlayed(0, time.Now())
	allSent := p.BufferedSize() + reportedFrame*bytesPerFrame
	if got := p.UnplayedSize(); got != allSent {
		t.Fatalf("at the report: UnplayedSize() = %d; want BufferedSize() and all that is sent, %d", got, allSent)
	}

	// As when the device is suspended. What was sent and not known played stays
	// counted, and does not drain as the clock moves on without a report.
	m.ClearPlayed()
	time.Sleep(frameTime(400))
	if got := p.UnplayedSize(); got != allSent {
		t.Errorf("after ClearPlayed: UnplayedSize() = %d; want %d, the same as with the report", got, allSent)
	}

	// When the driver reports again, what it now says is played is deducted once:
	// frame 400 is played now, leaving the rest.
	m.SetPlayed(400, time.Now())
	want := p.BufferedSize() + (reportedFrame-400)*bytesPerFrame
	if got := p.UnplayedSize(); got != want {
		t.Errorf("reported again: UnplayedSize() = %d; want BufferedSize() and the rest, %d", got, want)
	}
	for range 3 {
		if got := p.UnplayedSize(); got != want {
			t.Errorf("UnplayedSize() repeated: got %d; want %d", got, want)
		}
	}
}

// A stale report that points back must not make already-played data unplayed
// again, and must not deduct anything a second time.
func TestUnplayedSizeDoesNotGoBackWithAStaleReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMux(t)
		p := newBufferedPlayer(t, m, 4800)
		readFrames(m, 2400)
		// Frame 0 is played now, and the mix plays at the sample rate.
		m.SetPlayed(0, time.Now())
		time.Sleep(frameTime(1200))
		after := p.UnplayedSize()
		if want := p.BufferedSize() + (2400-1200)*bytesPerFrame; after != want {
			t.Fatalf("1,200 frames after the report: UnplayedSize() = %d; want %d", after, want)
		}

		// A report says only frame 100 is played at this moment, which is behind
		// what the clock already showed. What was already played stays played.
		m.SetPlayed(100, time.Now())
		if got := p.UnplayedSize(); got != after {
			t.Errorf("after a report pointing back: UnplayedSize() = %d; want %d", got, after)
		}
	})
}

func TestUnplayedSizeIgnoresAnOldReport(t *testing.T) {
	synctest.Test(t, testUnplayedSizeIgnoresAnOldReport)
}

func testUnplayedSizeIgnoresAnOldReport(t *testing.T) {
	m := newMux(t)
	p := newBufferedPlayer(t, m, 4800)
	readFrames(m, reportedFrame)
	// Frame 1,440, the next one mixed, is played in 1.5 seconds.
	m.SetPlayed(reportedFrame, time.Now().Add(1500*time.Millisecond))

	// While the report holds, the delay is not played yet.
	if got, want := p.UnplayedSize(), p.BufferedSize()+reportedFrame*bytesPerFrame; got != want {
		t.Errorf("at the report: UnplayedSize() = %d; want BufferedSize() and all that is sent, %d", got, want)
	}
	// Once the report is too old, it stops advancing the progress, and what was
	// sent stays counted rather than being taken as played.
	time.Sleep(time.Second)
	if got, want := p.UnplayedSize(), p.BufferedSize()+reportedFrame*bytesPerFrame; got != want {
		t.Errorf("a second after the report: UnplayedSize() = %d; want BufferedSize() and all that is sent, %d", got, want)
	}
}

func TestUnplayedSizeIgnoresAFarReport(t *testing.T) {
	synctest.Test(t, testUnplayedSizeIgnoresAFarReport)
}

func testUnplayedSizeIgnoresAFarReport(t *testing.T) {
	m := newMux(t)
	p := newBufferedPlayer(t, m, 4800)
	readFrames(m, reportedFrame)
	reportPlayed(m)

	// A report puts the frame over 2 seconds away, and is taken as unknown. The
	// previous report's progress still holds, so what is sent stays counted.
	m.SetPlayed(reportedFrame, time.Now().Add(2*time.Second+time.Millisecond))
	if got, want := p.UnplayedSize(), p.BufferedSize()+delay*bytesPerFrame; got != want {
		t.Errorf("after the far report: UnplayedSize() = %d; want %d", got, want)
	}
}

func TestUnplayedSizeCountsTheEndOfTheSourceUntilItIsPlayed(t *testing.T) {
	synctest.Test(t, testUnplayedSizeCountsTheEndOfTheSourceUntilItIsPlayed)
}

func testUnplayedSizeCountsTheEndOfTheSourceUntilItIsPlayed(t *testing.T) {
	m := newMux(t)
	p := newBufferedPlayer(t, m, reportedFrame)
	readFrames(m, reportedFrame)
	// The mux finds the source's end on its next read from it.
	synctest.Wait()
	if p.IsPlaying() {
		t.Fatal("the player plays on after its source is mixed")
	}
	reportPlayed(m)
	if got, want := p.UnplayedSize(), delay*bytesPerFrame; got != want {
		t.Errorf("as the source ends: UnplayedSize() = %d; want %d", got, want)
	}
	time.Sleep(frameTime(delay))
	if got := p.UnplayedSize(); got != 0 {
		t.Errorf("a delay after the source ends: UnplayedSize() = %d; want 0", got)
	}
}

func TestUnplayedSizeDiscardsWhatIsSentBeforeSeek(t *testing.T) {
	synctest.Test(t, testUnplayedSizeDiscardsWhatIsSentBeforeSeek)
}

func testUnplayedSizeDiscardsWhatIsSentBeforeSeek(t *testing.T) {
	m := newMux(t)
	p := newBufferedPlayer(t, m, 4800)
	readFrames(m, reportedFrame)
	reportPlayed(m)
	if _, err := p.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	if got, want := p.UnplayedSize(), p.BufferedSize(); got != want {
		t.Errorf("after Seek: UnplayedSize() = %d; want BufferedSize(), %d", got, want)
	}
}

// A report of the interval before a Seek can arrive after the Seek, as a driver
// reports with a delay. It must not bring back what the Seek discarded.
func TestUnplayedSizeIgnoresAnOldReportAfterSeek(t *testing.T) {
	synctest.Test(t, testUnplayedSizeIgnoresAnOldReportAfterSeek)
}

func testUnplayedSizeIgnoresAnOldReportAfterSeek(t *testing.T) {
	m := newMux(t)
	p := newBufferedPlayer(t, m, 4800)
	readFrames(m, reportedFrame)
	// Frame 0 of the mix is played now, so nothing that is sent is played yet.
	m.SetPlayed(0, time.Now())

	if _, err := p.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	// Let the player read from the new position and fill its buffer.
	synctest.Wait()

	// Nothing is sent after the Seek yet, so only the buffer counts.
	if got, want := p.UnplayedSize(), p.BufferedSize(); got != want {
		t.Fatalf("after Seek: UnplayedSize() = %d; want BufferedSize(), %d", got, want)
	}

	// A report of the old interval arrives late, covering the data that was sent
	// before the Seek. That data is gone, and must not be counted again.
	m.SetPlayed(reportedFrame/2, time.Now())
	if got, want := p.UnplayedSize(), p.BufferedSize(); got != want {
		t.Errorf("after an old report following Seek: UnplayedSize() = %d; want BufferedSize(), %d", got, want)
	}

	// Data sent after the Seek is counted in full: the old report points below
	// where the new data went into the mix.
	readFrames(m, 100)
	if got, want := p.UnplayedSize(), p.BufferedSize()+100*bytesPerFrame; got != want {
		t.Errorf("after mixing after Seek: UnplayedSize() = %d; want BufferedSize() and 100 frames, %d", got, want)
	}
}

func TestUnplayedSizeDiscardsWhatIsSentBeforeReset(t *testing.T) {
	synctest.Test(t, testUnplayedSizeDiscardsWhatIsSentBeforeReset)
}

func testUnplayedSizeDiscardsWhatIsSentBeforeReset(t *testing.T) {
	m := newMux(t)
	p := newBufferedPlayer(t, m, 4800)
	readFrames(m, reportedFrame)
	// Frame 0 of the mix is played now, so all that is sent is unplayed.
	m.SetPlayed(0, time.Now())
	p.Reset()

	// Reset discards the buffer and stops the player, and what was sent before
	// it is not counted, even though the report says it is not played.
	if got := p.UnplayedSize(); got != 0 {
		t.Errorf("after Reset: UnplayedSize() = %d; want 0", got)
	}

	// A report covering the discarded interval does not bring the data back.
	m.SetPlayed(reportedFrame, time.Now())
	if got := p.UnplayedSize(); got != 0 {
		t.Errorf("after a report following Reset: UnplayedSize() = %d; want 0", got)
	}
}

// A report whose time is implausible is taken as unknown, and must not move the
// progress to an absurd value.
func TestUnplayedSizeRejectsImplausibleReportTimes(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   func(now time.Time) time.Time
	}{
		{name: "far future", at: func(now time.Time) time.Time { return now.Add(time.Hour) }},
		{name: "distant past", at: func(now time.Time) time.Time { return now.Add(-time.Hour) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMux(t)
				p := newBufferedPlayer(t, m, 4800)
				readFrames(m, reportedFrame)

				// A valid report says frame 0 is played now.
				m.SetPlayed(0, time.Now())
				allSent := p.BufferedSize() + reportedFrame*bytesPerFrame
				if got := p.UnplayedSize(); got != allSent {
					t.Fatalf("at the valid report: UnplayedSize() = %d; want %d", got, allSent)
				}

				// The implausible report is ignored: what was not played stays
				// unplayed and nothing absurd is inferred.
				m.SetPlayed(1<<40, tc.at(time.Now()))
				if got := p.UnplayedSize(); got != allSent {
					t.Errorf("%s: UnplayedSize() = %d; want %d", tc.name, got, allSent)
				}
			})
		})
	}
}

// A report that extrapolates the played position forward must stay within what
// is mixed, however long the clock has run since the report.
func TestUnplayedSizeNeverExceedsMixed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMux(t)
		p := newBufferedPlayer(t, m, 4800)
		readFrames(m, reportedFrame)
		// Frame 0 is played now and the mix plays at the sample rate, so after
		// the delay the whole mix is played.
		m.SetPlayed(0, time.Now())
		time.Sleep(frameTime(delay + 4800))
		if got := p.UnplayedSize(); got != p.BufferedSize() {
			t.Errorf("long after the report: UnplayedSize() = %d; want BufferedSize(), %d", got, p.BufferedSize())
		}
	})
}

// A report with an absurd frame is clamped to the mix, so it infers no absurd
// progress and never makes the count negative.
func TestUnplayedSizeClampsAnAbsurdFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMux(t)
		p := newBufferedPlayer(t, m, 4800)
		readFrames(m, reportedFrame)
		// The source read 4,800 frames; only reportedFrame went into the mix.
		totalRead := 4800 * bytesPerFrame

		for _, tc := range []struct {
			frame int64
			want  int
		}{
			// A negative frame is taken as 0: nothing is played yet.
			{frame: -1, want: p.BufferedSize() + reportedFrame*bytesPerFrame},
			// A frame past the mix is capped at the mix: all that was sent is
			// played, leaving the buffer.
			{frame: 1 << 40, want: p.BufferedSize()},
			{frame: 1 << 62, want: p.BufferedSize()},
		} {
			m.SetPlayed(tc.frame, time.Now())
			got := p.UnplayedSize()
			if got != tc.want {
				t.Errorf("frame %d: UnplayedSize() = %d; want %d", tc.frame, got, tc.want)
			}
			if got < 0 || got > totalRead {
				t.Errorf("frame %d: UnplayedSize() = %d; want within [0, %d]", tc.frame, got, totalRead)
			}
		}
	})
}

// Pausing and playing again must neither invent nor lose unplayed data.
func TestUnplayedSizeIsKeptAcrossPauseAndPlay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMux(t)
		p := newBufferedPlayer(t, m, 4800)
		readFrames(m, reportedFrame)
		// Frame 0 is played now; none of what is sent is played.
		m.SetPlayed(0, time.Now())
		before := p.UnplayedSize()
		if want := p.BufferedSize() + reportedFrame*bytesPerFrame; before != want {
			t.Fatalf("before PauseAndStopReading: UnplayedSize() = %d; want %d", before, want)
		}

		p.PauseAndStopReading()
		// With no report, the progress is frozen, so stopping and resuming
		// changes nothing: no data is invented or lost.
		m.ClearPlayed()
		for range 3 {
			if got := p.UnplayedSize(); got != before {
				t.Fatalf("while stopped: UnplayedSize() = %d; want %d", got, before)
			}
		}
		p.Play()
		if got := p.UnplayedSize(); got != before {
			t.Errorf("after Play: UnplayedSize() = %d; want %d", got, before)
		}
	})
}

// countingReader is a source of silence that counts the bytes it has read, so a
// test can bound UnplayedSize by what the player has read from its source.
type countingReader struct {
	read atomic.Int64

	m   sync.Mutex
	pos int64
}

func (r *countingReader) Read(buf []byte) (int, error) {
	clear(buf)

	r.m.Lock()
	r.pos += int64(len(buf))
	r.m.Unlock()

	// Count before returning: by the time the data is buffered or mixed, the
	// count includes it.
	r.read.Add(int64(len(buf)))
	return len(buf), nil
}

func (r *countingReader) Seek(offset int64, whence int) (int64, error) {
	r.m.Lock()
	defer r.m.Unlock()

	switch whence {
	case io.SeekStart:
		r.pos = offset
	case io.SeekCurrent:
		r.pos += offset
	case io.SeekEnd:
		// The end is never reached: the source is endless.
		r.pos = math.MaxInt64
	}
	return r.pos, nil
}

// TestUnplayedSizeInvariantsUnderConcurrency drives a player while a mixer, a
// driver, and control calls run at once, and checks that UnplayedSize is always
// within the bounds the API promises.
//
// The mux's ReadFloat32s is the only mixer, as the audio driver is: the other
// goroutines read UnplayedSize, report and clear the played position, and pause
// and resume the player.
func TestUnplayedSizeInvariantsUnderConcurrency(t *testing.T) {
	m := mux.New(48000, 2, mux.FormatFloat32LE)
	defer func() {
		m.Stop()
		time.Sleep(time.Second)
	}()

	src := &countingReader{}
	p := m.NewPlayer(src)
	p.SetBufferSize(4096)
	p.Play()

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// The mixer reads the players as a driver would, sending their data out.
	wg.Go(func() {
		buf := make([]float32, 256)
		for {
			select {
			case <-stop:
				return
			default:
			}
			m.ReadFloat32s(buf)
			runtime.Gosched()
		}
	})

	// The driver reports and clears its position, including out-of-range times
	// that must be taken as unknown.
	wg.Go(func() {
		var frame int64
		for {
			select {
			case <-stop:
				return
			default:
			}
			now := time.Now()
			switch frame % 5 {
			case 0:
				m.SetPlayed(frame, now.Add(frameTime(256)))
			case 1:
				m.SetPlayed(frame, now.Add(-3*time.Second)) // Too old.
			case 2:
				m.SetPlayed(frame, now.Add(3*time.Second)) // Too far ahead.
			case 3:
				m.ClearPlayed()
			default:
				m.SetPlayed(frame, now)
			}
			frame += 64
			time.Sleep(50 * time.Microsecond)
		}
	})

	// Controls stop and resume the player, and seek and reset it.
	wg.Go(func() {
		var n int
		for {
			select {
			case <-stop:
				return
			default:
			}
			switch n % 4 {
			case 0:
				p.PauseAndStopReading()
			case 1:
				p.Play()
			case 2:
				if _, err := p.Seek(0, io.SeekStart); err != nil {
					t.Error(err)
					return
				}
				p.Play()
			case 3:
				p.Reset()
				p.Play()
			}
			n++
			time.Sleep(100 * time.Microsecond)
		}
	})

	// Readers check the invariants while everything else runs.
	var readers sync.WaitGroup
	for range 2 {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				// The count after UnplayedSize bounds it, as the source counts a
				// read before its data can be buffered or mixed.
				unplayed := p.UnplayedSize()
				read := src.read.Load()
				if unplayed < 0 {
					t.Errorf("UnplayedSize() = %d; want a non-negative value", unplayed)
					return
				}
				if int64(unplayed) > read {
					t.Errorf("UnplayedSize() = %d; want at most the %d bytes read from the source", unplayed, read)
					return
				}
			}
		})
	}

	time.Sleep(300 * time.Millisecond)
	close(stop)
	wg.Wait()
	readers.Wait()

	// The player must still be usable and consistent after the run.
	p.PauseAndStopReading()
	unplayed, read := p.UnplayedSize(), src.read.Load()
	if unplayed < 0 || int64(unplayed) > read {
		t.Errorf("after the run: UnplayedSize() = %d; want within [0, %d]", unplayed, read)
	}
	if err := p.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}
