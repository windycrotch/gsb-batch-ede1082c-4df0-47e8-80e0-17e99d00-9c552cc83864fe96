package ws

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"game-server/internal/server/domain"
)

// newTestHub starts a hub with no Redis and returns a stop function.
func newTestHub(t *testing.T) *Hub {
	t.Helper()
	h := NewHub()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.Run(ctx, nil)
	return h
}

// waitClients polls until the room has the expected live client count.
func waitClients(t *testing.T, h *Hub, roomID string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.ClientCount(roomID) == want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("expected %d clients in %q, got %d", want, roomID, h.ClientCount(roomID))
}

// TestHub_BroadcastEvictsSlowConsumerDeterministically exercises the eviction
// path without network timing: a client whose Send buffer is full is removed,
// its channel is closed exactly once, a player_left is emitted, and healthy
// clients continue to receive events.
func TestHub_BroadcastEvictsSlowConsumerDeterministically(t *testing.T) {
	h := newTestHub(t)

	healthyGot := make(chan domain.EventType, 128)
	healthy := &Client{
		Hub: h, RoomID: "det", PlayerID: "healthy", Nickname: "healthy",
		Send: make(chan []byte, 64),
	}
	// Buffer of 1 with no reader: after the join broadcast it is full, so the
	// next broadcast evicts it.
	slow := &Client{
		Hub: h, RoomID: "det", PlayerID: "slow", Nickname: "slow",
		Send: make(chan []byte, 1),
	}

	go func() {
		for msg := range healthy.Send {
			var ev domain.Event
			if err := json.Unmarshal(msg, &ev); err == nil {
				select {
				case healthyGot <- ev.Type:
				default:
				}
			}
		}
	}()

	h.register <- healthy
	waitClients(t, h, "det", 1)
	h.register <- slow
	waitClients(t, h, "det", 2)

	// Drain the buffered join/move events we don't care about.
	time.Sleep(20 * time.Millisecond)

	// A single broadcast overflows the slow client's buffer and evicts it.
	h.BroadcastToRoom("det", domain.Event{
		Type: domain.EventPlayerMoved, RoomID: "det", PlayerID: "slow",
		Payload: map[string]float64{"x": 1, "y": 2}, Timestamp: time.Now(),
	})
	waitClients(t, h, "det", 1)

	players, _, _ := h.RoomSnapshot("det")
	if len(players) != 1 || players[0] != "healthy" {
		t.Fatalf("expected only healthy to remain, got %v", players)
	}

	// A second broadcast must not panic (double close) and must still reach the
	// healthy client.
	h.BroadcastToRoom("det", domain.Event{
		Type: domain.EventCoinCollected, RoomID: "det", PlayerID: "healthy",
		Timestamp: time.Now(),
	})

	deadline := time.After(2 * time.Second)
	for {
		select {
		case typ := <-healthyGot:
			if typ == domain.EventCoinCollected {
				return
			}
		case <-deadline:
			t.Fatal("healthy client did not receive event after slow client evicted")
		}
	}
}

// TestHub_ConcurrentBroadcastAndUnregisterIsRaceFree ensures broadcasts racing
// with client departures never send on or close a channel twice.
func TestHub_ConcurrentBroadcastAndUnregisterIsRaceFree(t *testing.T) {
	h := newTestHub(t)

	const n = 8
	var clients []*Client
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < n; i++ {
		c := &Client{
			Hub: h, RoomID: "race", PlayerID: "p" + string(rune('a'+i)),
			Nickname: "p", Send: make(chan []byte, 64),
		}
		clients = append(clients, c)
		// Drain each client immediately so registration broadcasts never fill
		// its buffer before the client is registered.
		wg.Add(1)
		go func(c *Client) {
			defer wg.Done()
			for {
				select {
				case <-c.Send:
				case <-stop:
					return
				}
			}
		}(c)
		h.register <- c
	}
	waitClients(t, h, "race", n)

	// Concurrently broadcast while unregistering clients.
	var prod sync.WaitGroup
	prod.Add(1)
	go func() {
		defer prod.Done()
		for i := 0; i < 200; i++ {
			h.BroadcastToRoom("race", domain.Event{
				Type: domain.EventPlayerMoved, RoomID: "race", PlayerID: "x",
				Timestamp: time.Now(),
			})
		}
	}()

	for _, c := range clients {
		h.retireClient(c)
	}
	prod.Wait()
	close(stop)
	wg.Wait()

	waitClients(t, h, "race", 0)
}
