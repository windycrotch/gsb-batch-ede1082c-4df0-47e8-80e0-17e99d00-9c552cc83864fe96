package web

import (
	"testing"

	"github.com/pion/webrtc/v3"
)

// newTestPeerConnection builds a local peer connection with default codecs.
// Tests use it so the attach/detach signaling path (AddTrack, CreateOffer,
// SetLocalDescription) exercises the real pion implementation without any
// network connectivity requirement.
func newTestPeerConnection(t *testing.T) *webrtc.PeerConnection {
	t.Helper()

	m := &webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		t.Fatalf("RegisterDefaultCodecs: %v", err)
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(m))

	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatalf("NewPeerConnection: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	return pc
}
