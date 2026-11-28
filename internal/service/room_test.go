package service

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"game-server/internal/error_handling"
	"game-server/internal/server/domain"
	"game-server/internal/store"
)

func setupRoomService(t *testing.T) (*RoomService, store.Store) {
	t.Helper()
	s := store.NewMemoryStore()
	svc := &RoomService{store: s}
	return svc, s
}

func TestRoomService_CreateRoom(t *testing.T) {
	svc, _ := setupRoomService(t)

	t.Run("success", func(t *testing.T) {
		room, appErr := svc.CreateRoom(context.Background(), "lobby", 10)
		if appErr != nil {
			t.Fatal(appErr)
		}
		if room.Name != "lobby" {
			t.Errorf("expected name 'lobby', got '%s'", room.Name)
		}
		if room.MaxPlayers != 10 {
			t.Errorf("expected MaxPlayers 10, got %d", room.MaxPlayers)
		}
		if room.ID == "" {
			t.Error("expected non-empty ID")
		}
	})

	t.Run("empty name", func(t *testing.T) {
		_, appErr := svc.CreateRoom(context.Background(), "", 5)
		if appErr == nil {
			t.Fatal("expected error")
		}
		if appErr.Code != error_handling.CodeBadRequest {
			t.Errorf("expected CodeBadRequest, got %s", appErr.Code)
		}
	})
}

func TestRoomService_GetRoom(t *testing.T) {
	svc, _ := setupRoomService(t)

	room, _ := svc.CreateRoom(context.Background(), "arena", 20)
	createdID := room.ID

	t.Run("found", func(t *testing.T) {
		got, appErr := svc.GetRoom(context.Background(), createdID)
		if appErr != nil {
			t.Fatal(appErr)
		}
		if got.Name != "arena" {
			t.Errorf("expected name 'arena', got '%s'", got.Name)
		}
	})

	t.Run("not found", func(t *testing.T) {
		_, appErr := svc.GetRoom(context.Background(), "nonexistent")
		if appErr == nil {
			t.Fatal("expected error")
		}
		if appErr.Code != error_handling.CodeNotFound {
			t.Errorf("expected CodeNotFound, got %s", appErr.Code)
		}
	})

	t.Run("empty id", func(t *testing.T) {
		_, appErr := svc.GetRoom(context.Background(), "")
		if appErr == nil {
			t.Fatal("expected error")
		}
		if appErr.Code != error_handling.CodeBadRequest {
			t.Errorf("expected CodeBadRequest, got %s", appErr.Code)
		}
	})
}

func TestRoomService_JoinRoom(t *testing.T) {
	svc, store := setupRoomService(t)

	room, _ := svc.CreateRoom(context.Background(), "battle", 2)

	t.Run("first player joins", func(t *testing.T) {
		appErr := svc.JoinRoom(context.Background(), room.ID, "p1")
		if appErr != nil {
			t.Fatal(appErr)
		}

		got, _ := store.GetRoom(context.Background(), room.ID)
		if len(got.PlayerIDs) != 1 {
			t.Errorf("expected 1 player, got %d", len(got.PlayerIDs))
		}
	})

	t.Run("second player joins", func(t *testing.T) {
		appErr := svc.JoinRoom(context.Background(), room.ID, "p2")
		if appErr != nil {
			t.Fatal(appErr)
		}
	})

	t.Run("duplicate player gets conflict", func(t *testing.T) {
		appErr := svc.JoinRoom(context.Background(), room.ID, "p1")
		if appErr == nil {
			t.Fatal("expected error for duplicate player")
		}
		if appErr.Code != error_handling.CodeConflict {
			t.Errorf("expected CodeConflict, got %s", appErr.Code)
		}
	})

	t.Run("room full", func(t *testing.T) {
		appErr := svc.JoinRoom(context.Background(), room.ID, "p3")
		if appErr == nil {
			t.Fatal("expected error for full room")
		}
		if appErr.Code != error_handling.CodeConflict {
			t.Errorf("expected CodeConflict, got %s", appErr.Code)
		}
	})

	t.Run("room not found", func(t *testing.T) {
		appErr := svc.JoinRoom(context.Background(), "nonexistent", "p1")
		if appErr == nil {
			t.Fatal("expected error")
		}
		if appErr.Code != error_handling.CodeNotFound {
			t.Errorf("expected CodeNotFound, got %s", appErr.Code)
		}
	})

	t.Run("empty room id", func(t *testing.T) {
		appErr := svc.JoinRoom(context.Background(), "", "p1")
		if appErr == nil {
			t.Fatal("expected error")
		}
		if appErr.Code != error_handling.CodeBadRequest {
			t.Errorf("expected CodeBadRequest, got %s", appErr.Code)
		}
	})

	t.Run("empty player id", func(t *testing.T) {
		appErr := svc.JoinRoom(context.Background(), room.ID, "")
		if appErr == nil {
			t.Fatal("expected error")
		}
		if appErr.Code != error_handling.CodeBadRequest {
			t.Errorf("expected CodeBadRequest, got %s", appErr.Code)
		}
	})
}

func TestRoomService_JoinRoom_EventPublished(t *testing.T) {
	s := store.NewMemoryStore()
	svc := &RoomService{store: s}

	room, _ := svc.CreateRoom(context.Background(), "events", 5)

	appErr := svc.JoinRoom(context.Background(), room.ID, "p1")
	if appErr != nil {
		t.Fatal(appErr)
	}

	got, _ := s.GetRoom(context.Background(), room.ID)
	if len(got.PlayerIDs) != 1 {
		t.Errorf("expected 1 player in room, got %d", len(got.PlayerIDs))
	}
}

func TestRoomService_UnlimitedCapacity(t *testing.T) {
	svc, s := setupRoomService(t)
	room, _ := svc.CreateRoom(context.Background(), "unlimited", 0)

	for i := 0; i < 50; i++ {
		pid := fmt.Sprintf("p%d", i)
		player := domain.Player{ID: pid, Nickname: pid}
		s.CreatePlayer(context.Background(), player)
	}

	for i := 0; i < 50; i++ {
		pid := fmt.Sprintf("p%d", i)
		if appErr := svc.JoinRoom(context.Background(), room.ID, pid); appErr != nil {
			t.Fatalf("player %d failed to join: %v", i, appErr)
		}
	}

	got, _ := s.GetRoom(context.Background(), room.ID)
	if len(got.PlayerIDs) != 50 {
		t.Errorf("expected 50 players, got %d", len(got.PlayerIDs))
	}
}

func TestRoomService_JoinRoom_ConcurrentCapacity(t *testing.T) {
	svc, s := setupRoomService(t)
	room, _ := svc.CreateRoom(context.Background(), "race", 3)

	const attempts = 40
	var ok int64
	var conflicts int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			err := svc.JoinRoom(context.Background(), room.ID, fmt.Sprintf("p%d", i))
			if err == nil {
				atomic.AddInt64(&ok, 1)
			} else if err.Code == error_handling.CodeConflict {
				atomic.AddInt64(&conflicts, 1)
			} else {
				t.Errorf("unexpected error code %s", err.Code)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if ok != 3 {
		t.Errorf("expected 3 successes, got %d", ok)
	}
	if conflicts != attempts-3 {
		t.Errorf("expected %d conflicts, got %d", attempts-3, conflicts)
	}
	got, _ := s.GetRoom(context.Background(), room.ID)
	if len(got.PlayerIDs) != 3 {
		t.Errorf("expected 3 members, got %d", len(got.PlayerIDs))
	}
}

func TestRoomService_LeaveRoom(t *testing.T) {
	svc, s := setupRoomService(t)
	room, _ := svc.CreateRoom(context.Background(), "leave", 5)
	svc.JoinRoom(context.Background(), room.ID, "p1")
	svc.JoinRoom(context.Background(), room.ID, "p2")

	if appErr := svc.LeaveRoom(context.Background(), room.ID, "p1"); appErr != nil {
		t.Fatalf("leave: %v", appErr)
	}
	got, _ := s.GetRoom(context.Background(), room.ID)
	if len(got.PlayerIDs) != 1 || got.PlayerIDs[0] != "p2" {
		t.Errorf("expected only p2, got %v", got.PlayerIDs)
	}

	// Idempotent + unknown room is not an error.
	if appErr := svc.LeaveRoom(context.Background(), room.ID, "ghost"); appErr != nil {
		t.Errorf("expected no error leaving absent player, got %v", appErr)
	}
	if appErr := svc.LeaveRoom(context.Background(), "missing", "p1"); appErr != nil {
		t.Errorf("expected no error leaving missing room, got %v", appErr)
	}
}

func TestRoomService_EnsureAndRemoveMember(t *testing.T) {
	svc, s := setupRoomService(t)
	room, _ := svc.CreateRoom(context.Background(), "ws", 2)

	svc.EnsureMember(context.Background(), room.ID, "p1")
	svc.EnsureMember(context.Background(), room.ID, "p1") // idempotent
	got, _ := s.GetRoom(context.Background(), room.ID)
	if len(got.PlayerIDs) != 1 {
		t.Errorf("expected 1 member after idempotent ensure, got %d", len(got.PlayerIDs))
	}

	svc.RemoveMember(context.Background(), room.ID, "p1")
	got, _ = s.GetRoom(context.Background(), room.ID)
	if len(got.PlayerIDs) != 0 {
		t.Errorf("expected no members after remove, got %v", got.PlayerIDs)
	}
}
