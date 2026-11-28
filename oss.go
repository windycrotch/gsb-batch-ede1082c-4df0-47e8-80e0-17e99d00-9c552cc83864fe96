// Package oss provides access to OSS (Open Sound System) audio interface.
package oss

import (
	"errors"
	"fmt"
	"os"
	"sync"
)

// ErrNotPlayback is returned by Write when the device was not opened for playback.
var ErrNotPlayback = errors.New("oss: device not opened for playback")

// ErrNotCapture is returned by Read when the device was not opened for recording.
var ErrNotCapture = errors.New("oss: device not opened for recording")

// ErrClosed is returned by every operation performed after Close has released
// the device. It lets callers tell "the device was closed" apart from a real
// hardware failure, and guarantees no operation ever touches a closed file
// descriptor (whose number may already have been reused).
var ErrClosed = errors.New("oss: device is closed")

// ErrInvalidBufferSize is returned by SetBufferSize when the requested fragment
// count or fragment size selector is outside the range the driver accepts.
var ErrInvalidBufferSize = errors.New("oss: invalid buffer size")

// ErrNoSuchControl is returned by Mixer operations for a control that the
// device does not expose. It is distinct from a genuine (0,0) volume reading.
var ErrNoSuchControl = errors.New("oss: mixer control not available")

const (
	// minFragments is the smallest fragment count accepted by DSP_SETFRAGMENT.
	minFragments = 2
	// maxFragments is the largest fragment count accepted by DSP_SETFRAGMENT;
	// the value is carried in the high 15 bits of the argument.
	maxFragments = 0x7fff
	// maxFragSize is the largest fragment size selector that still fits in the
	// low 16 bits of the DSP_SETFRAGMENT argument. Anything above it would
	// overflow into the fragment-count field and be silently reinterpreted.
	maxFragSize = 0xffff
)

// Audio represents an audio device.
//
// The playing and recording flags are the single observable source of truth for
// the device state. They are guarded by mu and are only ever changed as part of
// an operation that also issues (or has just issued) the matching hardware
// command, so concurrent callers never observe a flag that disagrees with the
// most recent successful or failed operation. Every exported method holds mu for
// the duration of the hardware access, which also makes Close atomic with
// respect to any in-flight operation: once Close has returned, no call can reach
// the (now closed) file descriptor again.
type Audio struct {
	file *os.File
	mode int

	mu        sync.Mutex
	playing   bool
	recording bool
	closed    bool
}

// canPlay reports whether the device was opened with a playback direction.
func (a *Audio) canPlay() bool {
	return a.mode != os.O_RDONLY
}

// canRecord reports whether the device was opened with a recording direction.
func (a *Audio) canRecord() bool {
	return a.mode != os.O_WRONLY
}

func audioPath(path []string) string {
	var devPath string
	if env := os.Getenv("OSS_AUDIODEV"); env != "" {
		devPath = env
	}
	if env := os.Getenv("AUDIODEV"); env != "" {
		devPath = env
	}
	if len(path) > 0 {
		devPath = path[0]
	}
	if devPath == "" {
		devPath = "/dev/dsp"
	}

	return devPath
}

func openAudio(mode int, path []string) (*Audio, error) {
	file, err := os.OpenFile(audioPath(path), mode, 0664)
	if err != nil {
		return nil, err
	}

	if mode == os.O_RDWR {
		if _, err := ioctl(file.Fd(), sndctlDspSetduplex, 0); err != nil {
			file.Close()
			return nil, err
		}
	}

	return &Audio{file: file, mode: mode}, nil
}

// OpenAudio opens the audio device for playback.
func OpenAudio(path ...string) (*Audio, error) {
	return openAudio(os.O_WRONLY, path)
}

// OpenCapture opens the audio device for recording.
func OpenCapture(path ...string) (*Audio, error) {
	return openAudio(os.O_RDONLY, path)
}

// OpenDuplex opens the audio device for simultaneous playback and recording.
func OpenDuplex(path ...string) (*Audio, error) {
	return openAudio(os.O_RDWR, path)
}

// Close closes the audio device.
//
// After Close returns, every other method reports ErrClosed and never touches
// the underlying file descriptor again. Calling Close twice also reports
// ErrClosed.
func (a *Audio) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return ErrClosed
	}
	a.closed = true
	a.playing = false
	a.recording = false

	return a.file.Close()
}

// Caps returns the capability mask of an audio device.
func (a *Audio) Caps() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return 0, ErrClosed
	}

	return ioctl(a.file.Fd(), sndctlDspGetcaps, 0)
}

// IsCap checks if capability is supported.
func (a *Audio) IsCap(c Cap) (bool, error) {
	caps, err := a.Caps()
	if err != nil {
		return false, err
	}

	return caps&int(c) != 0, nil
}

// Formats returns the supported formats mask.
func (a *Audio) Formats() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return 0, ErrClosed
	}

	return ioctl(a.file.Fd(), sndctlDspGetfmts, 0)
}

// IsFormat checks if format is supported.
func (a *Audio) IsFormat(format Format) (bool, error) {
	formats, err := a.Formats()
	if err != nil {
		return false, err
	}

	return formats&int(format) != 0, nil
}

// Playing checks if audio is playing.
//
// The value always reflects the most recent playback operation: it becomes true
// after a successful Start or Write and false after Reset, Close, or a failed
// Start or Write.
func (a *Audio) Playing() bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.playing
}

// Recording checks if audio is being recorded.
//
// The value always reflects the most recent capture operation: it becomes true
// after a successful Start or Read and false after Reset, Close, or a failed
// Start or Read.
func (a *Audio) Recording() bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.recording
}

// Nonblock forces non-blocking mode regardless of the O_NONBLOCK file mode flag.
func (a *Audio) Nonblock() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return 0, ErrClosed
	}

	return ioctl(a.file.Fd(), sndctlDspNonblock, 0)
}

// Format sets the audio format.
func (a *Audio) Format(format Format) (Format, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return 0, ErrClosed
	}

	value, err := ioctl(a.file.Fd(), sndctlDspSetfmt, int(format))

	return Format(value), err
}

// Samplerate sets the audio samplerate (speed).
//
// In some cases it's not possible to support the samplerate requested.
// In that case the nearest possible sampling rate will be used.
func (a *Audio) Samplerate(samplerate int) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return 0, ErrClosed
	}

	return ioctl(a.file.Fd(), sndctlDspSpeed, samplerate)
}

// Channels sets the number of audio channels.
//
// The returned value may be different from the one requested.
func (a *Audio) Channels(channels int) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return 0, ErrClosed
	}

	return ioctl(a.file.Fd(), sndctlDspChannels, channels)
}

// SetBufferSize sets the buffer size hint.
// This call just sets the size hint, there is no guarantee that the requested size gets used.
//
// fragments is the maximum number of fragments to be allocated. It must be between 2 and 0x7fff (unlimited).
// The actual number of fragments may be less than requested if there is not enough memory available.
//
// fragsize is the fragment size selector, i.e. for selector N the size is 1<<N. It must be between 0 and 65535.
//
// Out-of-range values are rejected with ErrInvalidBufferSize instead of being
// silently truncated into a different, still "successful" request.
func (a *Audio) SetBufferSize(fragments, fragsize int) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return ErrClosed
	}

	if fragments < minFragments || fragments > maxFragments {
		return fmt.Errorf("%w: fragments %d out of range [%d, %d]", ErrInvalidBufferSize, fragments, minFragments, maxFragments)
	}
	if fragsize < 0 || fragsize > maxFragSize {
		return fmt.Errorf("%w: fragsize selector %d out of range [0, %d]", ErrInvalidBufferSize, fragsize, maxFragSize)
	}

	arg := (fragments << 16) | fragsize
	_, err := ioctl(a.file.Fd(), sndctlDspSetfragment, arg)

	return err
}

// BufferSize returns the capacity of the buffer that matches the open direction.
//
// For a playback (write-only) or duplex device this is the output buffer; for a
// capture (read-only) device it is the input buffer, so the recorded buffer is
// never reported as the playback buffer.
func (a *Audio) BufferSize() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return 0, ErrClosed
	}

	req := sndctlDspGetospace
	if !a.canPlay() {
		req = sndctlDspGetispace
	}

	info, err := ioctlI(a.file.Fd(), req)
	if err != nil {
		return 0, err
	}

	return int(info.fragstotal * info.fragsize), nil
}

// RecordedBufferSize returns the number of bytes that can be read from the device.
func (a *Audio) RecordedBufferSize() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return 0, ErrClosed
	}

	info, err := ioctlI(a.file.Fd(), sndctlDspGetispace)
	if err != nil {
		return 0, err
	}

	return int(info.bytes), nil
}

// UnplayedBufferSize returns the size of buffer that is not yet played.
func (a *Audio) UnplayedBufferSize() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return 0, ErrClosed
	}

	info, err := ioctlI(a.file.Fd(), sndctlDspGetospace)
	if err != nil {
		return 0, err
	}

	return int(info.fragstotal*info.fragsize - info.bytes), nil
}

// Delay returns the playback buffering delay.
//
// This call tells how long it's going to take before the next sample to be written gets played by the hardware.
// The delay is returned in bytes, it can be converted to seconds by dividing it by:
//
//	samplerate*channels*sampleSizeInBytes.
func (a *Audio) Delay() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return 0, ErrClosed
	}

	return ioctl(a.file.Fd(), sndctlDspGetodelay, 0)
}

// Start starts audio playback and/or recording, depending on how the device was opened.
//
// Note that the Write and Read calls will automatically start the actual operation.
//
// The trigger word is always computed from scratch from the open mode, so
// repeated calls cannot accumulate trigger bits. On failure the playback and
// recording flags are left false, which is the clean state Start can be retried
// from.
func (a *Audio) Start() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return ErrClosed
	}

	var trigger int
	if a.canRecord() {
		trigger |= pcmEnableInput
	}
	if a.canPlay() {
		trigger |= pcmEnableOutput
	}

	if _, err := ioctl(a.file.Fd(), sndctlDspSettrigger, trigger); err != nil {
		a.playing = false
		a.recording = false

		return err
	}

	a.playing = a.canPlay()
	a.recording = a.canRecord()

	return nil
}

// Write queues one audio buffer to the hardware.
//
// A successful write means the hardware is playing, so Playing becomes true; a
// failed write means it is not, so Playing becomes false and the caller can Start
// again.
func (a *Audio) Write(b []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return 0, ErrClosed
	}
	if !a.canPlay() {
		return 0, ErrNotPlayback
	}

	n, err := a.file.Write(b)
	if err != nil {
		a.playing = false

		return n, err
	}

	a.playing = true

	return n, nil
}

// Read reads one audio buffer from the hardware.
//
// A successful read means the hardware is capturing, so Recording becomes true;
// a failed read means it is not, so Recording becomes false and the caller can
// Start again.
func (a *Audio) Read(b []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return 0, ErrClosed
	}
	if !a.canRecord() {
		return 0, ErrNotCapture
	}

	n, err := a.file.Read(b)
	if err != nil {
		a.recording = false

		return n, err
	}

	a.recording = true

	return n, nil
}

// Post tells the driver to start playing buffered samples immediately without
// waiting for the buffer to fill, for example after a pause or between segments.
func (a *Audio) Post() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return ErrClosed
	}

	_, err := ioctl(a.file.Fd(), sndctlDspPost, 0)

	return err
}

// Reset aborts audio playback operation.
//
// There is no need to use this call after opening the device.
// The Open operation automatically initializes the device.
//
// Reset always leaves the device in the clean, idle state: whatever the outcome
// of the underlying ioctls, Playing and Recording are false afterwards and Start
// can be called again. If a step fails that error is still returned to the
// caller.
func (a *Audio) Reset() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return ErrClosed
	}

	a.playing = false
	a.recording = false

	_, resetErr := ioctl(a.file.Fd(), sndctlDspReset, 0)

	// Clear the trigger word even when the reset failed so no stale trigger bits
	// are left behind; this is what makes a later Start reach the hardware.
	_, triggerErr := ioctl(a.file.Fd(), sndctlDspSettrigger, 0)

	if resetErr != nil {
		return resetErr
	}

	return triggerErr
}

// Sync can be used to wait until all samples written to the audio device have been played.
//
// The sync operation will always cause a more or less noticeable pause or click in the output.
// It is recommended to output few samples of silence before and after making this call.
//
// Closing the device will perform the sync operation automatically so using this ioctl call
// is unnecessary before calling Close.
func (a *Audio) Sync() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return ErrClosed
	}

	_, err := ioctl(a.file.Fd(), sndctlDspSync, 0)

	return err
}

// Mixer represents mixer device.
type Mixer struct {
	file   *os.File
	mu     sync.Mutex
	closed bool
}

// OpenMixer opens the mixer device.
func OpenMixer(path ...string) (*Mixer, error) {
	dev := &Mixer{}

	var devPath string
	env := os.Getenv("OSS_MIXERDEV")
	if env != "" {
		devPath = env
	}
	env = os.Getenv("MIXERDEV")
	if env != "" {
		devPath = env
	}
	if len(path) > 0 {
		devPath = path[0]
	}
	if devPath == "" {
		devPath = "/dev/mixer"
	}

	file, err := os.OpenFile(devPath, os.O_RDWR, 0664)
	if err != nil {
		return nil, err
	}

	dev.file = file

	return dev, nil
}

// Close closes the mixer device.
//
// After Close returns, every other method reports ErrClosed.
func (m *Mixer) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return ErrClosed
	}
	m.closed = true

	return m.file.Close()
}

// Controls returns a bitmask specifying all available mixer controls.
//
// To determine if, for example, mixer supports a PCM control:
//
//	if controls & (1 << int(oss.SoundMixerPcm)) != 0 { // true
func (m *Mixer) Controls() (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return 0, ErrClosed
	}

	return ioctl(m.file.Fd(), soundMixerReadDevmask, 0)
}

// IsControl checks if control exists.
func (m *Mixer) IsControl(control Control) (bool, error) {
	controls, err := m.Controls()
	if err != nil {
		return false, err
	}

	return controls&(1<<int(control)) != 0, nil
}

// requireControl verifies, while mu is held, that the device exposes control.
//
// It returns ErrNoSuchControl when the device's devmask query succeeds and does
// not contain the control, so callers get a distinguishable error instead of a
// bogus (0, 0, nil) reading. A failing devmask query is propagated rather than
// swallowed, so a real device error is never mistaken for a missing control.
func (m *Mixer) requireControl(control Control) error {
	controls, err := ioctl(m.file.Fd(), soundMixerReadDevmask, 0)
	if err != nil {
		return err
	}

	if controls&(1<<int(control)) == 0 {
		return fmt.Errorf("%w: %s", ErrNoSuchControl, control)
	}

	return nil
}

// SetVolume sets the volume for a given mixer control.
//
// A control the device does not provide is reported as ErrNoSuchControl rather
// than as a successful write of zero.
func (m *Mixer) SetVolume(control Control, leftVol, rightVol int) (int, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return 0, 0, ErrClosed
	}

	if err := m.requireControl(control); err != nil {
		return 0, 0, err
	}

	volume := (rightVol << 8) | leftVol

	value, err := ioctl(m.file.Fd(), soundMixerWrite(control), volume)
	if err != nil {
		return 0, 0, err
	}

	left := value & 0xff
	right := (value & 0xff00) >> 8

	return left, right, nil
}

// Volume returns the volume of a given mixer control.
//
// A control the device does not provide is reported as ErrNoSuchControl rather
// than as a (0, 0, nil) reading.
func (m *Mixer) Volume(control Control) (int, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return 0, 0, ErrClosed
	}

	if err := m.requireControl(control); err != nil {
		return 0, 0, err
	}

	value, err := ioctl(m.file.Fd(), soundMixerRead(control), 0)
	if err != nil {
		return 0, 0, err
	}

	left := value & 0xff
	right := (value & 0xff00) >> 8

	return left, right, nil
}
