package oss

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// ossBehaviorStub is an in-memory replacement for the raw ioctl syscalls. It records
// every request so tests can assert both the state transitions and which
// hardware command was (or was not) issued.
type ossBehaviorStub struct {
	mu sync.Mutex

	reqs    []uint
	vals    []int
	iReqs   []uint
	errOn   map[uint]error
	ospace  audioBufInfo
	ispace  audioBufInfo
	devmask int
	volume  int
}

func (s *ossBehaviorStub) record(req uint, val int) {
	s.mu.Lock()
	s.reqs = append(s.reqs, req)
	s.vals = append(s.vals, val)
	s.mu.Unlock()
}

func (s *ossBehaviorStub) ioctl(_ uintptr, req uint, val int) (int, error) {
	s.record(req, val)
	if err, ok := s.errOn[req]; ok {
		return 0, err
	}
	switch req {
	case soundMixerReadDevmask:
		return s.devmask, nil
	case soundMixerRead(SoundMixerVolume):
		return s.volume, nil
	}

	return 0, nil
}

func (s *ossBehaviorStub) ioctlI(_ uintptr, req uint) (audioBufInfo, error) {
	s.mu.Lock()
	s.iReqs = append(s.iReqs, req)
	s.mu.Unlock()
	if err, ok := s.errOn[req]; ok {
		return audioBufInfo{}, err
	}
	switch req {
	case sndctlDspGetospace:
		return s.ospace, nil
	case sndctlDspGetispace:
		return s.ispace, nil
	}

	return audioBufInfo{}, nil
}

func (s *ossBehaviorStub) countReq(req uint) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := 0
	for _, r := range s.reqs {
		if r == req {
			n++
		}
	}

	return n
}

func (s *ossBehaviorStub) lastIReq() (uint, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.iReqs) == 0 {
		return 0, false
	}

	return s.iReqs[len(s.iReqs)-1], true
}

// installOSSBehaviorStub swaps the package-level ioctl functions for the duration of the
// test. Tests using it must not run in parallel.
func installOSSBehaviorStub(t *testing.T, s *ossBehaviorStub) {
	t.Helper()
	if s.errOn == nil {
		s.errOn = map[uint]error{}
	}

	oldIoctl, oldIoctlI := ioctl, ioctlI
	ioctl, ioctlI = s.ioctl, s.ioctlI

	t.Cleanup(func() {
		ioctl, ioctlI = oldIoctl, oldIoctlI
	})
}

// ossBehaviorTempDevice returns the path of an existing temporary file usable as a device
// node for openAudio.
func ossBehaviorTempDevice(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dsp")
	if err := os.WriteFile(path, nil, 0664); err != nil {
		t.Fatalf("create temp device: %v", err)
	}

	return path
}

func openOSSBehaviorAudio(t *testing.T, s *ossBehaviorStub, mode int) *Audio {
	t.Helper()
	installOSSBehaviorStub(t, s)

	dev, err := openAudio(mode, []string{ossBehaviorTempDevice(t)})
	if err != nil {
		t.Fatalf("openAudio: %v", err)
	}

	return dev
}

// TestBehaviorStartResetStartDuplex covers A1: a successful Start reflects the open
// direction, Reset clears both flags, and Start can be retried afterwards.
func TestBehaviorStartResetStartDuplex(t *testing.T) {
	s := &ossBehaviorStub{}
	dev := openOSSBehaviorAudio(t, s, os.O_RDWR)
	defer dev.Close()

	if err := dev.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !dev.Playing() || !dev.Recording() {
		t.Fatalf("after Start: playing=%v recording=%v, want true/true", dev.Playing(), dev.Recording())
	}

	if err := dev.Reset(); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if dev.Playing() || dev.Recording() {
		t.Fatalf("after Reset: playing=%v recording=%v, want false/false", dev.Playing(), dev.Recording())
	}
	// Reset must clear the trigger word so no stale trigger survives.
	if got := s.countReq(sndctlDspSettrigger); got == 0 {
		t.Fatalf("Reset did not issue SETTRIGGER 0")
	}

	if err := dev.Start(); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	if !dev.Playing() || !dev.Recording() {
		t.Fatalf("after second Start: playing=%v recording=%v, want true/true", dev.Playing(), dev.Recording())
	}
}

// TestBehaviorStartFailureLeavesCleanState covers the failure half of A1: a failed Start
// leaves the flags false and Start can be retried successfully.
func TestBehaviorStartFailureLeavesCleanState(t *testing.T) {
	s := &ossBehaviorStub{errOn: map[uint]error{}}
	s.errOn[sndctlDspSettrigger] = errors.New("trigger failed")
	dev := openOSSBehaviorAudio(t, s, os.O_WRONLY)
	defer dev.Close()

	if err := dev.Start(); err == nil {
		t.Fatal("Start: got nil, want error")
	}
	if dev.Playing() || dev.Recording() {
		t.Fatalf("after failed Start: playing=%v recording=%v, want false/false", dev.Playing(), dev.Recording())
	}

	delete(s.errOn, sndctlDspSettrigger)
	if err := dev.Start(); err != nil {
		t.Fatalf("retry Start: %v", err)
	}
	if !dev.Playing() {
		t.Fatal("after retried Start: playing=false, want true")
	}
}

// TestBehaviorWritePlaybackFlag covers the Write half of the state contract: success
// means the hardware is playing, failure means it is not.
func TestBehaviorWritePlaybackFlag(t *testing.T) {
	s := &ossBehaviorStub{}
	dev := openOSSBehaviorAudio(t, s, os.O_WRONLY)
	defer dev.Close()

	if _, err := dev.Write([]byte{1, 2, 3, 4}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if !dev.Playing() {
		t.Fatal("after successful Write: playing=false, want true")
	}

	// Force a write failure by backing the Audio with a read-only descriptor.
	roPath := ossBehaviorTempDevice(t)
	f, err := os.OpenFile(roPath, os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("open read-only: %v", err)
	}
	bad := &Audio{file: f, mode: os.O_WRONLY, playing: true}
	if _, err := bad.Write([]byte{1}); err == nil {
		t.Fatal("Write on read-only fd: got nil, want error")
	}
	if bad.Playing() {
		t.Fatal("after failed Write: playing=true, want false")
	}
	f.Close()
}

// TestBehaviorReadRecordingFlag covers the Read half of the state contract.
func TestBehaviorReadRecordingFlag(t *testing.T) {
	s := &ossBehaviorStub{}
	path := ossBehaviorTempDevice(t)
	if err := os.WriteFile(path, []byte{1, 2, 3, 4}, 0664); err != nil {
		t.Fatalf("seed data: %v", err)
	}
	installOSSBehaviorStub(t, s)

	dev, err := openAudio(os.O_RDONLY, []string{path})
	if err != nil {
		t.Fatalf("openAudio: %v", err)
	}
	defer dev.Close()

	buf := make([]byte, 4)
	if _, err := dev.Read(buf); err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !dev.Recording() {
		t.Fatal("after successful Read: recording=false, want true")
	}

	// Force a read failure via a read-only Audio backed by a write-only fd.
	woPath := ossBehaviorTempDevice(t)
	f, err := os.OpenFile(woPath, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open write-only: %v", err)
	}
	bad := &Audio{file: f, mode: os.O_RDONLY, recording: true}
	if _, err := bad.Read(buf); err == nil {
		t.Fatal("Read on write-only fd: got nil, want error")
	}
	if bad.Recording() {
		t.Fatal("after failed Read: recording=true, want false")
	}
	f.Close()
}

// TestBehaviorClosedDeviceRejectsAllOperations covers A3 and A8: every operation after
// Close reports ErrClosed and never touches the closed descriptor.
func TestBehaviorClosedDeviceRejectsAllOperations(t *testing.T) {
	s := &ossBehaviorStub{}
	dev := openOSSBehaviorAudio(t, s, os.O_RDWR)

	if err := dev.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if dev.Playing() || dev.Recording() {
		t.Fatal("after Close: flags not cleared")
	}

	errCalls := map[string]func() error{
		"Start":              dev.Start,
		"Reset":              dev.Reset,
		"Post":               dev.Post,
		"Sync":               dev.Sync,
		"SetBufferSize":      func() error { return dev.SetBufferSize(2, 2) },
		"BufferSize":         func() error { _, err := dev.BufferSize(); return err },
		"RecordedBufferSize": func() error { _, err := dev.RecordedBufferSize(); return err },
		"UnplayedBufferSize": func() error { _, err := dev.UnplayedBufferSize(); return err },
		"Delay":              func() error { _, err := dev.Delay(); return err },
		"Caps":               func() error { _, err := dev.Caps(); return err },
		"Formats":            func() error { _, err := dev.Formats(); return err },
		"Nonblock":           func() error { _, err := dev.Nonblock(); return err },
		"Format":             func() error { _, err := dev.Format(AfmtS16Le); return err },
		"Samplerate":         func() error { _, err := dev.Samplerate(44100); return err },
		"Channels":           func() error { _, err := dev.Channels(2); return err },
	}
	for name, call := range errCalls {
		if err := call(); !errors.Is(err, ErrClosed) {
			t.Errorf("%s after Close: got %v, want ErrClosed", name, err)
		}
	}

	if _, err := dev.Write([]byte{1}); !errors.Is(err, ErrClosed) {
		t.Errorf("Write after Close: got %v, want ErrClosed", err)
	}
	if _, err := dev.Read([]byte{1}); !errors.Is(err, ErrClosed) {
		t.Errorf("Read after Close: got %v, want ErrClosed", err)
	}
	if err := dev.Close(); !errors.Is(err, ErrClosed) {
		t.Errorf("second Close: got %v, want ErrClosed", err)
	}
}

// TestBehaviorSetBufferSizeBounds covers A4: out-of-range fragment counts or selectors
// are rejected before any SETFRAGMENT request is issued.
func TestBehaviorSetBufferSizeBounds(t *testing.T) {
	s := &ossBehaviorStub{}
	dev := openOSSBehaviorAudio(t, s, os.O_WRONLY)
	defer dev.Close()

	invalid := []struct {
		fragments, fragsize int
	}{
		{0, 2},
		{1, 2},
		{maxFragments + 1, 2},
		{2, -1},
		{2, maxFragSize + 1},
	}
	for _, c := range invalid {
		if err := dev.SetBufferSize(c.fragments, c.fragsize); !errors.Is(err, ErrInvalidBufferSize) {
			t.Errorf("SetBufferSize(%d, %d): got %v, want ErrInvalidBufferSize", c.fragments, c.fragsize, err)
		}
	}
	if n := s.countReq(sndctlDspSetfragment); n != 0 {
		t.Fatalf("invalid SetBufferSize issued %d SETFRAGMENT calls, want 0", n)
	}

	valid := []struct {
		fragments, fragsize int
	}{
		{minFragments, 2},
		{maxFragments, maxFragSize},
	}
	for _, c := range valid {
		if err := dev.SetBufferSize(c.fragments, c.fragsize); err != nil {
			t.Errorf("SetBufferSize(%d, %d): %v", c.fragments, c.fragsize, err)
		}
	}
	if n := s.countReq(sndctlDspSetfragment); n != len(valid) {
		t.Fatalf("valid SetBufferSize issued %d SETFRAGMENT calls, want %d", n, len(valid))
	}
}

// TestBehaviorBufferSizeDirection covers A5: the request issued by BufferSize matches the
// open direction so the recording buffer is never reported as the playback one.
func TestBehaviorBufferSizeDirection(t *testing.T) {
	cases := []struct {
		name string
		mode int
		want uint
	}{
		{"capture", os.O_RDONLY, sndctlDspGetispace},
		{"playback", os.O_WRONLY, sndctlDspGetospace},
		{"duplex", os.O_RDWR, sndctlDspGetospace},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &ossBehaviorStub{
				ospace: audioBufInfo{fragstotal: 4, fragsize: 1024},
				ispace: audioBufInfo{fragstotal: 8, fragsize: 512},
			}
			dev := openOSSBehaviorAudio(t, s, c.mode)
			defer dev.Close()

			if _, err := dev.BufferSize(); err != nil {
				t.Fatalf("BufferSize: %v", err)
			}
			got, ok := s.lastIReq()
			if !ok {
				t.Fatal("BufferSize issued no buffer query")
			}
			if got != c.want {
				t.Errorf("BufferSize request = %#x, want %#x", got, c.want)
			}
		})
	}
}

// TestBehaviorMixerMissingControl covers A6: a control the device does not expose yields
// ErrNoSuchControl instead of a successful (0, 0) reading.
func TestBehaviorMixerMissingControl(t *testing.T) {
	s := &ossBehaviorStub{devmask: 0}
	installOSSBehaviorStub(t, s)

	mix, err := OpenMixer(ossBehaviorTempDevice(t))
	if err != nil {
		t.Fatalf("OpenMixer: %v", err)
	}
	defer mix.Close()

	if _, _, err := mix.Volume(SoundMixerVolume); !errors.Is(err, ErrNoSuchControl) {
		t.Errorf("Volume on missing control: got %v, want ErrNoSuchControl", err)
	}
	if _, _, err := mix.SetVolume(SoundMixerVolume, 10, 10); !errors.Is(err, ErrNoSuchControl) {
		t.Errorf("SetVolume on missing control: got %v, want ErrNoSuchControl", err)
	}
}

// TestBehaviorMixerPresentControl verifies the positive path is not broken by the
// control-existence check.
func TestBehaviorMixerPresentControl(t *testing.T) {
	s := &ossBehaviorStub{
		devmask: 1 << int(SoundMixerVolume),
		volume:  0x2a2a,
	}
	installOSSBehaviorStub(t, s)

	mix, err := OpenMixer(ossBehaviorTempDevice(t))
	if err != nil {
		t.Fatalf("OpenMixer: %v", err)
	}
	defer mix.Close()

	left, right, err := mix.Volume(SoundMixerVolume)
	if err != nil {
		t.Fatalf("Volume: %v", err)
	}
	if left != 0x2a || right != 0x2a {
		t.Errorf("Volume = %d,%d, want 42,42", left, right)
	}
}

// TestBehaviorConcurrentWriteReset exercises A2: Write and Reset racing must not produce
// a data race, and the state must converge to idle after a final Reset.
func TestBehaviorConcurrentWriteReset(t *testing.T) {
	s := &ossBehaviorStub{}
	dev := openOSSBehaviorAudio(t, s, os.O_WRONLY)
	defer dev.Close()

	var wg sync.WaitGroup
	stop := make(chan struct{})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				dev.Write([]byte{1, 2, 3, 4})
			}
		}
	}()

	for i := 0; i < 200; i++ {
		if err := dev.Reset(); err != nil {
			t.Errorf("Reset: %v", err)
		}
	}
	close(stop)
	wg.Wait()

	if err := dev.Reset(); err != nil {
		t.Fatalf("final Reset: %v", err)
	}
	if dev.Playing() {
		t.Fatal("after final Reset: playing=true, want false")
	}
}

// TestBehaviorConcurrentCloseQuery exercises A8: Close racing with buffer queries never
// panics, and once Close returns every query reports ErrClosed.
func TestBehaviorConcurrentCloseQuery(t *testing.T) {
	s := &ossBehaviorStub{}
	dev := openOSSBehaviorAudio(t, s, os.O_WRONLY)

	var wg sync.WaitGroup
	stop := make(chan struct{})

	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					dev.BufferSize()
					dev.Delay()
					dev.Playing()
				}
			}
		}()
	}

	if err := dev.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	close(stop)
	wg.Wait()

	if _, err := dev.BufferSize(); !errors.Is(err, ErrClosed) {
		t.Errorf("BufferSize after Close: got %v, want ErrClosed", err)
	}
	if _, err := dev.Delay(); !errors.Is(err, ErrClosed) {
		t.Errorf("Delay after Close: got %v, want ErrClosed", err)
	}
}
