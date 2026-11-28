// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// startTestRoom spins up a room behind a real HTTP server and returns the
// room and its websocket URL. No keyframe ticker is started, so every PLI
// observed in tests is triggered by a room event.
func startTestRoom(t *testing.T) (*room, string) {
	t.Helper()

	r := newRoom()
	mux := http.NewServeMux()
	mux.HandleFunc("/websocket", r.websocketHandler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return r, "ws" + strings.TrimPrefix(srv.URL, "http") + "/websocket"
}

func (r *room) peerCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return len(r.peers)
}

func (r *room) trackCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return len(r.tracks)
}

// testClient simulates a conference member: a real PeerConnection driven over
// the websocket signaling protocol, with full control over when (and whether)
// answers are sent.
type testClient struct {
	t *testing.T

	pc *webrtc.PeerConnection
	ws *websocket.Conn

	autoAnswer bool

	offers chan webrtc.SessionDescription

	writeMu sync.Mutex
	mu      sync.Mutex
	// candidates that arrived before we set the remote description
	pendingCandidates []webrtc.ICECandidateInit
	lastAnswer        webrtc.SessionDescription
}

// newTestClient creates a PeerConnection, runs setup (e.g. to add tracks)
// before connecting, then dials the room.
func newTestClient(t *testing.T, wsURL string, autoAnswer bool, setup func(*webrtc.PeerConnection)) *testClient {
	t.Helper()

	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("failed to create client PeerConnection: %v", err)
	}

	if setup != nil {
		setup(pc)
	}

	ws, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("failed to dial %s: %v", wsURL, err)
	}

	c := &testClient{
		t:          t,
		pc:         pc,
		ws:         ws,
		autoAnswer: autoAnswer,
		offers:     make(chan webrtc.SessionDescription, 64),
	}

	pc.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		if candidate == nil {
			return
		}
		if err := c.send("candidate", candidate.ToJSON()); err != nil {
			log.Warnf("test client failed to send candidate: %v", err)
		}
	})

	t.Cleanup(c.close)

	go c.readLoop()

	return c
}

func (c *testClient) readLoop() {
	for {
		_, raw, err := c.ws.ReadMessage()
		if err != nil {
			return
		}

		var msg websocketMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}

		switch msg.Event {
		case "offer":
			var offer webrtc.SessionDescription
			if err := json.Unmarshal([]byte(msg.Data), &offer); err != nil {
				continue
			}

			c.offers <- offer

			if c.autoAnswer {
				if err := c.answerOffer(offer); err != nil {
					log.Warnf("test client failed to answer offer: %v", err)
				}
			}
		case "candidate":
			var candidate webrtc.ICECandidateInit
			if err := json.Unmarshal([]byte(msg.Data), &candidate); err != nil {
				continue
			}

			c.addCandidate(candidate)
		}
	}
}

func (c *testClient) send(event string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	return c.ws.WriteJSON(&websocketMessage{Event: event, Data: string(data)})
}

// answerOffer applies the offer locally and sends back an answer.
func (c *testClient) answerOffer(offer webrtc.SessionDescription) error {
	if err := c.pc.SetRemoteDescription(offer); err != nil {
		return err
	}
	c.flushCandidates()

	answer, err := c.pc.CreateAnswer(nil)
	if err != nil {
		return err
	}
	if err = c.pc.SetLocalDescription(answer); err != nil {
		return err
	}

	c.mu.Lock()
	c.lastAnswer = answer
	c.mu.Unlock()

	return c.send("answer", answer)
}

// sendAnswerSDP sends a raw answer SDP, used to inject stale/duplicate
// answers without touching the local PeerConnection.
func (c *testClient) sendAnswerSDP(sdp string) error {
	return c.send("answer", webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp})
}

func (c *testClient) lastAnswerSDP() string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.lastAnswer.SDP
}

func (c *testClient) addCandidate(candidate webrtc.ICECandidateInit) {
	c.mu.Lock()
	if c.pc.RemoteDescription() == nil {
		c.pendingCandidates = append(c.pendingCandidates, candidate)
		c.mu.Unlock()

		return
	}
	c.mu.Unlock()

	_ = c.pc.AddICECandidate(candidate)
}

func (c *testClient) flushCandidates() {
	c.mu.Lock()
	pending := c.pendingCandidates
	c.pendingCandidates = nil
	c.mu.Unlock()

	for _, candidate := range pending {
		_ = c.pc.AddICECandidate(candidate)
	}
}

func (c *testClient) waitOffer(timeout time.Duration) (webrtc.SessionDescription, error) {
	select {
	case offer := <-c.offers:
		return offer, nil
	case <-time.After(timeout):
		return webrtc.SessionDescription{}, errors.New("timed out waiting for offer")
	}
}

func (c *testClient) mustWaitOffer(t *testing.T, timeout time.Duration) webrtc.SessionDescription {
	t.Helper()

	offer, err := c.waitOffer(timeout)
	if err != nil {
		t.Fatal(err)
	}

	return offer
}

// waitOfferMatching consumes offers until one satisfies match.
func (c *testClient) waitOfferMatching(timeout time.Duration, match func(string) bool) (webrtc.SessionDescription, error) {
	deadline := time.After(timeout)
	for {
		select {
		case offer := <-c.offers:
			if match(offer.SDP) {
				return offer, nil
			}
		case <-deadline:
			return webrtc.SessionDescription{}, errors.New("timed out waiting for matching offer")
		}
	}
}

func (c *testClient) expectNoOffer(d time.Duration) error {
	select {
	case <-c.offers:
		return errors.New("received unexpected offer")
	case <-time.After(d):
		return nil
	}
}

func (c *testClient) close() {
	_ = c.ws.Close()
	_ = c.pc.Close()
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func waitConnected(t *testing.T, pc *webrtc.PeerConnection, timeout time.Duration) {
	t.Helper()
	waitFor(t, timeout, "PeerConnection to connect", func() bool {
		return pc.ConnectionState() == webrtc.PeerConnectionStateConnected
	})
}

// publishRTP writes RTP packets on the track until stop is closed. Errors are
// ignored: the track simply isn't bound to a PeerConnection yet early on.
func publishRTP(track *webrtc.TrackLocalStaticRTP, stop <-chan struct{}) {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	var seq uint16
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}

		pkt := &rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				PayloadType:    96,
				SequenceNumber: seq,
				Timestamp:      uint32(seq) * 3000,
				SSRC:           1234,
			},
			Payload: []byte{0x10, 0x00, 0x9d, 0x01, 0x2a},
		}
		seq++
		_ = track.WriteRTP(pkt)
	}
}

func drain(ch chan struct{}) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// addVideoTrack is a setup helper that adds a single video track to a client
// PeerConnection.
func addVideoTrack(t *testing.T, trackID, streamID string, track **webrtc.TrackLocalStaticRTP, sender **webrtc.RTPSender) func(*webrtc.PeerConnection) {
	t.Helper()

	return func(pc *webrtc.PeerConnection) {
		var err error
		*track, err = webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8}, trackID, streamID)
		if err != nil {
			t.Fatalf("failed to create track: %v", err)
		}

		*sender, err = pc.AddTrack(*track)
		if err != nil {
			t.Fatalf("failed to add track: %v", err)
		}
	}
}

// Offers to one member must be strictly serialized: a new offer is only sent
// once the previous one has been answered, and stale or duplicate answers
// must never overwrite the current session.
func TestOffersAreSerializedAndStaleAnswersDiscarded(t *testing.T) {
	_, wsURL := startTestRoom(t)

	// c1 joins and gets the initial offer.
	c1 := newTestClient(t, wsURL, false, nil)
	offer1 := c1.mustWaitOffer(t, 5*time.Second)

	// c2 joining changes the room, but c1 hasn't answered yet: the server
	// must not send a second offer while the first is still outstanding.
	c2 := newTestClient(t, wsURL, false, nil)
	c2.mustWaitOffer(t, 5*time.Second)

	if err := c1.expectNoOffer(500 * time.Millisecond); err != nil {
		t.Fatalf("server sent a second offer while the first was still unanswered: %v", err)
	}

	// Answering the first offer releases the renegotiation queued by c2's
	// join.
	if err := c1.answerOffer(offer1); err != nil {
		t.Fatalf("failed to answer offer1: %v", err)
	}
	staleAnswer1 := c1.lastAnswerSDP()

	offer2 := c1.mustWaitOffer(t, 5*time.Second)
	if err := c1.answerOffer(offer2); err != nil {
		t.Fatalf("failed to answer offer2: %v", err)
	}

	// c3 joining triggers a fresh offer to c1.
	c3 := newTestClient(t, wsURL, false, nil)
	c3.mustWaitOffer(t, 5*time.Second)
	offer3 := c1.mustWaitOffer(t, 5*time.Second)

	// Inject a stale answer (the answer to offer1) while offer3 is
	// outstanding. It must be discarded, not applied to the current session.
	if err := c1.sendAnswerSDP(staleAnswer1); err != nil {
		t.Fatalf("failed to send stale answer: %v", err)
	}

	// c4 joins. If the stale answer had been applied, the server would
	// immediately send c1 a new offer; since it was discarded, c1 must see
	// nothing until it answers offer3 for real.
	c4 := newTestClient(t, wsURL, false, nil)
	c4.mustWaitOffer(t, 5*time.Second)

	if err := c1.expectNoOffer(500 * time.Millisecond); err != nil {
		t.Fatalf("stale answer was applied to the current session: %v", err)
	}

	// The real answer to offer3 is accepted and releases the renegotiation
	// queued by c4's join.
	if err := c1.answerOffer(offer3); err != nil {
		t.Fatalf("failed to answer offer3: %v", err)
	}
	offer4 := c1.mustWaitOffer(t, 5*time.Second)
	if err := c1.answerOffer(offer4); err != nil {
		t.Fatalf("failed to answer offer4: %v", err)
	}

	// A duplicate of the just-applied answer must be discarded without
	// killing the session.
	if err := c1.sendAnswerSDP(c1.lastAnswerSDP()); err != nil {
		t.Fatalf("failed to send duplicate answer: %v", err)
	}

	// The member is still fully functional afterwards.
	c5 := newTestClient(t, wsURL, false, nil)
	c5.mustWaitOffer(t, 5*time.Second)
	c1.mustWaitOffer(t, 5*time.Second)
}

// A departed member's tracks must disappear from everyone else's negotiation
// results and must never be offered to members joining afterwards.
func TestDepartedMemberTracksRemovedFromOffers(t *testing.T) {
	r, wsURL := startTestRoom(t)

	// Publisher joins with a video track.
	var pubTrack *webrtc.TrackLocalStaticRTP
	var pubSender *webrtc.RTPSender
	publisher := newTestClient(t, wsURL, true, addVideoTrack(t, "videoA", "streamA", &pubTrack, &pubSender))
	waitConnected(t, publisher.pc, 10*time.Second)

	stopRTP := make(chan struct{})
	defer close(stopRTP)
	go publishRTP(pubTrack, stopRTP)

	waitFor(t, 5*time.Second, "publisher track to appear in the room", func() bool {
		return r.trackCount() == 1
	})

	// Subscriber joins; its offer must contain the publisher's track and
	// media must actually flow.
	gotMedia := make(chan struct{}, 1)
	subscriber := newTestClient(t, wsURL, true, func(pc *webrtc.PeerConnection) {
		pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			go func() {
				buf := make([]byte, 1500)
				for {
					if _, _, err := track.Read(buf); err != nil {
						return
					}
					select {
					case gotMedia <- struct{}{}:
					default:
					}
				}
			}()
		})
	})

	if _, err := subscriber.waitOfferMatching(5*time.Second, func(sdp string) bool {
		return strings.Contains(sdp, "videoA")
	}); err != nil {
		t.Fatalf("subscriber never received an offer with the publisher's track: %v", err)
	}

	select {
	case <-gotMedia:
	case <-time.After(5 * time.Second):
		t.Fatal("subscriber did not receive the publisher's media")
	}

	// Publisher leaves.
	publisher.close()

	waitFor(t, 5*time.Second, "departed publisher to be removed from the room", func() bool {
		return r.peerCount() == 1 && r.trackCount() == 0
	})

	// The subscriber must be re-offered a session without the departed track.
	if _, err := subscriber.waitOfferMatching(5*time.Second, func(sdp string) bool {
		return !strings.Contains(sdp, "videoA")
	}); err != nil {
		t.Fatalf("subscriber kept the departed member's track: %v", err)
	}

	// A member joining after the departure must never see the track either.
	late := newTestClient(t, wsURL, true, nil)
	offer, err := late.waitOffer(5 * time.Second)
	if err != nil {
		t.Fatalf("late joiner got no offer: %v", err)
	}
	if strings.Contains(offer.SDP, "videoA") {
		t.Fatal("late joiner's offer contains the departed member's track")
	}
}

// When a new member joins, publishers must receive a keyframe request quickly
// (no keyframe ticker is running in tests, so only event-driven requests
// count).
func TestKeyframeRequestedWhenMemberJoins(t *testing.T) {
	r, wsURL := startTestRoom(t)

	var pubTrack *webrtc.TrackLocalStaticRTP
	var pubSender *webrtc.RTPSender
	publisher := newTestClient(t, wsURL, true, addVideoTrack(t, "videoK", "streamK", &pubTrack, &pubSender))
	waitConnected(t, publisher.pc, 10*time.Second)

	stopRTP := make(chan struct{})
	defer close(stopRTP)
	go publishRTP(pubTrack, stopRTP)

	waitFor(t, 5*time.Second, "publisher track to appear in the room", func() bool {
		return r.trackCount() == 1
	})

	// Collect keyframe requests (PLIs) arriving at the publisher.
	pli := make(chan struct{}, 64)
	go func() {
		for {
			packets, _, err := pubSender.ReadRTCP()
			if err != nil {
				return
			}
			for _, pkt := range packets {
				if _, ok := pkt.(*rtcp.PictureLossIndication); ok {
					select {
					case pli <- struct{}{}:
					default:
					}
				}
			}
		}
	}()

	// The publisher's own join triggers keyframe requests; wait for one and
	// drain the channel so the next PLI can only come from the subscriber's
	// join.
	select {
	case <-pli:
	case <-time.After(5 * time.Second):
		t.Fatal("publisher received no keyframe request after publishing")
	}
	time.Sleep(300 * time.Millisecond)
	drain(pli)

	// A new member joins. The publisher must be asked for a keyframe quickly
	// so the new member's picture recovers.
	_ = newTestClient(t, wsURL, true, nil)

	select {
	case <-pli:
	case <-time.After(5 * time.Second):
		t.Fatal("publisher received no keyframe request after a new member joined")
	}
}

// A member that vanishes abruptly must be cleaned up, and the room must keep
// accepting and serving members afterwards.
func TestAbruptDisconnectCleanupRoomStaysUsable(t *testing.T) {
	r, wsURL := startTestRoom(t)

	// A member connects and then vanishes without answering or closing
	// cleanly.
	ghost := newTestClient(t, wsURL, false, nil)
	ghost.mustWaitOffer(t, 5*time.Second)
	if err := ghost.ws.UnderlyingConn().Close(); err != nil {
		t.Fatalf("failed to cut connection: %v", err)
	}

	waitFor(t, 5*time.Second, "ghost member to be cleaned up", func() bool {
		return r.peerCount() == 0 && r.trackCount() == 0
	})

	// The room must still accept new members and forward media.
	var pubTrack *webrtc.TrackLocalStaticRTP
	var pubSender *webrtc.RTPSender
	publisher := newTestClient(t, wsURL, true, addVideoTrack(t, "videoG", "streamG", &pubTrack, &pubSender))
	waitConnected(t, publisher.pc, 10*time.Second)

	stopRTP := make(chan struct{})
	defer close(stopRTP)
	go publishRTP(pubTrack, stopRTP)

	waitFor(t, 5*time.Second, "publisher track to appear in the room", func() bool {
		return r.trackCount() == 1
	})

	subscriber := newTestClient(t, wsURL, true, nil)
	if _, err := subscriber.waitOfferMatching(5*time.Second, func(sdp string) bool {
		return strings.Contains(sdp, "videoG")
	}); err != nil {
		t.Fatalf("room did not forward tracks after a failed connection: %v", err)
	}
}

// Room bookkeeping: track ids are scoped to their owner, stale removals can't
// delete re-published tracks, and member removal is idempotent.
func TestRoomTrackLifecycle(t *testing.T) {
	r := newRoom()
	codec := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8}

	// Register two members. They are marked closed so signalAll doesn't try
	// to negotiate with them; this test exercises room bookkeeping only.
	r.peers["p1"] = &peer{id: "p1", closed: true, appliedAnswers: map[string]struct{}{}}
	r.peers["p2"] = &peer{id: "p2", closed: true, appliedAnswers: map[string]struct{}{}}

	// Two members can publish tracks with the same remote id without
	// colliding.
	t1 := r.addTrack("p1", "video", "stream", codec)
	t2 := r.addTrack("p2", "video", "stream", codec)
	if t1 == nil || t2 == nil {
		t.Fatal("addTrack returned nil")
	}
	if got := r.trackCount(); got != 2 {
		t.Fatalf("expected 2 tracks, got %d", got)
	}

	// A stale removal (wrong track pointer) must not delete the live track.
	r.removeTrack("p2", "video", t1)
	if got := r.trackCount(); got != 2 {
		t.Fatalf("stale removeTrack deleted a live track, tracks=%d", got)
	}

	r.removeTrack("p1", "video", t1)
	if got := r.trackCount(); got != 1 {
		t.Fatalf("expected 1 track after removal, got %d", got)
	}

	// Removing a member drops its tracks; doing it twice is harmless.
	r.removePeer("p2")
	r.removePeer("p2")
	if got := r.trackCount(); got != 0 {
		t.Fatalf("expected 0 tracks after member removal, got %d", got)
	}
	if got := r.peerCount(); got != 1 {
		t.Fatalf("expected 1 peer after member removal, got %d", got)
	}

	// Tracks from a member that already left are rejected.
	if got := r.addTrack("p2", "video", "stream", codec); got != nil {
		t.Fatal("addTrack accepted a track for a departed member")
	}
}
