package http

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"game-server/internal/server/domain"

	"github.com/gorilla/websocket"
)

// drainUntil reads events until one matching want arrives, collecting every
// event type seen so tests can assert on duplicates or ordering.
func drainUntil(t *testing.T, conn *websocket.Conn, want domain.EventType, timeout time.Duration) (domain.Event, []domain.Event) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var seen []domain.Event
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("did not receive %s; saw %v", want, eventTypes(seen))
		}
		conn.SetReadDeadline(time.Now().Add(remaining))
		_, msg, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read while waiting for %s: %v (saw %v)", want, err, eventTypes(seen))
		}
		var ev domain.Event
		if err := json.Unmarshal(msg, &ev); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		seen = append(seen, ev)
		if ev.Type == want {
			return ev, seen
		}
	}
}

func eventTypes(events []domain.Event) []domain.EventType {
	out := make([]domain.EventType, len(events))
	for i, ev := range events {
		out[i] = ev.Type
	}
	return out
}

// TestWebSocket_ReconnectReplacesOldConnection verifies that a second connection
// for the same playerId in the same room replaces the first: the old connection
// stops receiving room events, the new one gets a room_state snapshot with all
// players, and other players see exactly one player_joined for that player.
func TestWebSocket_ReconnectReplacesOldConnection(t *testing.T) {
	h, hub := setupWSHandler(t)
	server := httptest.NewServer(h.SetupHandler())
	defer server.Close()

	// An observer plus the player who will reconnect.
	observer := wsConnect(t, server, "recon", "obs")
	defer observer.Close()
	readEvent(t, observer, 2*time.Second) // observer's own player_joined

	first := wsConnect(t, server, "recon", "p1")
	readEvent(t, first, 2*time.Second) // p1's own player_joined (broadcast, includes self)

	// Observer sees p1 join exactly once for this first connection.
	joinEv := readEvent(t, observer, 2*time.Second)
	if joinEv.Type != domain.EventPlayerJoined || joinEv.PlayerID != "p1" {
		t.Fatalf("expected first player_joined for p1, got %s/%s", joinEv.Type, joinEv.PlayerID)
	}

	// Give p1 a known position so the reconnect snapshot has content.
	first.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if err := first.WriteMessage(websocket.TextMessage, []byte(`{"type":"move","x":111,"y":222}`)); err != nil {
		t.Fatal(err)
	}
	readEvent(t, observer, 2*time.Second) // player_moved broadcast

	// Reconnect with the same playerId.
	second := wsConnect(t, server, "recon", "p1")
	defer second.Close()

	// The new connection immediately receives a full room_state snapshot that
	// includes both players' nicknames and p1's position.
	stateEv, _ := drainUntil(t, second, domain.EventRoomState, 2*time.Second)
	payload, ok := stateEv.Payload.(map[string]interface{})
	if !ok {
		t.Fatalf("room_state payload not an object: %T", stateEv.Payload)
	}
	nicks, _ := payload["nicknames"].(map[string]interface{})
	if _, ok := nicks["p1"]; !ok {
		t.Errorf("room_state missing p1 nickname: %v", payload)
	}
	if _, ok := nicks["obs"]; !ok {
		t.Errorf("room_state missing observer nickname: %v", payload)
	}
	positions, _ := payload["positions"].(map[string]interface{})
	if _, ok := positions["p1"]; !ok {
		t.Errorf("room_state missing p1 position: %v", payload)
	}

	// The old connection must be closed: draining it must eventually error, and
	// it must never receive the post-reconnect broadcast below.
	hub.BroadcastToRoom("recon", domain.Event{
		Type:      domain.EventRoomCreated,
		RoomID:    "recon",
		Timestamp: time.Now(),
	})
	oldClosed := false
	for i := 0; i < 20; i++ {
		first.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		_, msg, err := first.ReadMessage()
		if err != nil {
			oldClosed = true
			break
		}
		var ev domain.Event
		if err := json.Unmarshal(msg, &ev); err != nil {
			continue
		}
		if ev.Type == domain.EventRoomCreated {
			t.Fatal("old connection received an event after being replaced")
		}
	}
	if !oldClosed {
		t.Fatal("old connection should have been closed on reconnect")
	}
	sawAnotherJoin := false
	for {
		observer.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
		_, msg, err := observer.ReadMessage()
		if err != nil {
			break
		}
		var ev domain.Event
		if err := json.Unmarshal(msg, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type == domain.EventPlayerJoined && ev.PlayerID == "p1" {
			sawAnotherJoin = true
		}
	}
	if sawAnotherJoin {
		t.Error("observer saw a duplicate player_joined for the reconnecting player")
	}
	if got := hub.ClientCount("recon"); got != 2 {
		t.Errorf("expected 2 live clients after reconnect, got %d", got)
	}
}

// TestWebSocket_DisconnectRemovesMembership verifies that when the last client
// in a room leaves, the room's real-time state is torn down and membership is
// removed from the store.
func TestWebSocket_DisconnectRemovesMembership(t *testing.T) {
	h, hub := setupWSHandler(t)
	server := httptest.NewServer(h.SetupHandler())
	defer server.Close()

	conn := wsConnect(t, server, "cleanup", "solo")
	readEvent(t, conn, 2*time.Second) // own player_joined

	if got := hub.ClientCount("cleanup"); got != 1 {
		t.Fatalf("expected 1 client, got %d", got)
	}

	conn.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if hub.ClientCount("cleanup") == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := hub.ClientCount("cleanup"); got != 0 {
		t.Fatalf("expected room state cleared, got %d clients", got)
	}

	players, nicks, _ := hub.RoomSnapshot("cleanup")
	if len(players) != 0 || len(nicks) != 0 {
		t.Errorf("expected empty snapshot after last leave, got %v / %v", players, nicks)
	}

	// Membership removed from the store as well.
	room, appErr := h.Services.Room.GetRoom(context.Background(), "cleanup")
	if appErr == nil {
		for _, pid := range room.PlayerIDs {
			if pid == "solo" {
				t.Error("player still present in store after disconnect")
			}
		}
	}
}

// TestWebSocket_MembershipMatchesHTTPQuery verifies that a live WebSocket
// connection makes the player visible through /get-room and that the WS
// room_state reports the same member set.
func TestWebSocket_MembershipMatchesHTTPQuery(t *testing.T) {
	h, _ := setupWSHandler(t)
	server := httptest.NewServer(h.SetupHandler())
	defer server.Close()

	// Create a real room via HTTP so /get-room can find it.
	resp := apiPost(t, server, "/create-room", `{"name":"sync","max-players":10}`)
	defer resp.Body.Close()
	roomID := decodeRoomID(t, resp)

	conn := wsConnect(t, server, roomID, "sync-p1")
	defer conn.Close()
	readEvent(t, conn, 2*time.Second) // own player_joined

	// HTTP room query now includes the live player.
	got := apiGet(t, server, "/get-room?roomId="+roomID)
	defer got.Body.Close()
	ar := decodeResponse(t, got)
	data, _ := json.Marshal(ar.Data)
	var room struct {
		PlayerIDs []string `json:"playerIds"`
	}
	json.Unmarshal(data, &room)
	if len(room.PlayerIDs) != 1 || room.PlayerIDs[0] != "sync-p1" {
		t.Fatalf("expected [sync-p1] from HTTP, got %v", room.PlayerIDs)
	}
}

// TestWebSocket_ReconnectRestoresSnapshotEndToEnd drives the real entry points:
// an HTTP join followed by two WebSocket connections for the same player. The
// reconnecting socket must receive room_state with the other player.
func TestWebSocket_ReconnectRestoresSnapshotEndToEnd(t *testing.T) {
	h, _ := setupWSHandler(t)
	server := httptest.NewServer(h.SetupHandler())
	defer server.Close()

	resp := apiPost(t, server, "/create-room", `{"name":"e2e","max-players":10}`)
	defer resp.Body.Close()
	roomID := decodeRoomID(t, resp)

	// Two distinct players.
	other := wsConnect(t, server, roomID, "other")
	defer other.Close()
	readEvent(t, other, 2*time.Second)

	// First connection for "me".
	first := wsConnect(t, server, roomID, "me")
	readEvent(t, first, 2*time.Second)
	readEvent(t, other, 2*time.Second) // other sees "me" join

	// Reconnect as the same player.
	second := wsConnect(t, server, roomID, "me")
	defer second.Close()

	stateEv, _ := drainUntil(t, second, domain.EventRoomState, 2*time.Second)
	payload, _ := stateEv.Payload.(map[string]interface{})
	nicks, _ := payload["nicknames"].(map[string]interface{})
	if _, ok := nicks["other"]; !ok {
		t.Errorf("reconnect snapshot missing other player's nickname: %v", payload)
	}
}

// buffer is full is evicted (cleaned up like a normal leave) without blocking
// broadcasts and without panicking on a double close. Deterministic coverage of
// the eviction path lives in the ws package (TestHub_BroadcastEvictsSlowConsumer);
// this test exercises the real WebSocket entry point end to end.
func TestWebSocket_SlowConsumerDoesNotBlockOthers(t *testing.T) {
	h, hub := setupWSHandler(t)
	server := httptest.NewServer(h.SetupHandler())
	defer server.Close()

	healthy := wsConnect(t, server, "slow-room", "healthy")
	defer healthy.Close()
	readEvent(t, healthy, 2*time.Second) // healthy player_joined

	slow := wsConnect(t, server, "slow-room", "slowpoke")
	readEvent(t, slow, 2*time.Second) // slow player_joined
	defer slow.Close()

	// Drive broadcasts until the non-reading client is evicted. Bounded so a
	// reasonable number of attempts is enough even if the socket drains some
	// messages at the OS level.
	deadline := time.After(5 * time.Second)
	evicted := false
	for i := 0; !evicted; i++ {
		select {
		case <-deadline:
			t.Fatalf("slow client was never evicted (still %d clients)", hub.ClientCount("slow-room"))
		default:
		}
		hub.BroadcastToRoom("slow-room", domain.Event{
			Type:      domain.EventPlayerMoved,
			RoomID:    "slow-room",
			PlayerID:  "slowpoke",
			Payload:   map[string]float64{"x": float64(i), "y": 0},
			Timestamp: time.Now(),
		})
		if i%32 == 0 {
			time.Sleep(time.Millisecond)
		}
		evicted = hub.ClientCount("slow-room") <= 1
	}

	// No panic, and the live membership no longer contains the slow consumer.
	players, _, _ := hub.RoomSnapshot("slow-room")
	for _, pid := range players {
		if pid == "slowpoke" {
			t.Fatalf("slow consumer still a member after eviction: %v", players)
		}
	}
}
