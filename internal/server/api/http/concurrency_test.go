package http

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// TestConcurrentJoins_DoNotExceedCapacity hammers a room with far more
// concurrent joins than slots. Exactly max-players succeed; the rest receive
// 409 CONFLICT (never 500), and the final room membership is exactly the
// capacity with no duplicates.
func TestConcurrentJoins_DoNotExceedCapacity(t *testing.T) {
	server := setupServer(t)
	defer server.Close()

	const capacity = 5
	const attempts = 60

	resp := apiPost(t, server, "/create-room", fmt.Sprintf(`{"name":"tiny","max-players":%d}`, capacity))
	defer resp.Body.Close()
	roomID := decodeRoomID(t, resp)

	var ok, conflict, other int64
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			body := fmt.Sprintf(`{"roomId":"%s","playerId":"c-p%d"}`, roomID, i)
			r, err := http.Post(server.URL+"/join-room", "application/json", newReader(body))
			if err != nil {
				t.Errorf("request error: %v", err)
				return
			}
			defer r.Body.Close()
			switch r.StatusCode {
			case http.StatusOK:
				atomic.AddInt64(&ok, 1)
			case http.StatusConflict:
				atomic.AddInt64(&conflict, 1)
			default:
				atomic.AddInt64(&other, 1)
				t.Errorf("unexpected status %d for player %d", r.StatusCode, i)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if ok != capacity {
		t.Errorf("expected exactly %d successful joins, got %d", capacity, ok)
	}
	if conflict != attempts-capacity {
		t.Errorf("expected %d conflicts, got %d", attempts-capacity, conflict)
	}
	if other != 0 {
		t.Errorf("expected no non-2xx/409 responses, got %d", other)
	}

	// Final membership must be exactly capacity entries, all distinct.
	got := apiGet(t, server, "/get-room?roomId="+roomID)
	defer got.Body.Close()
	ar := decodeResponse(t, got)
	data, _ := json.Marshal(ar.Data)
	var room struct {
		PlayerIDs []string `json:"playerIds"`
	}
	if err := json.Unmarshal(data, &room); err != nil {
		t.Fatal(err)
	}
	if len(room.PlayerIDs) != capacity {
		t.Fatalf("expected %d players in room, got %d: %v", capacity, len(room.PlayerIDs), room.PlayerIDs)
	}
	seen := map[string]bool{}
	for _, pid := range room.PlayerIDs {
		if seen[pid] {
			t.Errorf("duplicate player %s in room", pid)
		}
		seen[pid] = true
	}
}

// TestConcurrentSamePlayerJoins_Unique ensures many concurrent joins for the
// same player yield exactly one success and the rest conflicts.
func TestConcurrentSamePlayerJoins_Unique(t *testing.T) {
	server := setupServer(t)
	defer server.Close()

	resp := apiPost(t, server, "/create-room", `{"name":"uniq","max-players":5}`)
	defer resp.Body.Close()
	roomID := decodeRoomID(t, resp)

	var ok int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			body := fmt.Sprintf(`{"roomId":"%s","playerId":"same"}`, roomID)
			r, err := http.Post(server.URL+"/join-room", "application/json", newReader(body))
			if err != nil {
				t.Errorf("request error: %v", err)
				return
			}
			defer r.Body.Close()
			if r.StatusCode == http.StatusOK {
				atomic.AddInt64(&ok, 1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if ok != 1 {
		t.Errorf("expected exactly 1 successful join, got %d", ok)
	}

	got := apiGet(t, server, "/get-room?roomId="+roomID)
	defer got.Body.Close()
	ar := decodeResponse(t, got)
	data, _ := json.Marshal(ar.Data)
	var room struct {
		PlayerIDs []string `json:"playerIds"`
	}
	json.Unmarshal(data, &room)
	if len(room.PlayerIDs) != 1 {
		t.Errorf("expected 1 player, got %d: %v", len(room.PlayerIDs), room.PlayerIDs)
	}
}

func decodeRoomID(t *testing.T, resp *http.Response) string {
	t.Helper()
	ar := decodeResponse(t, resp)
	data, _ := json.Marshal(ar.Data)
	var room struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &room); err != nil {
		t.Fatal(err)
	}
	if room.ID == "" {
		t.Fatal("empty room id")
	}
	return room.ID
}

func newReader(s string) *strings.Reader { return strings.NewReader(s) }
