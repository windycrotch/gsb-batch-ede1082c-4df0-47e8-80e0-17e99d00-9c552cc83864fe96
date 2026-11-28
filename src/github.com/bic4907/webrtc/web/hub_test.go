package web

import (
	"sync"
	"testing"
	"time"

	"github.com/bic4907/webrtc/common"
	"github.com/bic4907/webrtc/wrtc"
	"github.com/google/uuid"
	"github.com/pion/rtp"
)

func newTestBroadcaster(id string) *wrtc.Broadcaster {
	uid, _ := uuid.NewRandom()
	return &wrtc.Broadcaster{
		Uid:              uid,
		BroadcastId:      id,
		BroadcastChannel: make(chan common.BroadcastChunk, 8),
		MessageChannel:   make(chan []byte, 8),
		IsBroadcasted:    true,
	}
}

func newTestSubscriber(id string) *wrtc.Subscriber {
	uid, _ := uuid.NewRandom()
	return &wrtc.Subscriber{
		Uid:            uid,
		BroadcastId:    id,
		Receiver:       make(chan common.BroadcastChunk, 64),
		MessageChannel: make(chan []byte, 16),
	}
}

// Only one broadcaster session can be active in a room at any time.
func TestRoomSingleActiveBroadcaster(t *testing.T) {
	h := NewHub()
	const room = "room1_user1"

	b1 := newTestBroadcaster(room)
	h.RegisterBroadcaster(b1)
	if got := h.GetBroadcaster(room); got != b1 {
		t.Fatalf("active broadcaster = %v, want b1", got)
	}

	b2 := newTestBroadcaster(room)
	h.ReplaceBroadcaster(b2)
	if got := h.GetBroadcaster(room); got != b2 {
		t.Fatalf("active broadcaster after replace = %v, want b2", got)
	}
	if !b1.Closed() {
		t.Error("replaced session b1 must be closed")
	}
	if b2.Closed() {
		t.Error("new session b2 must remain open")
	}

	// The stale session's late teardown event must not evict the new one or
	// notify subscribers again.
	h.UnregisterBroadcaster(b1)
	if got := h.GetBroadcaster(room); got != b2 {
		t.Fatalf("stale unregister evicted the active session; got %v", got)
	}
}

// A subscriber that leaves must be removed and stop receiving media; a
// broadcaster coming online later must not negotiate with the gone
// subscriber.
func TestSubscriberLeavesBeforeBroadcasterOnline(t *testing.T) {
	h := NewHub()
	const room = "room2_user1"

	sub := newTestSubscriber(room)
	h.AddSubscriber(sub)

	// Repeated unsubscribe is a no-op and must not panic.
	h.RemoveSubscriber(sub)
	h.RemoveSubscriber(sub)

	if !sub.Closed() {
		t.Error("removed subscriber should be closed")
	}

	b := newTestBroadcaster(room)
	h.RegisterBroadcaster(b)

	// Simulate first media: a waiting-then-left subscriber must not receive
	// an offer on its message channel.
	h.BroadcastChunk(common.BroadcastChunk{BroadcastId: room})

	select {
	case msg := <-sub.MessageChannel:
		t.Fatalf("gone subscriber received an offer: %s", msg)
	case <-time.After(50 * time.Millisecond):
	}
}

// Media fan-out only reaches subscribers still in the room.
func TestBroadcastOnlyDeliversToActiveSubscribers(t *testing.T) {
	h := NewHub()
	const room = "room3_user1"

	b := newTestBroadcaster(room)
	h.RegisterBroadcaster(b)

	s1 := newTestSubscriber(room)
	s2 := newTestSubscriber(room)
	h.AddSubscriber(s1)
	h.AddSubscriber(s2)
	h.RemoveSubscriber(s2)

	chunk := common.BroadcastChunk{BroadcastId: room}
	for i := 0; i < 5; i++ {
		h.BroadcastChunk(chunk)
	}

	if got := len(s1.Receiver); got != 5 {
		t.Errorf("active subscriber received %d chunks, want 5", got)
	}
	if got := len(s2.Receiver); got != 0 {
		t.Errorf("removed subscriber received %d chunks, want 0", got)
	}
}

// When the broadcaster disconnects, each subscriber gets exactly one exit
// notification; duplicate disconnect events change nothing.
func TestBroadcasterExitNotifiesOnce(t *testing.T) {
	h := NewHub()
	const room = "room4_user1"

	audio, video := newRemoteTracks(t)
	b := newTestBroadcaster(room)
	b.AudioTrack = audio
	b.VideoTrack = video
	h.RegisterBroadcaster(b)

	subs := make([]*wrtc.Subscriber, 3)
	peers := make([]*subscriberPeer, 3)
	for i := range subs {
		peers[i] = newSubscriberPeer(t)
		subs[i] = newTestSubscriber(room)
		// The hub drives the server-side peer; the paired client peer
		// answers every offer like a real browser.
		subs[i].Pc = peers[i].serverPC
		h.AddSubscriber(subs[i])
	}

	// First media attaches every subscriber once.
	h.BroadcastChunk(common.BroadcastChunk{BroadcastId: room})
	for i, s := range subs {
		if got := len(s.MessageChannel); got != 1 {
			t.Fatalf("subscriber %d got %d enter offers, want 1", i, got)
		}
		if !s.Attached {
			t.Fatalf("subscriber %d should be attached", i)
		}
		peers[i].answerSignalingMessage(t, s.MessageChannel, "remoteOffer")
	}

	// First real disconnect.
	h.UnregisterBroadcaster(b)
	// Duplicate/stale disconnect events must be no-ops.
	h.UnregisterBroadcaster(b)
	b.Close()

	for i, s := range subs {
		if got := len(s.MessageChannel); got != 1 {
			t.Errorf("subscriber %d has %d queued messages after exit, want 1 (the exit offer)", i, got)
		}
		// The queued message must be a valid broadcasterExited offer.
		peers[i].answerSignalingMessage(t, s.MessageChannel, "broadcasterExited")
		if s.Attached {
			t.Errorf("subscriber %d still marked attached after exit", i)
		}
		// No further notifications may ever arrive.
		if queued := drainSignalingMessages(s.MessageChannel); len(queued) != 0 {
			t.Errorf("subscriber %d received %d unexpected extra notifications", i, len(queued))
		}
	}
}

// On a duplicate-push replacement subscribers end up related only to the new
// session: the old session is closed, its recorder finalized, and the new
// session's first packet drives a single fresh negotiation.
func TestReplacementMovesSubscribersToNewSession(t *testing.T) {
	h := NewHub()
	const room = "room5_user1"

	audio, video := newRemoteTracks(t)
	old := newTestBroadcaster(room)
	old.AudioTrack = audio
	old.VideoTrack = video
	h.RegisterBroadcaster(old)

	peer := newSubscriberPeer(t)
	sub := newTestSubscriber(room)
	sub.Pc = peer.serverPC
	h.AddSubscriber(sub)
	h.BroadcastChunk(common.BroadcastChunk{BroadcastId: room})
	if got := len(sub.MessageChannel); got != 1 {
		t.Fatalf("initial attach produced %d offers, want 1", got)
	}
	// Answer the first offer so both peers return to stable.
	peer.answerSignalingMessage(t, sub.MessageChannel, "remoteOffer")

	next := newTestBroadcaster(room)
	next.AudioTrack = audio
	next.VideoTrack = video
	next.IsBroadcasted = false
	h.ReplaceBroadcaster(next)

	if !old.Closed() {
		t.Error("old session must be closed after replacement")
	}
	if h.GetBroadcaster(room) != next {
		t.Fatal("room must point at the replacement session")
	}
	if sub.Attached {
		t.Error("subscriber must be detached from the old session")
	}

	// First packet of the new session: exactly one fresh offer.
	h.BroadcastChunk(common.BroadcastChunk{BroadcastId: room})
	if got := len(sub.MessageChannel); got != 1 {
		t.Errorf("subscriber has %d queued offers after replacement, want 1", got)
	}
	peer.answerSignalingMessage(t, sub.MessageChannel, "remoteOffer")

	// Old session teardown arriving late must not notify anyone again.
	h.UnregisterBroadcaster(old)
	if queued := drainSignalingMessages(sub.MessageChannel); len(queued) != 0 {
		t.Errorf("stale old-session teardown produced %d extra notifications", len(queued))
	}
}

// Concurrent leaves and media fan-out must keep the room list consistent.
func TestConcurrentLeavesAndFanout(t *testing.T) {
	h := NewHub()
	const room = "room6_user1"

	b := newTestBroadcaster(room)
	h.RegisterBroadcaster(b)

	const n = 20
	subs := make([]*wrtc.Subscriber, n)
	for i := range subs {
		subs[i] = newTestSubscriber(room)
		h.AddSubscriber(subs[i])
	}

	var wg sync.WaitGroup
	for i := range subs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			h.RemoveSubscriber(subs[idx])
		}(i)
	}
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.BroadcastChunk(common.BroadcastChunk{BroadcastId: room})
		}()
	}
	wg.Wait()

	// Every subscriber is gone; further fan-out must not block or panic.
	for i := 0; i < 5; i++ {
		h.BroadcastChunk(common.BroadcastChunk{BroadcastId: room})
	}
	for i, s := range subs {
		if !s.Closed() {
			t.Errorf("subscriber %d not closed after concurrent removal", i)
		}
	}
}

// countRecorder is a Recorder adapter that records lifecycle calls, used to
// prove a replaced session finalizes its recording exactly once.
type countRecorder struct {
	mu         sync.Mutex
	startCalls int
	closeCalls int
	closed     bool
}

func (c *countRecorder) Start() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.startCalls++
	return nil
}
func (c *countRecorder) PushOpus(*rtp.Packet) error { return nil }
func (c *countRecorder) PushVP8(*rtp.Packet) error  { return nil }
func (c *countRecorder) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeCalls++
	c.closed = true
	return nil
}
func (c *countRecorder) Closed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}
func (c *countRecorder) counts() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.startCalls, c.closeCalls
}

// On duplicate-push replacement the old session's recorder must be finalized
// exactly once even though replacement, the old connection's read-failure
// cleanup and any timeout all converge on the same Close.
func TestReplacementFinalizesOldRecorderOnce(t *testing.T) {
	h := NewHub()
	const room = "room7_user1"

	old := newTestBroadcaster(room)
	rec := &countRecorder{}
	old.Recorder = wrtc.NewLifecycleRecorderForTest(rec)
	if err := old.Recorder.PushOpus(&rtp.Packet{}); err != nil {
		t.Fatalf("seed push: %v", err)
	}
	h.RegisterBroadcaster(old)

	next := newTestBroadcaster(room)
	h.ReplaceBroadcaster(next)

	// Repeated teardown triggers from every possible source.
	old.Close()
	h.UnregisterBroadcaster(old)
	old.Close()

	starts, closes := rec.counts()
	if starts != 1 {
		t.Errorf("Start calls = %d, want 1", starts)
	}
	if closes != 1 {
		t.Errorf("recorder Close calls = %d, want exactly 1 after replacement", closes)
	}
}
