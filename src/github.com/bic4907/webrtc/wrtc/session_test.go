package wrtc

import (
	"sync"
	"testing"

	"github.com/bic4907/webrtc/common"
)

// Broadcaster.Close must run the whole teardown (recorder finalization and
// OnClosed notification) exactly once under concurrent timeout/disconnect
// events.
func TestBroadcasterCloseIdempotent(t *testing.T) {
	fake := &fakeRecorder{}
	var notifyCount int
	var notifyMu sync.Mutex

	b := &Broadcaster{
		BroadcastId:      "room_user",
		BroadcastChannel: make(chan common.BroadcastChunk, 1),
		Recorder:         newRecorderLifecycle(fake),
		OnClosed: func(closed *Broadcaster) {
			notifyMu.Lock()
			notifyCount++
			notifyMu.Unlock()
		},
	}

	if err := b.Recorder.PushOpus(samplePacket()); err != nil {
		t.Fatalf("recorder push failed: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.Close()
		}()
	}
	wg.Wait()

	if !b.Closed() {
		t.Error("broadcaster should report closed")
	}
	if notifyCount != 1 {
		t.Errorf("OnClosed fired %d times, want exactly 1", notifyCount)
	}
	if _, closes, _, _, _ := fake.snapshot(); closes != 1 {
		t.Errorf("recorder Close calls = %d, want exactly 1", closes)
	}
	if !b.Recorder.Closed() {
		t.Error("recorder should be finalized after broadcaster close")
	}
}

// Subscriber.Close is idempotent and safe without a peer connection.
func TestSubscriberCloseIdempotent(t *testing.T) {
	s := &Subscriber{BroadcastId: "room_user", Receiver: make(chan common.BroadcastChunk, 1)}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.Close()
		}()
	}
	wg.Wait()

	if !s.Closed() {
		t.Error("subscriber should report closed after Close")
	}
	// A second wave must remain a no-op.
	s.Close()
}
