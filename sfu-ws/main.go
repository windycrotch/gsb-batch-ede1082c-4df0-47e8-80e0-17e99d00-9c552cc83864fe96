// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

// sfu-ws is a many-to-many websocket based SFU
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"text/template"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/logging"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// nolint
var (
	addr     = flag.String("addr", ":8080", "http service address")
	upgrader = websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}
	indexTemplate = &template.Template{}

	log = logging.NewDefaultLoggerFactory().NewLogger("sfu-ws")
)

type websocketMessage struct {
	Event string `json:"event"`
	Data  string `json:"data"`
}

// roomTrack is a track published by one member of the room and fanned out to
// every other member.
type roomTrack struct {
	ownerID string
	id      string // owner-scoped track id, unique across the room
	track   *webrtc.TrackLocalStaticRTP
}

// peer is a single member of the room: one PeerConnection plus the websocket
// used to signal it.
//
// Negotiation is strictly serialized per peer: at most one offer is
// outstanding at any time (`makingOffer`). Further changes that arrive while
// an offer is in flight are folded into the next round (`negotiateAgain`) so
// offers and answers can never interleave.
type peer struct {
	id string
	pc *webrtc.PeerConnection
	ws *threadSafeWriter

	// sigMu serializes all signaling operations (CreateOffer,
	// SetLocalDescription, SetRemoteDescription) on the PeerConnection.
	sigMu sync.Mutex

	mu             sync.Mutex
	makingOffer    bool
	negotiateAgain bool
	closed         bool
	// appliedAnswers holds the SDP of every answer that has already been
	// applied to this session. Re-applying an old answer after a newer offer
	// was sent would corrupt the session, so duplicates are dropped.
	appliedAnswers map[string]struct{}
	// pendingCandidates holds trickled ICE candidates that arrived before
	// the remote description was set.
	pendingCandidates []webrtc.ICECandidateInit
}

// room holds the authoritative member and track sets. Every mutation of these
// sets is followed by signalAll so every member's negotiation result always
// reflects the current room state.
type room struct {
	mu     sync.Mutex
	peers  map[string]*peer
	tracks map[string]*roomTrack

	peerSeq          atomic.Uint64
	keyframeInterval time.Duration
	// newPeerConnection is overridable in tests.
	newPeerConnection func(webrtc.Configuration) (*webrtc.PeerConnection, error)
}

func newRoom() *room {
	return &room{
		peers:             map[string]*peer{},
		tracks:            map[string]*roomTrack{},
		keyframeInterval:  3 * time.Second, // nolint
		newPeerConnection: webrtc.NewPeerConnection,
	}
}

func main() {
	// Parse the flags passed to program
	flag.Parse()

	room := newRoom()

	// Read index.html from disk into memory, serve whenever anyone requests /
	indexHTML, err := os.ReadFile("index.html")
	if err != nil {
		panic(err)
	}
	indexTemplate = template.Must(template.New("").Parse(string(indexHTML)))

	// websocket handler
	http.HandleFunc("/websocket", room.websocketHandler)

	// index.html handler
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if err = indexTemplate.Execute(w, "ws://"+r.Host+"/websocket"); err != nil {
			log.Errorf("Failed to parse index template: %v", err)
		}
	})

	// request a keyframe every keyframeInterval as a backstop; joins, leaves
	// and new tracks trigger keyframe requests immediately on their own
	go func() {
		for range time.NewTicker(room.keyframeInterval).C {
			room.dispatchKeyFrame()
		}
	}()

	// start HTTP server
	if err = http.ListenAndServe(*addr, nil); err != nil { //nolint: gosec
		log.Errorf("Failed to start http server: %v", err)
	}
}

// addPeer registers a new member and returns its handle.
func (r *room) addPeer(pc *webrtc.PeerConnection, ws *threadSafeWriter) *peer {
	p := &peer{
		id:             fmt.Sprintf("peer-%d", r.peerSeq.Add(1)),
		pc:             pc,
		ws:             ws,
		appliedAnswers: map[string]struct{}{},
	}

	r.mu.Lock()
	r.peers[p.id] = p
	r.mu.Unlock()

	return p
}

// removePeer unregisters a member, drops every track it published and closes
// its resources. It is idempotent and safe to call from multiple paths
// (websocket close, PeerConnection failure/close).
func (r *room) removePeer(id string) {
	r.mu.Lock()
	p, ok := r.peers[id]
	if !ok {
		r.mu.Unlock()

		return
	}
	delete(r.peers, id)
	// A departed member's tracks must never show up in anyone else's
	// negotiation again.
	for key, t := range r.tracks {
		if t.ownerID == id {
			delete(r.tracks, key)
		}
	}
	r.mu.Unlock()

	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()

	if p.pc != nil {
		if err := p.pc.Close(); err != nil {
			log.Errorf("Failed to close PeerConnection for %s: %v", id, err)
		}
	}
	if p.ws != nil {
		if err := p.ws.Close(); err != nil {
			log.Errorf("Failed to close Websocket for %s: %v", id, err)
		}
	}

	// Re-signal the remaining members so the departed member's tracks are
	// removed from their sessions.
	r.signalAll()
}

// addTrack adds a track published by ownerID to the room and re-signals all
// members. Returns nil if the owner has already left.
func (r *room) addTrack(ownerID, remoteTrackID, streamID string, codec webrtc.RTPCodecCapability) *webrtc.TrackLocalStaticRTP {
	// Scope the track id to its owner: track ids coming from different
	// members (or from a re-joining member) can never collide or be
	// mistaken for one another.
	trackID := ownerID + "/" + remoteTrackID

	trackLocal, err := webrtc.NewTrackLocalStaticRTP(codec, trackID, ownerID+"/"+streamID)
	if err != nil {
		log.Errorf("Failed to create local track: %v", err)

		return nil
	}

	r.mu.Lock()
	if _, ok := r.peers[ownerID]; !ok {
		// The publisher left before its first packet arrived.
		r.mu.Unlock()

		return nil
	}
	r.tracks[trackID] = &roomTrack{ownerID: ownerID, id: trackID, track: trackLocal}
	r.mu.Unlock()

	r.signalAll()
	// Ask publishers for keyframes so receivers of the new track get a
	// decodable picture quickly.
	r.dispatchKeyFrame()

	return trackLocal
}

// removeTrack removes a track from the room and re-signals all members. The
// track is only removed if trackLocal is still the track stored under this
// key, so a stale reader goroutine can never delete a track that was
// re-published under the same id.
func (r *room) removeTrack(ownerID, remoteTrackID string, trackLocal *webrtc.TrackLocalStaticRTP) {
	trackID := ownerID + "/" + remoteTrackID

	r.mu.Lock()
	if rt, ok := r.tracks[trackID]; ok && rt.track == trackLocal {
		delete(r.tracks, trackID)
	}
	r.mu.Unlock()

	r.signalAll()
}

// signalAll brings every member's PeerConnection in line with the current
// room state.
func (r *room) signalAll() {
	r.mu.Lock()
	peers := make([]*peer, 0, len(r.peers))
	for _, p := range r.peers {
		peers = append(peers, p)
	}
	r.mu.Unlock()

	for _, p := range peers {
		p.requestNegotiation(r)
	}
}

// dispatchKeyFrame sends a keyframe request (PLI) to every publisher, used
// every time the set of receivers changes so pictures recover quickly.
func (r *room) dispatchKeyFrame() {
	r.mu.Lock()
	peers := make([]*peer, 0, len(r.peers))
	for _, p := range r.peers {
		peers = append(peers, p)
	}
	r.mu.Unlock()

	for _, p := range peers {
		if p.pc == nil {
			continue
		}

		for _, receiver := range p.pc.GetReceivers() {
			if receiver.Track() == nil {
				continue
			}

			if err := p.pc.WriteRTCP([]rtcp.Packet{
				&rtcp.PictureLossIndication{
					MediaSSRC: uint32(receiver.Track().SSRC()),
				},
			}); err != nil {
				log.Errorf("Failed to request keyframe from %s: %v", p.id, err)
			}
		}
	}
}

// requestNegotiation asks for a new offer to be computed and sent. If an
// offer is already outstanding the request is deferred until its answer
// arrives, keeping offers and answers strictly ordered.
func (p *peer) requestNegotiation(r *room) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()

		return
	}
	if p.makingOffer {
		p.negotiateAgain = true
		p.mu.Unlock()

		return
	}
	p.makingOffer = true
	p.mu.Unlock()

	if err := p.syncTracksAndOffer(r); err != nil {
		if !errors.Is(err, errPeerRemoved) {
			log.Errorf("Failed to negotiate with %s: %v", p.id, err)
		}

		p.mu.Lock()
		p.makingOffer = false
		again := p.negotiateAgain
		p.negotiateAgain = false
		closed := p.closed
		p.mu.Unlock()

		if again && !closed {
			p.requestNegotiation(r)
		}
	}
}

var errPeerRemoved = errors.New("peer was removed from the room")

// syncTracksAndOffer makes the peer's senders match the room's track set
// (minus the tracks the peer published itself) and sends a new offer.
func (p *peer) syncTracksAndOffer(r *room) error {
	p.sigMu.Lock()
	defer p.sigMu.Unlock()

	r.mu.Lock()
	if _, ok := r.peers[p.id]; !ok {
		r.mu.Unlock()

		return errPeerRemoved
	}
	desired := map[string]*webrtc.TrackLocalStaticRTP{}
	for key, t := range r.tracks {
		// Don't receive the tracks we are publishing ourselves (no loopback)
		if t.ownerID != p.id {
			desired[key] = t.track
		}
	}
	r.mu.Unlock()

	// Remove senders whose track no longer exists in the room
	existingSenders := map[string]bool{}
	for _, sender := range p.pc.GetSenders() {
		track := sender.Track()
		if track == nil {
			continue
		}

		existingSenders[track.ID()] = true

		if _, ok := desired[track.ID()]; !ok {
			if err := p.pc.RemoveTrack(sender); err != nil {
				return fmt.Errorf("RemoveTrack: %w", err)
			}
		}
	}

	// Add all tracks we aren't sending yet
	for trackID, track := range desired {
		if existingSenders[trackID] {
			continue
		}

		if _, err := p.pc.AddTrack(track); err != nil {
			return fmt.Errorf("AddTrack: %w", err)
		}
	}

	offer, err := p.pc.CreateOffer(nil)
	if err != nil {
		return fmt.Errorf("CreateOffer: %w", err)
	}

	if err = p.pc.SetLocalDescription(offer); err != nil {
		return fmt.Errorf("SetLocalDescription: %w", err)
	}

	offerString, err := json.Marshal(offer)
	if err != nil {
		return fmt.Errorf("marshal offer: %w", err)
	}

	log.Infof("Send offer to %s", p.id)

	if err = p.ws.WriteJSON(&websocketMessage{
		Event: "offer",
		Data:  string(offerString),
	}); err != nil {
		return fmt.Errorf("write offer: %w", err)
	}

	return nil
}

// handleAnswer applies an answer to the outstanding offer. Stale, duplicate
// or out-of-order answers are discarded so they can never overwrite the
// current session.
func (p *peer) handleAnswer(r *room, answer webrtc.SessionDescription) {
	p.mu.Lock()
	if p.closed || !p.makingOffer {
		p.mu.Unlock()
		log.Warnf("Discarding answer from %s: no offer is outstanding", p.id)

		return
	}
	if _, ok := p.appliedAnswers[answer.SDP]; ok {
		p.mu.Unlock()
		log.Warnf("Discarding duplicate answer from %s", p.id)

		return
	}
	p.mu.Unlock()

	// Offers are serialized, so a valid answer always belongs to the one
	// outstanding offer. An answer whose media sections don't match that
	// offer belongs to an older negotiation round: drop it and keep waiting
	// for the real answer.
	p.sigMu.Lock()
	localDescription := p.pc.LocalDescription()
	if localDescription == nil || countMediaSections(answer.SDP) != countMediaSections(localDescription.SDP) {
		p.sigMu.Unlock()
		log.Warnf("Discarding stale answer from %s", p.id)

		return
	}

	err := p.pc.SetRemoteDescription(answer)
	p.sigMu.Unlock()

	if err != nil {
		log.Errorf("Failed to set remote description for %s: %v", p.id, err)

		// The session state is unknown now; start a fresh negotiation round
		// instead of tearing the connection down.
		p.mu.Lock()
		p.makingOffer = false
		p.negotiateAgain = false
		closed := p.closed
		p.mu.Unlock()

		if !closed {
			p.requestNegotiation(r)
		}

		return
	}

	p.mu.Lock()
	p.appliedAnswers[answer.SDP] = struct{}{}
	p.makingOffer = false
	again := p.negotiateAgain
	p.negotiateAgain = false
	pendingCandidates := p.pendingCandidates
	p.pendingCandidates = nil
	p.mu.Unlock()

	// Flush trickled candidates that arrived before the remote description.
	for _, candidate := range pendingCandidates {
		if err := p.pc.AddICECandidate(candidate); err != nil {
			log.Errorf("Failed to add queued ICE candidate for %s: %v", p.id, err)
		}
	}

	// The room changed while this offer was in flight: negotiate again now
	// that the answer has been applied.
	if again {
		p.requestNegotiation(r)
	}
}

// addCandidate applies a trickled ICE candidate, queueing it if the remote
// description hasn't been set yet.
func (p *peer) addCandidate(candidate webrtc.ICECandidateInit) {
	p.mu.Lock()
	if p.pc.RemoteDescription() == nil {
		p.pendingCandidates = append(p.pendingCandidates, candidate)
		p.mu.Unlock()

		return
	}
	p.mu.Unlock()

	if err := p.pc.AddICECandidate(candidate); err != nil {
		log.Errorf("Failed to add ICE candidate for %s: %v", p.id, err)
	}
}

// countMediaSections returns the number of m= sections in an SDP.
func countMediaSections(sdp string) int {
	return strings.Count(sdp, "\nm=")
}

// Handle incoming websockets.
func (r *room) websocketHandler(w http.ResponseWriter, req *http.Request) { // nolint
	// Upgrade HTTP request to Websocket
	unsafeConn, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		log.Errorf("Failed to upgrade HTTP to Websocket: %v", err)

		return
	}

	c := &threadSafeWriter{unsafeConn, sync.Mutex{}} // nolint

	// Create new PeerConnection
	peerConnection, err := r.newPeerConnection(webrtc.Configuration{})
	if err != nil {
		log.Errorf("Failed to creates a PeerConnection: %v", err)
		_ = c.Close() //nolint

		return
	}

	// Accept one audio and one video track incoming
	for _, typ := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
		if _, err := peerConnection.AddTransceiverFromKind(typ, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionRecvonly,
		}); err != nil {
			log.Errorf("Failed to add transceiver: %v", err)
			_ = peerConnection.Close() //nolint
			_ = c.Close()              //nolint

			return
		}
	}

	// Add our new PeerConnection to the room
	p := r.addPeer(peerConnection, c)

	// When this frame returns, remove the member and clean up all of its
	// resources (PeerConnection, websocket, published tracks)
	defer r.removePeer(p.id)

	// Trickle ICE. Emit server candidate to client
	peerConnection.OnICECandidate(func(i *webrtc.ICECandidate) {
		if i == nil {
			return
		}
		// If you are serializing a candidate make sure to use ToJSON
		// Using Marshal will result in errors around `sdpMid`
		candidateString, err := json.Marshal(i.ToJSON())
		if err != nil {
			log.Errorf("Failed to marshal candidate to json: %v", err)

			return
		}

		log.Infof("Send candidate to client: %s", candidateString)

		if writeErr := c.WriteJSON(&websocketMessage{
			Event: "candidate",
			Data:  string(candidateString),
		}); writeErr != nil {
			log.Errorf("Failed to write JSON: %v", writeErr)
		}
	})

	// If PeerConnection fails or is closed remove the member from the room
	peerConnection.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		log.Infof("Connection state change for %s: %s", p.id, state)

		switch state {
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			r.removePeer(p.id)
		case webrtc.PeerConnectionStateConnected:
			// A member (re)connected: make sure publishers send keyframes so
			// this member's picture recovers without waiting for the ticker.
			r.dispatchKeyFrame()
		default:
		}
	})

	peerConnection.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		log.Infof("Got remote track from %s: Kind=%s, ID=%s, PayloadType=%d", p.id, t.Kind(), t.ID(), t.PayloadType())

		// Create a track to fan out our incoming video to all peers
		trackLocal := r.addTrack(p.id, t.ID(), t.StreamID(), t.Codec().RTPCodecCapability)
		if trackLocal == nil {
			return
		}
		defer r.removeTrack(p.id, t.ID(), trackLocal)

		buf := make([]byte, 1500)
		rtpPkt := &rtp.Packet{}

		for {
			i, _, err := t.Read(buf)
			if err != nil {
				return
			}

			if err = rtpPkt.Unmarshal(buf[:i]); err != nil {
				log.Errorf("Failed to unmarshal incoming RTP packet: %v", err)

				return
			}

			rtpPkt.Extension = false
			rtpPkt.Extensions = nil

			if err = trackLocal.WriteRTP(rtpPkt); err != nil {
				return
			}
		}
	})

	peerConnection.OnICEConnectionStateChange(func(is webrtc.ICEConnectionState) {
		log.Infof("ICE connection state changed for %s: %s", p.id, is)
	})

	// Signal for the new PeerConnection
	r.signalAll()

	message := &websocketMessage{}
	for {
		_, raw, err := c.ReadMessage()
		if err != nil {
			log.Errorf("Failed to read message: %v", err)

			return
		}

		log.Infof("Got message: %s", raw)

		if err := json.Unmarshal(raw, &message); err != nil {
			log.Errorf("Failed to unmarshal json to message: %v", err)

			return
		}

		switch message.Event {
		case "candidate":
			candidate := webrtc.ICECandidateInit{}
			if err := json.Unmarshal([]byte(message.Data), &candidate); err != nil {
				log.Errorf("Failed to unmarshal json to candidate: %v", err)

				continue
			}

			log.Infof("Got candidate: %v", candidate)

			p.addCandidate(candidate)
		case "answer":
			answer := webrtc.SessionDescription{}
			if err := json.Unmarshal([]byte(message.Data), &answer); err != nil {
				log.Errorf("Failed to unmarshal json to answer: %v", err)

				continue
			}

			log.Infof("Got answer from %s", p.id)

			p.handleAnswer(r, answer)
		default:
			log.Errorf("unknown message: %+v", message)
		}
	}
}

// Helper to make Gorilla Websockets threadsafe.
type threadSafeWriter struct {
	*websocket.Conn
	sync.Mutex
}

func (t *threadSafeWriter) WriteJSON(v any) error {
	t.Lock()
	defer t.Unlock()

	return t.Conn.WriteJSON(v)
}
