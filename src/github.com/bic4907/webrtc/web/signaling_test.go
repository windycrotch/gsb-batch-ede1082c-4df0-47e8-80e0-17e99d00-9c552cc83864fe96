package web

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/pion/webrtc/v3"
)

// subscriberPeer bundles the two peer connections used to emulate one
// subscriber end-to-end in tests:
//
//   - serverPC is the connection the hub owns (the production code creates
//     it server-side and drives SetLocalDescription offers on it).
//   - clientPC is the browser-side connection that receives those offers as
//     remote descriptions and answers them.
//
// The two are wired once with an initial offer/answer exchange so both start
// in signaling state stable; every later hub renegotiation is then answered
// on clientPC exactly as a browser would.
type subscriberPeer struct {
	serverPC *webrtc.PeerConnection
	clientPC *webrtc.PeerConnection
}

func newSubscriberPeer(t *testing.T) *subscriberPeer {
	t.Helper()

	newAPI := func() *webrtc.API {
		m := &webrtc.MediaEngine{}
		if err := m.RegisterDefaultCodecs(); err != nil {
			t.Fatalf("RegisterDefaultCodecs: %v", err)
		}
		// Pre-provision ICE credentials so every generated offer and answer
		// always carries ice-ufrag/ice-pwd even before candidate gathering
		// completes, which keeps repeated SetRemoteDescription exchanges
		// legal inside the test.
		se := webrtc.SettingEngine{}
		se.SetICECredentials("testufragserver", "testpwdserver1234567890123456789012")
		return webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(se))
	}

	serverPC, err := newAPI().NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("server NewPeerConnection: %v", err)
	}

	clientAPI := func() *webrtc.API {
		m := &webrtc.MediaEngine{}
		if err := m.RegisterDefaultCodecs(); err != nil {
			t.Fatalf("RegisterDefaultCodecs: %v", err)
		}
		se := webrtc.SettingEngine{}
		se.SetICECredentials("testufragclient", "testpwdclient1234567890123456789012")
		return webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(se))
	}
	clientPC, err := clientAPI().NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("client NewPeerConnection: %v", err)
	}
	// A data channel guarantees the initial offer contains an m= section
	// (and therefore ice-ufrag/pwd) even before any media track exists.
	if _, err = clientPC.CreateDataChannel("init", nil); err != nil {
		t.Fatalf("CreateDataChannel: %v", err)
	}
	t.Cleanup(func() {
		_ = serverPC.Close()
		_ = clientPC.Close()
	})

	// Initial handshake: client offers, server answers (the same direction
	// as subscribeRequest in production). Both sides end up stable with no
	// media transceivers yet.
	gather := func(pc *webrtc.PeerConnection, d webrtc.SessionDescription) webrtc.SessionDescription {
		done := webrtc.GatheringCompletePromise(pc)
		if err := pc.SetLocalDescription(d); err != nil {
			t.Fatalf("SetLocalDescription: %v", err)
		}
		<-done
		return *pc.LocalDescription()
	}

	offer, err := clientPC.CreateOffer(nil)
	if err != nil {
		t.Fatalf("client CreateOffer: %v", err)
	}
	offerFull := gather(clientPC, offer)
	if err = serverPC.SetRemoteDescription(offerFull); err != nil {
		t.Fatalf("server SetRemoteDescription: %v", err)
	}
	answer, err := serverPC.CreateAnswer(nil)
	if err != nil {
		t.Fatalf("server CreateAnswer: %v", err)
	}
	answerFull := gather(serverPC, answer)
	if err = clientPC.SetRemoteDescription(answerFull); err != nil {
		t.Fatalf("client SetRemoteDescription: %v", err)
	}

	if got := serverPC.SignalingState(); got != webrtc.SignalingStateStable {
		t.Fatalf("server PC state after handshake = %s, want stable", got.String())
	}
	if got := clientPC.SignalingState(); got != webrtc.SignalingStateStable {
		t.Fatalf("client PC state after handshake = %s, want stable", got.String())
	}

	return &subscriberPeer{serverPC: serverPC, clientPC: clientPC}
}

// answerSignalingMessage consumes one hub signaling message (remoteOffer or
// broadcasterExited) from ch, validates its type, applies it to the client
// peer as a remote offer and completes the answer/response cycle so the
// client peer returns to stable for the next renegotiation.
//
// The server-side peer already holds the same offer as its local
// description; applying the client's answer there returns it to stable too.
func (p *subscriberPeer) answerSignalingMessage(t *testing.T, ch chan []byte, wantType string) {
	t.Helper()

	var raw []byte
	select {
	case raw = <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s message", wantType)
	}

	var msg struct {
		Type    string                    `json:"type"`
		Message webrtc.SessionDescription `json:"message"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatalf("unmarshal signaling message: %v", err)
	}
	if msg.Type != wantType {
		t.Fatalf("message type = %q, want %q", msg.Type, wantType)
	}

	// Client side: remote offer -> local answer (with ICE candidates).
	if err := p.clientPC.SetRemoteDescription(msg.Message); err != nil {
		t.Fatalf("client SetRemoteDescription(%s): %v", wantType, err)
	}
	answer, err := p.clientPC.CreateAnswer(nil)
	if err != nil {
		t.Fatalf("client CreateAnswer(%s): %v", wantType, err)
	}
	gatherDone := webrtc.GatheringCompletePromise(p.clientPC)
	if err = p.clientPC.SetLocalDescription(answer); err != nil {
		t.Fatalf("client SetLocalDescription(%s): %v", wantType, err)
	}
	select {
	case <-gatherDone:
	case <-time.After(5 * time.Second):
		t.Fatal("client ICE gathering timed out")
	}

	// Server side: it created the offer (have-local-offer) and now receives
	// the complete answer, returning to stable so another renegotiation is
	// legal.
	localAnswer := *p.clientPC.LocalDescription()
	if err = p.serverPC.SetRemoteDescription(localAnswer); err != nil {
		t.Fatalf("server SetRemoteDescription(answer for %s): %v", wantType, err)
	}

	if got := p.serverPC.SignalingState(); got != webrtc.SignalingStateStable {
		t.Fatalf("server PC state after %s = %s, want stable", wantType, got.String())
	}
}

// drainSignalingMessages returns and empties whatever is currently queued.
func drainSignalingMessages(ch chan []byte) [][]byte {
	out := make([][]byte, 0)
	for {
		select {
		case m := <-ch:
			out = append(out, m)
		default:
			return out
		}
	}
}
