package web

import (
	"container/list"
	"encoding/json"
	"log"
	"sync"

	"github.com/bic4907/webrtc/common"
	"github.com/bic4907/webrtc/wrtc"
	"github.com/pion/webrtc/v3"
)

// room holds the mutable state of one broadcast room. Every mutation and
// every read that must be consistent (broadcaster replacement, subscriber
// attach/detach, media fan-out snapshot) happens while holding roomMu.
type room struct {
	roomMu      sync.Mutex
	broadcaster *wrtc.Broadcaster
	subscribers *list.List
}

// Hub keeps one room per broadcast id. The hub itself is only a registry:
// all per-room invariants are enforced inside room under its lock, so the
// requirements "one active broadcaster session per room" and "one active
// session per subscriber" hold even when events arrive concurrently.
type Hub struct {
	mu    sync.RWMutex
	rooms map[string]*room
}

func NewHub() *Hub {
	return &Hub{rooms: map[string]*room{}}
}

// getOrCreateRoom returns the room for id, creating it under the hub lock.
func (h *Hub) getOrCreateRoom(id string) *room {
	h.mu.RLock()
	r, ok := h.rooms[id]
	h.mu.RUnlock()
	if ok {
		return r
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if r, ok = h.rooms[id]; ok {
		return r
	}
	r = &room{subscribers: list.New()}
	h.rooms[id] = r
	return r
}

func (h *Hub) getRoom(id string) *room {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.rooms[id]
}

// Run is retained for service wiring. All hub operations are now direct,
// lock-protected method calls, so there is no event loop to pump; Run blocks
// until the process exits and keeps the goroutine contract stable.
func (h *Hub) Run() {
	select {}
}

// RegisterBroadcaster installs a freshly negotiated broadcaster session and
// wires its one-shot teardown callback. Duplicate-push replacement goes
// through ReplaceBroadcaster instead.
func (h *Hub) RegisterBroadcaster(b *wrtc.Broadcaster) {
	r := h.getOrCreateRoom(b.BroadcastId)

	r.roomMu.Lock()
	existing := r.broadcaster
	if existing != nil && existing != b {
		// Defensive: never allow two live sessions in the same room. The
		// normal duplicate-push path calls ReplaceBroadcaster before this.
		r.roomMu.Unlock()
		log.Printf("[%s] unexpected live session while registering %s", b.Uid.String(), b.BroadcastId)
		existing.Close()
		r.roomMu.Lock()
	}
	r.broadcaster = b
	r.roomMu.Unlock()

	// Fire exactly once when the session ends for any reason. The callback
	// only enqueues hub work; Close() may be invoked from media goroutines.
	b.OnClosed = func(closed *wrtc.Broadcaster) {
		h.UnregisterBroadcaster(closed)
	}
	log.Printf("[%s] Broadcast registered - %s", b.Uid.String(), b.BroadcastId)
}

// ReplaceBroadcaster atomically evicts an old broadcaster session and
// installs the replacement. Subscribers keep their room membership but their
// media relationship is moved: detach from the old session once, and the new
// session attaches when its first media packet arrives.
//
// Returns the previous session (already closed) or nil.
func (h *Hub) ReplaceBroadcaster(next *wrtc.Broadcaster) *wrtc.Broadcaster {
	r := h.getOrCreateRoom(next.BroadcastId)

	r.roomMu.Lock()
	prev := r.broadcaster
	r.broadcaster = next
	// A replacement always counts as a not-yet-entered session: existing
	// subscribers must renegotiate against the new tracks once its first
	// media packet arrives, never against the old session's tracks.
	next.IsBroadcasted = false
	subs := snapshotSubscribers(r)
	r.roomMu.Unlock()

	if prev != nil && prev != next {
		log.Printf("[%s] Replacing broadcaster session for %s", next.Uid.String(), next.BroadcastId)
		// Detach subscribers from the OLD session before closing it, so the
		// old session's teardown cannot fan out a second exit notification
		// and no subscriber keeps a media relationship with two sessions.
		h.detachAll(prev, subs)
		// Closing the old session finalizes its recording once and stops
		// its media loops. Its OnClosed callback will call
		// UnregisterBroadcaster, which the room identity check makes a
		// no-op because the room already points at `next`.
		prev.Close()
	}

	next.OnClosed = func(closed *wrtc.Broadcaster) {
		h.UnregisterBroadcaster(closed)
	}
	log.Printf("[%s] Broadcast registered (replacement) - %s", next.Uid.String(), next.BroadcastId)
	return prev
}

// UnregisterBroadcaster removes the session only if it is still the active
// one for the room. Stale teardown events (e.g. a replaced session closing
// later) therefore do nothing and never produce duplicate notifications.
func (h *Hub) UnregisterBroadcaster(b *wrtc.Broadcaster) {
	r := h.getRoom(b.BroadcastId)

	r.roomMu.Lock()
	if r.broadcaster != b {
		r.roomMu.Unlock()
		// Stale event from an already-replaced session: nothing to do.
		return
	}
	r.broadcaster = nil
	subs := snapshotSubscribers(r)
	r.roomMu.Unlock()

	log.Printf("[%s] Broadcast unregistered - %s", b.Uid.String(), b.BroadcastId)

	// One explicit exit notification per subscriber, then release the media
	// relationship. The room membership itself is untouched: waiting
	// subscribers stay and will be attached to the next broadcaster.
	h.notifyBroadcasterExited(b, subs)
}

// AddSubscriber registers a subscriber and, if a broadcaster is live,
// immediately attaches it. Otherwise the subscriber waits and gets attached
// when media starts.
func (h *Hub) AddSubscriber(s *wrtc.Subscriber) {
	r := h.getOrCreateRoom(s.BroadcastId)

	r.roomMu.Lock()
	if !containsSubscriber(r, s) {
		r.subscribers.PushBack(s)
	}
	b := r.broadcaster
	canAttach := b != nil && b.VideoTrack != nil && b.AudioTrack != nil
	r.roomMu.Unlock()

	log.Printf("[%s] Subscriber registered - %s", s.Uid.String(), s.BroadcastId)

	if canAttach {
		attachBroadcaster(s, b)
	}
}

// RemoveSubscriber deletes a subscriber and releases its media relationship.
// It is idempotent: repeated unsubscribe/leave events for an already removed
// subscriber do nothing and never trigger extra renegotiation.
func (h *Hub) RemoveSubscriber(s *wrtc.Subscriber) {
	r := h.getRoom(s.BroadcastId)

	r.roomMu.Lock()
	removed := removeSubscriber(r, s)
	r.roomMu.Unlock()

	if !removed {
		return
	}

	log.Printf("[%s] Subscriber unregistered - %s", s.Uid.String(), s.BroadcastId)

	// Stop any pending/active media relationship. Close() is idempotent and
	// also unblocks the receiver goroutine via DoneChannel.
	s.Close()
}

// BroadcastChunk fans one media packet out to the room's current subscribers
// and performs the one-time "broadcaster entered" negotiation for subscribers
// that were waiting for a stream.
func (h *Hub) BroadcastChunk(chunk common.BroadcastChunk) {
	r := h.getRoom(chunk.BroadcastId)
	if r == nil {
		return
	}

	r.roomMu.Lock()
	b := r.broadcaster
	if b == nil {
		r.roomMu.Unlock()
		return
	}

	// First media packet: the broadcaster is fully up. Attach every waiting
	// (or just-detached-after-replacement) subscriber exactly once, all
	// under the room lock so a concurrent leave cannot produce an offer for
	// a gone subscriber.
	firstMedia := !b.IsBroadcasted && b.VideoTrack != nil && b.AudioTrack != nil
	if firstMedia {
		b.IsBroadcasted = true
	}
	subs := snapshotSubscribers(r)
	r.roomMu.Unlock()

	if firstMedia {
		h.notifyBroadcasterEntered(b, subs)
	}

	for _, s := range subs {
		if s.Closed() {
			continue
		}
		// Non-blocking guard: a slow consumer must never stall the whole
		// room. Receiver channels are drained until Close, so a closed
		// subscriber simply drops packets.
		select {
		case s.Receiver <- chunk:
		default:
		}
	}
}

// notifyBroadcasterExited sends exactly one broadcasterExited offer per
// active subscriber and clears its attached tracks.
func (h *Hub) notifyBroadcasterExited(b *wrtc.Broadcaster, subs []*wrtc.Subscriber) {
	for _, s := range subs {
		if s.Closed() {
			continue
		}
		detachBroadcaster(s, b)
	}
}

func (h *Hub) notifyBroadcasterEntered(b *wrtc.Broadcaster, subs []*wrtc.Subscriber) {
	for _, s := range subs {
		if s.Closed() {
			continue
		}
		attachBroadcaster(s, b)
	}
}

// detachAll releases the media relationship of every listed subscriber from
// an old session during replacement without sending room-exit notifications.
func (h *Hub) detachAll(b *wrtc.Broadcaster, subs []*wrtc.Subscriber) {
	for _, s := range subs {
		if s.Closed() {
			continue
		}
		removeTracksOnly(s, b)
	}
}

// GetBroadcaster exposes the current session for duplicate-push detection in
// the websocket layer. Callers must not mutate the returned pointer.
func (h *Hub) GetBroadcaster(broadcastId string) *wrtc.Broadcaster {
	r := h.getRoom(broadcastId)
	if r == nil {
		return nil
	}
	r.roomMu.Lock()
	defer r.roomMu.Unlock()
	return r.broadcaster
}

// --- room list helpers (caller holds roomMu) ---

func snapshotSubscribers(r *room) []*wrtc.Subscriber {
	out := make([]*wrtc.Subscriber, 0, r.subscribers.Len())
	for e := r.subscribers.Front(); e != nil; e = e.Next() {
		out = append(out, e.Value.(*wrtc.Subscriber))
	}
	return out
}

func containsSubscriber(r *room, target *wrtc.Subscriber) bool {
	for e := r.subscribers.Front(); e != nil; e = e.Next() {
		if e.Value == target {
			return true
		}
	}
	return false
}

func removeSubscriber(r *room, target *wrtc.Subscriber) bool {
	for e := r.subscribers.Front(); e != nil; e = e.Next() {
		if e.Value == target {
			r.subscribers.Remove(e)
			return true
		}
	}
	return false
}

// --- signaling helpers ---

func attachBroadcaster(subscriber *wrtc.Subscriber, broadcaster *wrtc.Broadcaster) {
	if subscriber.Closed() || broadcaster.Closed() {
		return
	}

	audioTrack, err := webrtc.NewTrackLocalStaticRTP(
		broadcaster.AudioTrack.Codec().RTPCodecCapability, "audio", "pion")
	if err != nil {
		log.Printf("[%s] NewTrack(audio) failed: %v", subscriber.Uid.String(), err)
		return
	}
	if _, err = subscriber.Pc.AddTrack(audioTrack); err != nil {
		log.Printf("[%s] AddTrack(audio) failed: %v", subscriber.Uid.String(), err)
		return
	}
	subscriber.AudioTrack = audioTrack

	videoTrack, err := webrtc.NewTrackLocalStaticRTP(
		broadcaster.VideoTrack.Codec().RTPCodecCapability, "video", "pion")
	if err != nil {
		log.Printf("[%s] NewTrack(video) failed: %v", subscriber.Uid.String(), err)
		return
	}
	if _, err = subscriber.Pc.AddTrack(videoTrack); err != nil {
		log.Printf("[%s] AddTrack(video) failed: %v", subscriber.Uid.String(), err)
		return
	}
	subscriber.VideoTrack = videoTrack
	subscriber.Attached = true

	offer, err := subscriber.Pc.CreateOffer(nil)
	if err != nil {
		log.Printf("[%s] CreateOffer failed: %v", subscriber.Uid.String(), err)
		return
	}
	if err = subscriber.Pc.SetLocalDescription(offer); err != nil {
		log.Printf("[%s] SetLocalDescription failed: %v", subscriber.Uid.String(), err)
		return
	}

	payload := map[string]interface{}{
		"type":    "remoteOffer",
		"message": offer,
	}
	message, _ := json.Marshal(payload)

	// Non-blocking: a dead write pump must never stall hub processing; the
	// connection's own cleanup will remove this subscriber shortly.
	select {
	case subscriber.MessageChannel <- message:
	default:
		log.Printf("[%s] dropped remoteOffer: signaling channel full", subscriber.Uid.String())
	}
}

// removeTracksOnly strips the sender tracks during a session replacement so
// the subsequent new-session offer starts from a clean signaling state.
func removeTracksOnly(subscriber *wrtc.Subscriber, broadcaster *wrtc.Broadcaster) {
	if subscriber.Closed() {
		return
	}
	for _, sender := range subscriber.Pc.GetSenders() {
		_ = subscriber.Pc.RemoveTrack(sender)
	}
	subscriber.AudioTrack = nil
	subscriber.VideoTrack = nil
	subscriber.Attached = false
}

// detachBroadcaster renegotiates the subscriber once with an empty sender set
// and a broadcasterExited message. Idempotency is guaranteed by the hub,
// which only calls this on the single unregister path.
func detachBroadcaster(subscriber *wrtc.Subscriber, broadcaster *wrtc.Broadcaster) {
	if subscriber.Closed() {
		return
	}

	for _, sender := range subscriber.Pc.GetSenders() {
		_ = subscriber.Pc.RemoveTrack(sender)
	}
	subscriber.AudioTrack = nil
	subscriber.VideoTrack = nil
	subscriber.Attached = false

	offer, err := subscriber.Pc.CreateOffer(nil)
	if err != nil {
		log.Printf("[%s] CreateOffer on exit failed: %v", subscriber.Uid.String(), err)
		return
	}
	if err = subscriber.Pc.SetLocalDescription(offer); err != nil {
		log.Printf("[%s] SetLocalDescription on exit failed: %v", subscriber.Uid.String(), err)
		return
	}

	payload := map[string]interface{}{
		"type":    "broadcasterExited",
		"message": offer,
	}
	message, _ := json.Marshal(payload)

	// The websocket writer goroutine may have exited; use a non-blocking
	// send so hub processing cannot hang on a dead connection.
	select {
	case subscriber.MessageChannel <- message:
	default:
	}
}
