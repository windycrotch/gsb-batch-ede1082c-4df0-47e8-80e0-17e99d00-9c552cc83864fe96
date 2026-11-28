package web

import (
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v3"
)

// newRemoteTracks establishes two pion peer connections over loopback host
// candidates and returns the answerer's remote audio/video tracks. It lets
// hub tests exercise the real attach/detach signaling code (which needs
// TrackRemote codec metadata) without any browser or external network.
//
// All returned resources are released automatically via t.Cleanup.
func newRemoteTracks(t *testing.T) (audio, video *webrtc.TrackRemote) {
	t.Helper()

	newAPI := func() *webrtc.API {
		m := &webrtc.MediaEngine{}
		if err := m.RegisterDefaultCodecs(); err != nil {
			t.Fatalf("RegisterDefaultCodecs: %v", err)
		}
		return webrtc.NewAPI(webrtc.WithMediaEngine(m))
	}

	offerPC, err := newAPI().NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("offer NewPeerConnection: %v", err)
	}
	answerPC, err := newAPI().NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("answer NewPeerConnection: %v", err)
	}
	t.Cleanup(func() {
		_ = offerPC.Close()
		_ = answerPC.Close()
	})

	audioLocal, err := webrtc.NewTrackLocalStaticRTP(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2},
		"audio", "pion")
	if err != nil {
		t.Fatalf("audio track: %v", err)
	}
	videoLocal, err := webrtc.NewTrackLocalStaticRTP(
		webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000},
		"video", "pion")
	if err != nil {
		t.Fatalf("video track: %v", err)
	}
	if _, err = offerPC.AddTrack(audioLocal); err != nil {
		t.Fatalf("AddTrack audio: %v", err)
	}
	if _, err = offerPC.AddTrack(videoLocal); err != nil {
		t.Fatalf("AddTrack video: %v", err)
	}

	trackCh := make(chan *webrtc.TrackRemote, 2)
	answerPC.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		trackCh <- track
	})

	gatherAndSet := func(pc *webrtc.PeerConnection, desc webrtc.SessionDescription) webrtc.SessionDescription {
		gatherDone := webrtc.GatheringCompletePromise(pc)
		if err := pc.SetLocalDescription(desc); err != nil {
			t.Fatalf("SetLocalDescription: %v", err)
		}
		select {
		case <-gatherDone:
		case <-time.After(5 * time.Second):
			t.Fatal("ICE gathering timed out")
		}
		return *pc.LocalDescription()
	}

	offer, err := offerPC.CreateOffer(nil)
	if err != nil {
		t.Fatalf("CreateOffer: %v", err)
	}
	offerFull := gatherAndSet(offerPC, offer)

	if err = answerPC.SetRemoteDescription(offerFull); err != nil {
		t.Fatalf("answer SetRemoteDescription: %v", err)
	}
	answer, err := answerPC.CreateAnswer(nil)
	if err != nil {
		t.Fatalf("CreateAnswer: %v", err)
	}
	answerFull := gatherAndSet(answerPC, answer)
	if err = offerPC.SetRemoteDescription(answerFull); err != nil {
		t.Fatalf("offer SetRemoteDescription: %v", err)
	}

	connected := make(chan struct{}, 2)
	connectedHandler := func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateConnected {
			select {
			case connected <- struct{}{}:
			default:
			}
		}
	}
	offerPC.OnConnectionStateChange(connectedHandler)
	answerPC.OnConnectionStateChange(connectedHandler)

	waitConnected := func(name string) {
		select {
		case <-connected:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s did not connect", name)
		}
	}
	waitConnected("offer PC")
	waitConnected("answer PC")

	// Pump RTP until the answerer observes both tracks. We send minimal
	// packets (Version + SequenceNumber): pion rewrites SSRC and payload
	// type from the sender binding, while a hand-crafted payload type can be
	// rejected before the remote track is ever created.
	stop := make(chan struct{})
	go func() {
		// Both peers have reported connected; writing during the DTLS
		// handshake would lose the first packets and leave the remote side
		// unable to resolve the track codec.
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		seq := uint16(0)
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				seq++
				pkt := &rtp.Packet{
					Header:  rtp.Header{Version: 2, SequenceNumber: seq},
					Payload: []byte{0x90},
				}
				_ = audioLocal.WriteRTP(pkt)
				_ = videoLocal.WriteRTP(pkt)
			}
		}
	}()
	t.Cleanup(func() { close(stop) })

	got := map[webrtc.RTPCodecType]*webrtc.TrackRemote{}
	deadline := time.After(5 * time.Second)
	for len(got) < 2 {
		select {
		case tr := <-trackCh:
			got[tr.Kind()] = tr
		case <-deadline:
			t.Fatalf("did not receive both tracks, got %d", len(got))
		}
	}
	return got[webrtc.RTPCodecTypeAudio], got[webrtc.RTPCodecTypeVideo]
}
