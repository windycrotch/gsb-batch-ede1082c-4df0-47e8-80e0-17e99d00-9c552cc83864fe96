package player

import (
	"sync"
	"testing"

	"github.com/faiface/beep"
	"github.com/stretchr/testify/require"
)

// fakeStreamer is a StreamSeekCloser that yields a fixed number of samples and
// records whether it was closed.
type fakeStreamer struct {
	mu       sync.Mutex
	length   int
	pos      int
	closed   bool
	samples  int
	seekable bool
}

func newFakeStreamer(length int) *fakeStreamer {
	return &fakeStreamer{length: length}
}

func (f *fakeStreamer) Stream(samples [][2]float64) (int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.closed || f.pos >= f.length {
		return 0, false
	}

	n := len(samples)
	if remaining := f.length - f.pos; n > remaining {
		n = remaining
	}
	// emit a constant non-zero sample so "still audible" is observable
	for i := 0; i < n; i++ {
		samples[i] = [2]float64{0.5, 0.5}
	}
	f.pos += n
	f.samples += n
	return n, true
}

func (f *fakeStreamer) Err() error { return nil }

func (f *fakeStreamer) Len() int { return f.length }

func (f *fakeStreamer) Position() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pos
}

func (f *fakeStreamer) Seek(p int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pos = p
	return nil
}

func (f *fakeStreamer) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeStreamer) Closed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func drain(t *testing.T, s beep.Streamer, frames int) int {
	t.Helper()
	buf := make([][2]float64, frames)
	n, _ := s.Stream(buf)
	return n
}

// TestAudioPanelStopsProducingAfterStop proves that once a controller is
// stopped, its panel goes silent on the very next stream and releases its
// decoder, so an old track can never keep sounding alongside a new one.
func TestAudioPanelStopsProducingAfterStop(t *testing.T) {
	fs := newFakeStreamer(10000)
	panel := newAudioPanel(44100, fs, 1)
	c := &BeepController{audioPanel: panel}

	require.Equal(t, 512, drain(t, panel, 512))

	c.Stop()
	require.True(t, fs.Closed(), "Stop must release the decoder")

	n := drain(t, panel, 512)
	require.Zero(t, n, "a stopped panel must not produce any more samples")

	ps, err := c.PlayState()
	require.NoError(t, err)
	require.True(t, ps.Finished, "a stopped controller reports finished")
}

// TestTwoPanelsOnlyOneIsAudible mimics a skip: the old panel is stopped while a
// new one starts. Reading them one after the other, only the new one yields
// audio.
func TestTwoPanelsOnlyOneIsAudible(t *testing.T) {
	oldFS := newFakeStreamer(10000)
	oldPanel := newAudioPanel(44100, oldFS, 1)
	oldCtrl := &BeepController{audioPanel: oldPanel}

	oldCtrl.Stop()

	newFS := newFakeStreamer(10000)
	newPanel := newAudioPanel(44100, newFS, 1)

	require.Zero(t, drain(t, oldPanel, 512), "old panel must be silent")
	require.Equal(t, 512, drain(t, newPanel, 512), "new panel must be audible")
}

// TestStopIsIdempotent ensures repeated Stop calls (e.g. user stop racing with
// the natural-end callback) only release the decoder once and never panic.
func TestStopIsIdempotent(t *testing.T) {
	fs := newFakeStreamer(10000)
	panel := newAudioPanel(44100, fs, 1)
	c := &BeepController{audioPanel: panel}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Stop()
		}()
	}
	wg.Wait()

	require.True(t, fs.Closed())
	require.Zero(t, drain(t, panel, 512))
}

// TestPlayStateHandlesEmptyPanel makes sure querying a controller that was
// never given a panel (e.g. a failed Play) does not panic.
func TestPlayStateHandlesEmptyPanel(t *testing.T) {
	c := &BeepController{}
	ps, err := c.PlayState()
	require.NoError(t, err)
	require.True(t, ps.Finished)
}
