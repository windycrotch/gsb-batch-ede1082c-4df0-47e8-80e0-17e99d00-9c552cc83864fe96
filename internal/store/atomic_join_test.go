package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"game-server/internal/server/domain"
)

func TestMemoryStore_JoinRoom_AtomicCapacity(t *testing.T) {
	s := NewMemoryStore()
	ctx := context.Background()

	const capacity = 7
	const attempts = 100
	room := domain.Room{ID: "r1", Name: "cap", MaxPlayers: capacity}
	if err := s.CreateRoom(ctx, room); err != nil {
		t.Fatal(err)
	}

	var ok, full, already int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			err := s.JoinRoom(ctx, "r1", fmt.Sprintf("p%d", i))
			switch {
			case err == nil:
				atomic.AddInt64(&ok, 1)
			case errors.Is(err, ErrRoomFull):
				atomic.AddInt64(&full, 1)
			case errors.Is(err, ErrAlreadyMember):
				atomic.AddInt64(&already, 1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if ok != capacity {
		t.Errorf("expected %d successful joins, got %d", capacity, ok)
	}
	if full != attempts-capacity {
		t.Errorf("expected %d room-full results, got %d", attempts-capacity, full)
	}
	if already != 0 {
		t.Errorf("expected no duplicate results, got %d", already)
	}

	got, err := s.GetRoom(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.PlayerIDs) != capacity {
		t.Errorf("expected %d members, got %d", capacity, len(got.PlayerIDs))
	}
}

func TestMemoryStore_JoinRoom_Unlimited(t *testing.T) {
	s := NewMemoryStore()
	ctx := context.Background()
	if err := s.CreateRoom(ctx, domain.Room{ID: "r", Name: "open", MaxPlayers: 0}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 500; i++ {
		if err := s.JoinRoom(ctx, "r", fmt.Sprintf("p%d", i)); err != nil {
			t.Fatalf("join %d: %v", i, err)
		}
	}
	got, _ := s.GetRoom(ctx, "r")
	if len(got.PlayerIDs) != 500 {
		t.Errorf("expected 500 members, got %d", len(got.PlayerIDs))
	}
}

func TestMemoryStore_JoinRoom_AlreadyMember(t *testing.T) {
	s := NewMemoryStore()
	ctx := context.Background()
	s.CreateRoom(ctx, domain.Room{ID: "r", Name: "x", MaxPlayers: 5})
	if err := s.JoinRoom(ctx, "r", "p1"); err != nil {
		t.Fatal(err)
	}
	err := s.JoinRoom(ctx, "r", "p1")
	if !errors.Is(err, ErrAlreadyMember) {
		t.Errorf("expected ErrAlreadyMember, got %v", err)
	}
}

func TestMemoryStore_JoinRoom_RoomNotFound(t *testing.T) {
	s := NewMemoryStore()
	err := s.JoinRoom(context.Background(), "missing", "p1")
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
}

func TestMemoryStore_RemovePlayerFromRoom(t *testing.T) {
	s := NewMemoryStore()
	ctx := context.Background()
	s.CreateRoom(ctx, domain.Room{ID: "r", Name: "x", MaxPlayers: 5})
	s.JoinRoom(ctx, "r", "p1")
	s.JoinRoom(ctx, "r", "p2")

	if err := s.RemovePlayerFromRoom(ctx, "r", "p1"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetRoom(ctx, "r")
	if len(got.PlayerIDs) != 1 || got.PlayerIDs[0] != "p2" {
		t.Errorf("expected only p2 to remain, got %v", got.PlayerIDs)
	}

	// Idempotent: removing absent player is a no-op.
	if err := s.RemovePlayerFromRoom(ctx, "r", "ghost"); err != nil {
		t.Errorf("expected no error removing absent player, got %v", err)
	}
	got, _ = s.GetRoom(ctx, "r")
	if len(got.PlayerIDs) != 1 {
		t.Errorf("expected membership unchanged, got %v", got.PlayerIDs)
	}

	// Room gone: returns ErrNotFound.
	if err := s.RemovePlayerFromRoom(ctx, "missing", "p1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
}

// TestMemoryStore_GetRoom_IsolatedCopy ensures a caller cannot mutate the
// stored membership slice through the returned value.
func TestMemoryStore_GetRoom_IsolatedCopy(t *testing.T) {
	s := NewMemoryStore()
	ctx := context.Background()
	s.CreateRoom(ctx, domain.Room{ID: "r", Name: "x", MaxPlayers: 5})
	s.JoinRoom(ctx, "r", "p1")

	got, _ := s.GetRoom(ctx, "r")
	got.PlayerIDs[0] = "mutated"

	again, _ := s.GetRoom(ctx, "r")
	if again.PlayerIDs[0] != "p1" {
		t.Errorf("store membership was mutated through GetRoom result: %v", again.PlayerIDs)
	}
}
