package web

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bic4907/webrtc/wrtc"
	"github.com/gorilla/websocket"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v3"
)

// startTestHTTPHub runs the real HTTP/WebSocket entry point (the same
// websocketHandler used by StartWebService) against an httptest server, so the
// tests exercise the exact upgrade -> broadcast/subscribe path used in
// production rather than calling hub methods directly.
func startTestHTTPHub(t *testing.T) (*httptest.Server, *Hub) {
	t.Helper()

	hub := NewHub()
	go hub.Run()

	mux := http.NewServeMux()
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		websocketHandler(hub, w, r)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, hub
}

func wsDial(t *testing.T, server *httptest.Server) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(server.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func writeJSON(t *testing.T, conn *websocket.Conn, payload map[string]string) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	if err := conn.WriteMessage(websocket.TextMessage, raw); err != nil {
		t.Fatalf("write message: %v", err)
	}
}

// minimalOfferSDP returns a syntactically valid offer SDP with one audio and
// one video media section, enough for the server's SetRemoteDescription to
// succeed without any network/ICE connectivity.
func minimalOfferSDP() string {
	fp := "a=fingerprint:sha-256 00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00:00"
	return "v=0\r\n" +
		"o=- 1 1 IN IP4 127.0.0.1\r\n" +
		"s=-\r\nt=0 0\r\n" +
		"m=audio 9 UDP/TLS/RTP/SAVPF 111\r\n" +
		"a=mid:0\r\na=sendonly\r\na=rtpmap:111 opus/48000/2\r\n" +
		"a=ice-ufrag:ufrag\r\na=ice-pwd:pwdpwdpwdpwdpwdpwdpwdpwd\r\n" + fp + "\r\n" +
		"m=video 9 UDP/TLS/RTP/SAVPF 96\r\n" +
		"a=mid:1\r\na=sendonly\r\na=rtpmap:96 VP8/90000\r\n" +
		"a=ice-ufrag:ufrag\r\na=ice-pwd:pwdpwdpwdpwdpwdpwdpwdpwd\r\n" + fp + "\r\n"
}

func b64Offer() string {
	desc := webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  minimalOfferSDP(),
	}
	raw, _ := json.Marshal(desc)
	return base64.StdEncoding.EncodeToString(raw)
}

// readMessageType waits for one websocket frame and returns its type field.
func readMessageType(t *testing.T, conn *websocket.Conn, timeout time.Duration) string {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	_, raw, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read message: %v", err)
	}
	var msg map[string]interface{}
	if err = json.Unmarshal(raw, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	typ, _ := msg["type"].(string)
	return typ
}

func waitForCondition(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// A normal broadcast request through the real WS entry installs exactly one
// active session in the room.
func TestHTTPBroadcastRegistersSession(t *testing.T) {
	server, hub := startTestHTTPHub(t)
	conn := wsDial(t, server)

	writeJSON(t, conn, map[string]string{
		"type": "broadcastRequest", "message": b64Offer(),
		"userId": "anchor1", "roomId": "roomA",
	})

	if got := readMessageType(t, conn, 3*time.Second); got != "remoteDescription" {
		t.Fatalf("first response type = %q, want remoteDescription", got)
	}

	var active *wrtc.Broadcaster
	waitForCondition(t, func() bool {
		active = hub.GetBroadcaster("roomA_anchor1")
		return active != nil
	}, "broadcaster registration")
	if active.Closed() {
		t.Error("registered broadcaster must not be closed")
	}
}

// Duplicate push over the real WS entry must leave exactly one active, fully
// usable session: the new connection completes a normal handshake while the
// old connection is notified (duplicatedSession) and closed, its recorder
// finalized exactly once.
func TestHTTPDuplicatePushReplacesSession(t *testing.T) {
	server, hub := startTestHTTPHub(t)

	first := wsDial(t, server)
	writeJSON(t, first, map[string]string{
		"type": "broadcastRequest", "message": b64Offer(),
		"userId": "anchor1", "roomId": "roomB",
	})
	if got := readMessageType(t, first, 3*time.Second); got != "remoteDescription" {
		t.Fatalf("first response = %q", got)
	}

	var old *wrtc.Broadcaster
	waitForCondition(t, func() bool {
		old = hub.GetBroadcaster("roomB_anchor1")
		return old != nil
	}, "old session registration")

	// The old connection must be told it has been superseded before closing.
	// ICE candidates may arrive first while its handshake completes, so read
	// frames until the duplicatedSession notification shows up.
	oldGotDup := make(chan string, 1)
	go func() {
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			_ = first.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			_, raw, err := first.ReadMessage()
			if err != nil {
				continue
			}
			var m map[string]interface{}
			_ = json.Unmarshal(raw, &m)
			if typ, _ := m["type"].(string); typ == "duplicatedSession" {
				oldGotDup <- typ
				return
			}
		}
		oldGotDup <- "TIMEOUT"
	}()

	second := wsDial(t, server)
	writeJSON(t, second, map[string]string{
		"type": "broadcastRequest", "message": b64Offer(),
		"userId": "anchor1", "roomId": "roomB",
	})
	// The replacement connection negotiates normally (its own answer), so it
	// receives a remoteDescription rather than being rejected.
	if got := readMessageType(t, second, 3*time.Second); got != "remoteDescription" {
		t.Fatalf("replacement response = %q, want remoteDescription", got)
	}

	select {
	case got := <-oldGotDup:
		if got != "duplicatedSession" {
			t.Errorf("old connection received %q, want duplicatedSession", got)
		}
	case <-time.After(3 * time.Second):
		t.Error("old connection never received duplicatedSession")
	}

	var current *wrtc.Broadcaster
	waitForCondition(t, func() bool {
		current = hub.GetBroadcaster("roomB_anchor1")
		return current != nil && current != old
	}, "replacement session")

	if !old.Closed() {
		t.Error("old session must be closed after duplicate push")
	}
	if current.Closed() {
		t.Error("replacement session must remain open")
	}
	if current.Pc == nil {
		t.Error("replacement session must have a fully initialized peer connection")
	}
	if current.Recorder == nil {
		t.Error("replacement session must own a recorder")
	}
	// Idempotent close of the already-closed old session stays a no-op.
	old.Close()
}

// A subscriber that disconnects must be removed from the room; a broadcaster
// coming online afterward must have no subscriber to negotiate with.
func TestHTTPSubscriberDisconnectRemovesFromRoom(t *testing.T) {
	server, hub := startTestHTTPHub(t)
	const room = "roomC_anchor1"

	subConn := wsDial(t, server)
	writeJSON(t, subConn, map[string]string{
		"type": "subscribeRequest", "message": b64Offer(),
		"userId": "viewer1", "roomId": "roomC",
	})
	if got := readMessageType(t, subConn, 3*time.Second); got != "remoteDescription" {
		t.Fatalf("subscribe response = %q", got)
	}

	_ = subConn.Close()

	waitForCondition(t, func() bool {
		r := hub.getRoom(room)
		if r == nil {
			return true
		}
		r.roomMu.Lock()
		n := r.subscribers.Len()
		r.roomMu.Unlock()
		return n == 0
	}, "subscriber removal")

	brConn := wsDial(t, server)
	writeJSON(t, brConn, map[string]string{
		"type": "broadcastRequest", "message": b64Offer(),
		"userId": "anchor1", "roomId": "roomC",
	})
	if got := readMessageType(t, brConn, 3*time.Second); got != "remoteDescription" {
		t.Fatalf("broadcast response = %q", got)
	}
	waitForCondition(t, func() bool { return hub.GetBroadcaster(room) != nil }, "broadcaster registration")

	r := hub.getRoom(room)
	r.roomMu.Lock()
	n := r.subscribers.Len()
	r.roomMu.Unlock()
	if n != 0 {
		t.Errorf("room subscriber count = %d, want 0 after leave", n)
	}
}

// --- controllable recorder adapters (web-package side of the contract) ---

// failingStartRecorder makes Start fail so the test can verify the server
// never leaves a half-initialized recorder and rejects later packets.
type failingStartRecorder struct {
	mu         sync.Mutex
	startCalls int
	closeCalls int
}

var errStartup = errors.New("simulated recorder startup failure")

func (f *failingStartRecorder) Start() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startCalls++
	return errStartup
}
func (f *failingStartRecorder) PushOpus(*rtp.Packet) error { return wrtc.ErrRecorderClosed }
func (f *failingStartRecorder) PushVP8(*rtp.Packet) error  { return wrtc.ErrRecorderClosed }
func (f *failingStartRecorder) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeCalls++
	return nil
}
func (f *failingStartRecorder) Closed() bool { return true }
func (f *failingStartRecorder) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.startCalls, f.closeCalls
}

// Recording startup failure through the injected adapter must not crash the
// server; the session's recorder is sealed and Close stays idempotent.
func TestHTTPRecorderStartupFailure(t *testing.T) {
	failing := &failingStartRecorder{}
	prev := wrtc.SetRecorderFactory(func(b *wrtc.Broadcaster) wrtc.Recorder {
		return wrtc.NewLifecycleRecorderForTest(failing)
	})
	defer wrtc.SetRecorderFactory(prev)

	server, hub := startTestHTTPHub(t)
	conn := wsDial(t, server)
	writeJSON(t, conn, map[string]string{
		"type": "broadcastRequest", "message": b64Offer(),
		"userId": "anchor1", "roomId": "roomD",
	})
	if got := readMessageType(t, conn, 3*time.Second); got != "remoteDescription" {
		t.Fatalf("response = %q", got)
	}

	var b *wrtc.Broadcaster
	waitForCondition(t, func() bool {
		b = hub.GetBroadcaster("roomD_anchor1")
		return b != nil
	}, "broadcaster registration")

	// No packet can be accepted by a failed-start recorder, and close is
	// idempotent even under repeated teardown triggers.
	if err := b.Recorder.PushOpus(&rtp.Packet{}); !errors.Is(err, wrtc.ErrRecorderClosed) {
		t.Errorf("PushOpus after failed start = %v, want ErrRecorderClosed", err)
	}
	_ = b.Recorder.Close()
	_ = b.Recorder.Close()
	if !b.Recorder.Closed() {
		t.Error("recorder must report closed")
	}
	starts, closes := failing.counts()
	if starts != 1 {
		t.Errorf("Start calls = %d, want 1 (no retry after failure)", starts)
	}
	if closes != 1 {
		t.Errorf("adapter Close calls = %d, want 1 (failure cleanup only)", closes)
	}
}

// writeTrackingRecorder counts packets that reach the adapter, including any
// attempted after Close, so a test can assert the lifecycle wrapper blocks
// writes to a closed writer.
type writeTrackingRecorder struct {
	mu         sync.Mutex
	closed     bool
	opus       int
	vp8        int
	afterClose int
}

func (w *writeTrackingRecorder) Start() error { return nil }
func (w *writeTrackingRecorder) PushOpus(*rtp.Packet) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		w.afterClose++
		return wrtc.ErrRecorderClosed
	}
	w.opus++
	return nil
}
func (w *writeTrackingRecorder) PushVP8(*rtp.Packet) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		w.afterClose++
		return wrtc.ErrRecorderClosed
	}
	w.vp8++
	return nil
}
func (w *writeTrackingRecorder) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	return nil
}
func (w *writeTrackingRecorder) Closed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closed
}
func (w *writeTrackingRecorder) snapshot() (opus, vp8, afterClose int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.opus, w.vp8, w.afterClose
}

// Once a session closes its recorder, later media must never reach the
// adapter writer; the wrapper rejects every post-close push.
func TestHTTPBlocksWritesAfterRecorderClose(t *testing.T) {
	tracker := &writeTrackingRecorder{}
	prev := wrtc.SetRecorderFactory(func(b *wrtc.Broadcaster) wrtc.Recorder {
		return wrtc.NewLifecycleRecorderForTest(tracker)
	})
	defer wrtc.SetRecorderFactory(prev)

	server, hub := startTestHTTPHub(t)
	conn := wsDial(t, server)
	writeJSON(t, conn, map[string]string{
		"type": "broadcastRequest", "message": b64Offer(),
		"userId": "anchor1", "roomId": "roomE",
	})
	if got := readMessageType(t, conn, 3*time.Second); got != "remoteDescription" {
		t.Fatalf("response = %q", got)
	}

	var b *wrtc.Broadcaster
	waitForCondition(t, func() bool {
		b = hub.GetBroadcaster("roomE_anchor1")
		return b != nil
	}, "broadcaster registration")

	// Media while alive is recorded.
	for i := 0; i < 3; i++ {
		if err := b.Recorder.PushOpus(&rtp.Packet{}); err != nil {
			t.Fatalf("PushOpus while open: %v", err)
		}
		if err := b.Recorder.PushVP8(&rtp.Packet{}); err != nil {
			t.Fatalf("PushVP8 while open: %v", err)
		}
	}

	// Teardown (here: explicit close, same path as timeout/disconnect).
	b.Close()

	for i := 0; i < 10; i++ {
		if err := b.Recorder.PushOpus(&rtp.Packet{}); !errors.Is(err, wrtc.ErrRecorderClosed) {
			t.Errorf("post-close PushOpus = %v, want ErrRecorderClosed", err)
		}
		if err := b.Recorder.PushVP8(&rtp.Packet{}); !errors.Is(err, wrtc.ErrRecorderClosed) {
			t.Errorf("post-close PushVP8 = %v, want ErrRecorderClosed", err)
		}
	}

	opus, vp8, afterClose := tracker.snapshot()
	if opus != 3 || vp8 != 3 {
		t.Errorf("recorded packets opus=%d vp8=%d, want 3/3", opus, vp8)
	}
	if afterClose != 0 {
		t.Errorf("adapter received %d writes after close; wrapper must block all", afterClose)
	}
}
