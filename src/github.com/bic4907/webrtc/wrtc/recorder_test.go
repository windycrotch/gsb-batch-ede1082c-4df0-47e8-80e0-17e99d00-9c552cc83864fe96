package wrtc

import (
	"errors"
	"sync"
	"testing"

	"github.com/pion/rtp"
)

// fakeRecorder is the controllable storage adapter required by the
// acceptance criteria: tests can make Start fail, count every call, and
// assert that no write ever reaches a closed or never-started adapter.
type fakeRecorder struct {
	mu sync.Mutex

	startErr error

	startCalls int
	closeCalls int
	opusWrites int
	vp8Writes  int
	closed     bool
	started    bool

	// writeAfterClose counts Push calls that reached the adapter while it
	// was closed. The lifecycle wrapper must keep this at zero.
	writeAfterClose int

	// pushErr, when set, is returned from successful pushes to exercise
	// error propagation without breaking the lifecycle contract.
	pushErr error
}

func (f *fakeRecorder) Start() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startCalls++
	if f.startErr != nil {
		return f.startErr
	}
	f.started = true
	return nil
}

func (f *fakeRecorder) PushOpus(packet *rtp.Packet) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || !f.started {
		f.writeAfterClose++
		return ErrRecorderClosed
	}
	f.opusWrites++
	return f.pushErr
}

func (f *fakeRecorder) PushVP8(packet *rtp.Packet) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || !f.started {
		f.writeAfterClose++
		return ErrRecorderClosed
	}
	f.vp8Writes++
	return f.pushErr
}

func (f *fakeRecorder) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeCalls++
	f.closed = true
	return nil
}

func (f *fakeRecorder) Closed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakeRecorder) snapshot() (start, close, opus, vp8, afterClose int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.startCalls, f.closeCalls, f.opusWrites, f.vp8Writes, f.writeAfterClose
}

func samplePacket() *rtp.Packet {
	return &rtp.Packet{
		Header:  rtp.Header{PayloadType: 96, SSRC: 1, SequenceNumber: 1},
		Payload: []byte{0x90, 0x01, 0x02},
	}
}

// A normal lifecycle starts once, accepts packets and closes exactly once.
func TestRecorderLifecycleHappyPath(t *testing.T) {
	fake := &fakeRecorder{}
	r := newRecorderLifecycle(fake)

	if err := r.PushOpus(samplePacket()); err != nil {
		t.Fatalf("first PushOpus should start and succeed, got %v", err)
	}
	if err := r.PushVP8(samplePacket()); err != nil {
		t.Fatalf("first PushVP8 should succeed, got %v", err)
	}
	if err := r.PushOpus(samplePacket()); err != nil {
		t.Fatalf("second PushOpus should succeed, got %v", err)
	}

	if err := r.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	starts, closes, opus, vp8, afterClose := fake.snapshot()
	if starts != 1 {
		t.Errorf("Start calls = %d, want 1", starts)
	}
	if closes != 1 {
		t.Errorf("Close calls = %d, want 1", closes)
	}
	if opus != 2 || vp8 != 1 {
		t.Errorf("write counts opus=%d vp8=%d, want 2 and 1", opus, vp8)
	}
	if afterClose != 0 {
		t.Errorf("adapter saw %d writes while closed, want 0", afterClose)
	}
	if !r.Closed() {
		t.Error("recorder should report closed")
	}
}

// Close must be idempotent regardless of how many sources trigger it.
func TestRecorderCloseIdempotent(t *testing.T) {
	fake := &fakeRecorder{}
	r := newRecorderLifecycle(fake)

	if err := r.PushVP8(samplePacket()); err != nil {
		t.Fatalf("PushVP8 failed: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = r.Close()
		}()
	}
	wg.Wait()
	// Repeated serial closes are no-ops too.
	_ = r.Close()
	_ = r.Close()

	if _, closes, _, _, _ := fake.snapshot(); closes != 1 {
		t.Errorf("adapter Close calls = %d, want exactly 1", closes)
	}
}

// After Close every push is rejected before it reaches the adapter.
func TestRecorderRejectsWritesAfterClose(t *testing.T) {
	fake := &fakeRecorder{}
	r := newRecorderLifecycle(fake)

	if err := r.PushOpus(samplePacket()); err != nil {
		t.Fatalf("PushOpus failed: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	for i := 0; i < 10; i++ {
		if err := r.PushOpus(samplePacket()); !errors.Is(err, ErrRecorderClosed) {
			t.Errorf("PushOpus after close: err = %v, want ErrRecorderClosed", err)
		}
		if err := r.PushVP8(samplePacket()); !errors.Is(err, ErrRecorderClosed) {
			t.Errorf("PushVP8 after close: err = %v, want ErrRecorderClosed", err)
		}
	}

	_, closes, _, _, afterClose := fake.snapshot()
	if closes != 1 {
		t.Errorf("adapter Close calls = %d, want 1", closes)
	}
	if afterClose != 0 {
		t.Errorf("adapter received %d writes after close; wrapper must block all", afterClose)
	}
}

// A Start failure must not leave a half-initialized recorder: the adapter is
// sealed and every subsequent push fails without ever touching a writer.
func TestRecorderStartFailureLeavesNoHalfState(t *testing.T) {
	startErr := errors.New("simulated ffmpeg spawn failure")
	fake := &fakeRecorder{startErr: startErr}
	r := newRecorderLifecycle(fake)

	for i := 0; i < 5; i++ {
		if err := r.PushOpus(samplePacket()); !errors.Is(err, ErrRecorderClosed) {
			t.Errorf("PushOpus after failed start: err = %v, want ErrRecorderClosed", err)
		}
		if err := r.PushVP8(samplePacket()); !errors.Is(err, ErrRecorderClosed) {
			t.Errorf("PushVP8 after failed start: err = %v, want ErrRecorderClosed", err)
		}
	}

	// Explicit Start reports the underlying failure and stays sealed.
	if err := r.Start(); !errors.Is(err, startErr) {
		t.Errorf("explicit Start err = %v, want %v", err, startErr)
	}

	// Closing a failed recorder must not invoke adapter Close again beyond
	// the internal cleanup performed when Start failed.
	_ = r.Close()
	_ = r.Close()

	starts, closes, opus, vp8, afterClose := fake.snapshot()
	if starts != 1 {
		t.Errorf("Start calls = %d, want 1 (no retries after failure)", starts)
	}
	if closes != 1 {
		t.Errorf("adapter Close calls = %d, want 1 (failure cleanup)", closes)
	}
	if opus != 0 || vp8 != 0 {
		t.Errorf("failed recorder accepted writes opus=%d vp8=%d, want 0", opus, vp8)
	}
	if afterClose != 0 {
		t.Errorf("adapter saw %d writes in failed state, want 0", afterClose)
	}
	if !r.Closed() {
		t.Error("failed-start recorder should report closed")
	}
}

// Concurrent pushes racing Close must never produce an adapter write on a
// closed writer.
func TestRecorderConcurrentPushAndClose(t *testing.T) {
	fake := &fakeRecorder{}
	r := newRecorderLifecycle(fake)

	// Force the adapter to start so Close has real storage to finalize;
	// otherwise a Close that wins the race correctly skips the adapter
	// close (there is nothing to finalize when Start never ran).
	if err := r.PushOpus(samplePacket()); err != nil {
		t.Fatalf("initial push failed: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = r.PushOpus(samplePacket())
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = r.PushVP8(samplePacket())
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.Close()
	}()
	wg.Wait()

	_, closes, _, _, afterClose := fake.snapshot()
	if closes != 1 {
		t.Errorf("adapter Close calls = %d, want 1", closes)
	}
	if afterClose != 0 {
		t.Errorf("adapter saw %d writes after close under concurrency, want 0", afterClose)
	}
}

// A recorder that is closed before ever receiving a packet must not start the
// adapter and later pushes must all be rejected.
func TestRecorderCloseBeforeStartSkipsAdapter(t *testing.T) {
	fake := &fakeRecorder{}
	r := newRecorderLifecycle(fake)

	_ = r.Close()
	for i := 0; i < 5; i++ {
		if err := r.PushOpus(samplePacket()); !errors.Is(err, ErrRecorderClosed) {
			t.Errorf("PushOpus = %v, want ErrRecorderClosed", err)
		}
	}

	starts, closes, _, _, afterClose := fake.snapshot()
	if starts != 0 {
		t.Errorf("Start calls = %d, want 0 (never started)", starts)
	}
	if closes != 0 {
		t.Errorf("adapter Close calls = %d, want 0 (nothing to finalize)", closes)
	}
	if afterClose != 0 {
		t.Errorf("adapter saw %d writes, want 0", afterClose)
	}
}

// NewRecorder honors the injected factory so the websocket-level tests can
// drive failure scenarios through the real broadcaster construction path.
func TestNewRecorderUsesFactory(t *testing.T) {
	fake := &fakeRecorder{}
	prev := SetRecorderFactory(func(b *Broadcaster) Recorder { return fake })
	defer SetRecorderFactory(prev)

	b := &Broadcaster{}
	r := NewRecorder(b)
	if err := r.PushOpus(samplePacket()); err != nil {
		t.Fatalf("injected recorder push failed: %v", err)
	}
	if starts, _, _, _, _ := fake.snapshot(); starts != 1 {
		t.Errorf("injected adapter Start calls = %d, want 1", starts)
	}
}
