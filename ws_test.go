package main

import (
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func newWSTestServer(t *testing.T) (*hub, *httptest.Server) {
	t.Helper()

	h := newHub(frameWidth, frameHeight)
	go h.run()
	srv := httptest.NewServer(newMux(h))

	t.Cleanup(func() {
		srv.Close()
		h.Close()
	})
	return h, srv
}

func wsURL(srv *httptest.Server) string {
	return strings.Replace(srv.URL, "http://", "ws://", 1) + "/websocket"
}

func dial(t *testing.T, srv *httptest.Server) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(srv), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return conn
}

// readFragment reads one binary websocket message within the timeout.
func readFragment(t *testing.T, conn *websocket.Conn, timeout time.Duration) []byte {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(timeout))
	mt, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read message: %v", err)
	}
	if mt != websocket.BinaryMessage {
		t.Fatalf("message type = %d, want binary", mt)
	}
	return msg
}

// TestWSNewViewerWaitsForKeyframe: over a real websocket, the browser
// receives the init segment, then nothing until an IDR is produced.
func TestWSNewViewerWaitsForKeyframe(t *testing.T) {
	h, srv := newWSTestServer(t)

	// Negative check on its own short-lived connection: a timed-out
	// ReadMessage still owns the socket read internally, so reusing that
	// connection could swallow the next frame. A separate connection
	// keeps this assertion isolated.
	gated := dial(t, srv)
	readFragment(t, gated, time.Second) // init segment
	h.ingest(pNAL(0x01))
	h.ingest(pNAL(0x02))
	gated.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if _, _, err := gated.ReadMessage(); err == nil {
		t.Fatal("browser received a fragment before the keyframe")
	} else if !isTimeout(err) {
		t.Fatalf("unexpected read error: %v", err)
	}
	gated.Close()

	// Positive path on a fresh connection.
	conn := dial(t, srv)
	defer conn.Close()

	initSeg := readFragment(t, conn, time.Second)
	boxes := parseBoxes(t, initSeg)
	if len(boxes) < 2 || boxes[0].typ != "ftyp" || boxes[1].typ != "moov" {
		t.Fatalf("init segment boxes = %v", boxTypes(boxes))
	}

	// IDR arrives first, followed by P frames with monotonic sequence.
	h.ingest(idrNAL(0x03))
	frag := parseFragment(t, readFragment(t, conn, time.Second))
	if frag.seq != 1 || frag.nal[0]&0x1f != nalTypeIDRCodedSlice {
		t.Fatalf("first media fragment: seq=%d nal=%#x", frag.seq, frag.nal[0])
	}

	for i := 0; i < 5; i++ {
		h.ingest(pNAL(byte(0x10 + i)))
		next := parseFragment(t, readFragment(t, conn, time.Second))
		if next.seq != frag.seq+uint32(i)+1 {
			t.Fatalf("seq jump: want %d got %d",
				frag.seq+uint32(i)+1, next.seq)
		}
		if next.baseDecode <= frag.baseDecode {
			t.Fatal("decode time did not advance")
		}
	}
}

func isTimeout(err error) bool {
	type timeoutError interface{ Timeout() bool }
	te, ok := err.(timeoutError)
	return ok && te.Timeout()
}

// TestWSDisconnectIsSafe: closing a browser tab must release the
// viewer, must not crash the server, and must not disturb other viewers.
func TestWSDisconnectIsSafe(t *testing.T) {
	h, srv := newWSTestServer(t)

	connA := dial(t, srv)
	connB := dial(t, srv)
	defer connB.Close()

	readFragment(t, connA, time.Second) // init segments
	readFragment(t, connB, time.Second)
	eventually(t, time.Second, func() bool { return h.viewerCount() == 2 })

	// Viewer A closes its page (plus extra closes: must be harmless).
	connA.Close()
	connA.Close()

	eventually(t, time.Second, func() bool { return h.viewerCount() == 1 })

	// Viewer B keeps streaming with a continuous, monotonic timeline.
	h.ingest(idrNAL(0x40))
	first := parseFragment(t, readFragment(t, connB, time.Second))
	for i := 0; i < 10; i++ {
		h.ingest(pNAL(byte(0x50 + i)))
		frag := parseFragment(t, readFragment(t, connB, time.Second))
		if frag.seq != first.seq+uint32(i)+1 {
			t.Fatalf("surviving viewer seq = %d, want %d",
				frag.seq, first.seq+uint32(i)+1)
		}
	}
}

// TestWSReconnectIsFresh: a reconnecting browser is a brand-new
// playback session: fresh init segment, seq restart at 1, no keyframe
// state inherited, no late frames from the old connection.
func TestWSReconnectIsFresh(t *testing.T) {
	h, srv := newWSTestServer(t)

	old := dial(t, srv)
	readFragment(t, old, time.Second)
	h.ingest(idrNAL(0x60))
	parseFragment(t, readFragment(t, old, time.Second))
	old.Close()
	eventually(t, time.Second, func() bool { return h.viewerCount() == 0 })

	// Frames produced while nobody (or only the dead connection) is
	// attached must not be replayed to the new connection.
	h.ingest(pNAL(0x61))
	h.ingest(idrNAL(0x62))

	// Gated check on a throwaway connection: a timed-out read still
	// owns the socket, so it must not share a connection with the frame
	// we want to read afterwards.
	probe := dial(t, srv)
	readFragment(t, probe, time.Second)
	h.ingest(pNAL(0x63)) // new session has no IDR yet: must be gated
	probe.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if _, _, err := probe.ReadMessage(); err == nil {
		t.Fatal("reconnected viewer received a frame before a keyframe")
	} else if !isTimeout(err) {
		t.Fatalf("unexpected read error: %v", err)
	}
	probe.Close()

	// Positive reconnect path on its own fresh connection.
	fresh := dial(t, srv)
	defer fresh.Close()
	readFragment(t, fresh, time.Second) // new init segment

	h.ingest(idrNAL(0x64))
	frag := parseFragment(t, readFragment(t, fresh, time.Second))
	if frag.seq != 1 {
		t.Fatalf("reconnected seq = %d, want 1", frag.seq)
	}
	if frag.nal[1] != 0x64 {
		t.Fatalf("reconnected viewer got stale frame %#x, want 0x64",
			frag.nal[1])
	}
}

// TestWSConcurrentClients: many browsers connect, churn and disconnect
// simultaneously; remaining streams stay correct and the server survives.
func TestWSConcurrentClients(t *testing.T) {
	h, srv := newWSTestServer(t)

	const clients = 10
	var wg sync.WaitGroup
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for round := 0; round < 3; round++ {
				conn := dial(t, srv)
				readFragment(t, conn, 2*time.Second)

				h.ingest(idrNAL(byte(id)))
				frag := parseFragment(t,
					readFragment(t, conn, 2*time.Second))
				if frag.seq != 1 {
					t.Errorf("client %d round %d seq=%d want 1",
						id, round, frag.seq)
					conn.Close()
					return
				}
				// Every fresh session's first fragment must be a keyframe;
				// which viewer's IDR unlocks it is irrelevant because all
				// viewers share the same broadcast timeline.
				if frag.nal[0]&0x1f != nalTypeIDRCodedSlice {
					t.Errorf("client %d round %d did not start on an IDR: %#x",
						id, round, frag.nal[0])
					conn.Close()
					return
				}

				// Follow with a P frame: must be seq 2.
				h.ingest(pNAL(byte(0x80 + id)))
				next := parseFragment(t,
					readFragment(t, conn, 2*time.Second))
				if next.seq != 2 {
					t.Errorf("client %d round %d second seq=%d want 2",
						id, round, next.seq)
					conn.Close()
					return
				}
				conn.Close()
				conn.Close() // duplicate close must be harmless
			}
		}(i)
	}
	wg.Wait()

	eventually(t, 2*time.Second, func() bool { return h.viewerCount() == 0 })

	// The hub must still serve a brand-new viewer normally.
	conn := dial(t, srv)
	defer conn.Close()
	readFragment(t, conn, time.Second)
	h.ingest(idrNAL(0x90))
	frag := parseFragment(t, readFragment(t, conn, time.Second))
	if frag.seq != 1 {
		t.Fatalf("post-churn viewer seq = %d, want 1", frag.seq)
	}
}

// TestWSServerShutdown: closing the hub while browsers are connected
// closes their sessions without panicking.
func TestWSServerShutdown(t *testing.T) {
	h, srv := newWSTestServer(t)

	var conns []*websocket.Conn
	for i := 0; i < 4; i++ {
		c := dial(t, srv)
		readFragment(t, c, time.Second)
		conns = append(conns, c)
	}

	h.Close() // releases every viewer

	deadline := time.Now().Add(2 * time.Second)
	for _, c := range conns {
		c.SetReadDeadline(deadline)
		if _, _, err := c.ReadMessage(); err == nil {
			t.Fatal("expected connection to end after hub shutdown")
		}
		c.Close()
	}
}

// TestStaticPageStillServed: the existing page resource behavior is
// preserved: "/" serves the demo page and its assets from web/static.
func TestStaticPageStillServed(t *testing.T) {
	_, srv := newWSTestServer(t)

	for _, path := range []string{"/", "/index.html", "/demo.js", "/demo.css"} {
		resp, err := srv.Client().Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s status = %d, want 200", path, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

// TestNoViewerGoroutineLeak: churn connections and make sure the
// per-connection goroutines actually go away.
func TestNoViewerGoroutineLeak(t *testing.T) {
	_, srv := newWSTestServer(t)

	before := runtime.NumGoroutine()
	for i := 0; i < 20; i++ {
		c := dial(t, srv)
		readFragment(t, c, time.Second)
		c.Close()
	}
	eventually(t, 3*time.Second, func() bool {
		return runtime.NumGoroutine() <= before+2
	})
}
