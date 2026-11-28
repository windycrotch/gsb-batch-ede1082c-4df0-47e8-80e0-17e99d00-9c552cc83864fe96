package player

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dhulihan/grump/library"
	"github.com/faiface/beep"
	"github.com/faiface/beep/effects"
	"github.com/faiface/beep/flac"
	"github.com/faiface/beep/mp3"
	"github.com/faiface/beep/speaker"
	"github.com/faiface/beep/vorbis"
	"github.com/faiface/beep/wav"
	log "github.com/sirupsen/logrus"
)

var (
	// playMu serializes calls to Play so that only one streamer is ever
	// installed into the speaker at a time.
	playMu sync.Mutex

	speakerInitialized = false

	// currentPanel is the audio panel that is currently installed in the
	// speaker. It is used to release the previous stream before a new one is
	// started, so that a skipped track can never keep producing sound.
	currentPanel *audioPanel

	prevSampleRate beep.SampleRate
)

const (
	// beep quality to use for playing audio
	quality = 4
)

var (
	// maxSampleRate is used for resampling various audio formats. We also set
	// the sample rate of the speaker to this, so it essentially controls the
	// maximum quality of files played by BeepAudioPlayer.
	maxSampleRate beep.SampleRate = 44100
)

// BeepAudioPlayer is an audio player implementation that uses beep
type BeepAudioPlayer struct{}

// BeepController manages playing audio.
//
// TODO: make this an interface. this is fine for now since we're only using
// beep our audio player.
type BeepController struct {
	audioPanel *audioPanel
	path       string
	done       chan (bool)
}

// audioPanel is the audio panel for the controller
type audioPanel struct {
	sampleRate beep.SampleRate
	ctrl       *beep.Ctrl
	resampler  *beep.Resampler
	volume     *effects.Volume
	streamer   beep.StreamSeekCloser

	// finished is set as soon as playback is stopped, either by the user or
	// because the stream ran out. Once set the panel stops feeding samples,
	// which guarantees the old track goes silent even if its callback fires
	// after a new track has already started.
	finished atomic.Bool

	closeOnce sync.Once
}

// Stream implements beep.Streamer. It is the single place that decides whether
// this panel is still allowed to produce audio.
func (p *audioPanel) Stream(samples [][2]float64) (int, bool) {
	if p.finished.Load() {
		p.closeStreamer()
		return 0, false
	}
	return p.volume.Stream(samples)
}

// Err implements beep.Streamer.
func (p *audioPanel) Err() error {
	if p.finished.Load() {
		return nil
	}
	return p.volume.Err()
}

// closeStreamer releases the underlying decoder exactly once.
func (p *audioPanel) closeStreamer() {
	if p.streamer == nil {
		return
	}
	p.closeOnce.Do(func() {
		log.Trace("closing audioPanel streamer")
		_ = p.streamer.Close()
	})
}

// newAudioPanel creates a new audio panel.
//
// count - number of times to repeat the track
func newAudioPanel(sampleRate beep.SampleRate, streamer beep.StreamSeekCloser, count int) *audioPanel {
	ctrl := &beep.Ctrl{Streamer: beep.Loop(count, streamer)}

	log.WithFields(log.Fields{
		"src": sampleRate,
		"dst": maxSampleRate,
	}).Debug("resampling")

	resampler := beep.Resample(quality, sampleRate, maxSampleRate, ctrl)

	volume := &effects.Volume{Streamer: resampler, Base: 2}
	return &audioPanel{
		sampleRate: sampleRate,
		ctrl:       ctrl,
		resampler:  resampler,
		volume:     volume,
		streamer:   streamer,
	}
}

// NewBeepAudioPlayer --
func NewBeepAudioPlayer() (*BeepAudioPlayer, error) {
	bmp := BeepAudioPlayer{}
	return &bmp, nil
}

// Play a track and return a controller that lets you perform changes to a running track.
func (bmp *BeepAudioPlayer) Play(track library.Track, repeat bool) (AudioController, error) {
	c := BeepController{
		path: track.Path,
		done: make(chan (bool)),
	}

	f, err := os.Open(track.Path)
	if err != nil {
		return nil, err
	}
	// do not close file io, this should get freed up when we close the streamer
	//defer f.Close()

	var s beep.StreamSeekCloser
	var format beep.Format

	switch track.FileType {
	case "MP3":
		s, format, err = mp3.Decode(f)
		if err != nil {
			f.Close()
			return nil, err
		}
	case "FLAC":
		s, format, err = flac.Decode(f)
		if err != nil {
			f.Close()
			return nil, err
		}
	case "OGG":
		s, format, err = vorbis.Decode(f)
		if err != nil {
			f.Close()
			return nil, err
		}
	case "WAV":
		s, format, err = wav.Decode(f)
		if err != nil {
			f.Close()
			return nil, err
		}
	default:
		f.Close()
		return nil, fmt.Errorf("unsupported file type [%s]", track.FileType)
	}

	// number of times to repeat the track
	count := 1
	if repeat {
		count = -1
	}

	playMu.Lock()
	defer playMu.Unlock()

	if !speakerInitialized {
		log.WithField("sampleRate", format.SampleRate).Debug("init speaker")
		speaker.Init(maxSampleRate, format.SampleRate.N(time.Second/30))
		speakerInitialized = true
	}

	c.audioPanel = newAudioPanel(format.SampleRate, s, count)

	// Silence and release any panel that is still installed before adding the
	// new one. Doing this under the speaker lock means the audio thread can not
	// be streaming the old panel while we tear it down.
	speaker.Lock()
	if currentPanel != nil {
		currentPanel.finished.Store(true)
		currentPanel.closeStreamer()
	}
	speaker.Unlock()

	// WARNING: speaker.Play is async
	speaker.Play(beep.Seq(c.audioPanel, beep.Callback(func() {
		log.WithField("path", track.Path).Trace("streamer callback firing")
		// This callback runs on the audio thread with the speaker lock already
		// held, so it must not try to take that lock again.
		c.stopFromAudioThread()
	})))
	currentPanel = c.audioPanel

	return &c, nil
}

// Done returns a done channel
func (c *BeepController) Done() chan (bool) {
	return c.done
}

// PlayState returns the current state of playing audio.
func (c *BeepController) PlayState() (PlayState, error) {
	if c.audioPanel == nil {
		return PlayState{Finished: true}, nil
	}

	speaker.Lock()
	defer speaker.Unlock()

	if c.audioPanel.finished.Load() {
		return PlayState{Finished: true}, nil
	}

	streamer := c.audioPanel.streamer
	length := streamer.Len()
	p := streamer.Position()
	position := c.audioPanel.sampleRate.D(p)
	lengthDuration := c.audioPanel.sampleRate.D(length)
	percentageComplete := float32(0)
	if length > 0 {
		percentageComplete = float32(p) / float32(length)
	}
	volume := c.audioPanel.volume.Volume
	speed := c.audioPanel.resampler.Ratio()

	positionStatus := fmt.Sprintf("%v / %v", position.Round(time.Second), lengthDuration.Round(time.Second))
	volumeStatus := fmt.Sprintf("%.1f", volume)
	speedStatus := fmt.Sprintf("%.3fx", speed)

	prog := PlayState{
		Progress: percentageComplete,
		Position: positionStatus,
		Volume:   volumeStatus,
		Speed:    speedStatus,
		Finished: false,
	}
	return prog, nil
}

// PauseToggle pauses/unpauses audio. Returns true if currently paused, false if unpaused.
func (c *BeepController) PauseToggle() bool {
	speaker.Lock()
	defer speaker.Unlock()

	if c.audioPanel == nil {
		return false
	}
	c.audioPanel.ctrl.Paused = !c.audioPanel.ctrl.Paused
	return c.audioPanel.ctrl.Paused
}

// Paused returns current pause state
func (c *BeepController) Paused() bool {
	speaker.Lock()
	defer speaker.Unlock()

	if c.audioPanel == nil {
		return false
	}
	return c.audioPanel.ctrl.Paused
}

// VolumeUp the playing track
func (c *BeepController) VolumeUp() {
	speaker.Lock()
	defer speaker.Unlock()

	if c.audioPanel == nil {
		return
	}
	c.audioPanel.volume.Volume += 0.1
}

// VolumeDown the playing track
func (c *BeepController) VolumeDown() {
	speaker.Lock()
	defer speaker.Unlock()

	if c.audioPanel == nil {
		return
	}
	c.audioPanel.volume.Volume -= 0.1
}

// SpeedUp increases speed
func (c *BeepController) SpeedUp() {
	speaker.Lock()
	defer speaker.Unlock()

	if c.audioPanel == nil {
		return
	}
	c.audioPanel.resampler.SetRatio(c.audioPanel.resampler.Ratio() * 16 / 15)
}

// SpeedDown slows down speed
func (c *BeepController) SpeedDown() {
	speaker.Lock()
	defer speaker.Unlock()

	if c.audioPanel == nil {
		return
	}
	c.audioPanel.resampler.SetRatio(c.audioPanel.resampler.Ratio() * 15 / 16)
}

// SeekForward moves progress forward
func (c *BeepController) SeekForward() error {
	speaker.Lock()
	defer speaker.Unlock()

	if c.audioPanel == nil {
		return nil
	}

	newPos := c.audioPanel.streamer.Position()
	newPos += c.audioPanel.sampleRate.N(time.Second * SeekSecs)
	if newPos < 0 {
		newPos = 0
	}
	if newPos >= c.audioPanel.streamer.Len() {
		newPos = c.audioPanel.streamer.Len() - SeekSecs
	}
	if newPos < 0 {
		newPos = 0
	}
	if err := c.audioPanel.streamer.Seek(newPos); err != nil {
		return fmt.Errorf("could not seek to new position [%d]: %s", newPos, err)
	}
	return nil
}

// SeekBackward moves progress backward
func (c *BeepController) SeekBackward() error {
	speaker.Lock()
	defer speaker.Unlock()

	if c.audioPanel == nil {
		return nil
	}

	newPos := c.audioPanel.streamer.Position()
	newPos -= c.audioPanel.sampleRate.N(time.Second * SeekSecs)
	if newPos < 0 {
		newPos = 0
	}
	if newPos >= c.audioPanel.streamer.Len() {
		newPos = c.audioPanel.streamer.Len() - 1
	}
	if newPos < 0 {
		newPos = 0
	}
	if err := c.audioPanel.streamer.Seek(newPos); err != nil {
		return fmt.Errorf("could not seek to new position [%d]: %s", newPos, err)
	}
	return nil
}

// Stop stops playback immediately and releases the decoder. It is safe to call
// multiple times and from any goroutine.
//
// The audio thread invokes beep callbacks while holding the speaker lock, so
// Stop takes that lock before touching the panel; that serializes it against a
// stream in progress. The flag is flipped before the lock so a callback that is
// already inside Stream stops producing on its next call without waiting.
func (c *BeepController) Stop() {
	if c.audioPanel == nil {
		return
	}

	c.audioPanel.finished.Store(true)

	speaker.Lock()
	c.audioPanel.closeStreamer()
	speaker.Unlock()
}

// stopFromAudioThread is used by the beep completion callback. The speaker lock
// is already held by the audio thread there, so it must not take it again.
func (c *BeepController) stopFromAudioThread() {
	if c.audioPanel == nil {
		return
	}
	c.audioPanel.finished.Store(true)
	c.audioPanel.closeStreamer()
}
