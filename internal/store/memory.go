package store

import (
	"context"
	"fmt"
	"sync"

	"game-server/internal/server/domain"
)

type MemoryStore struct {
	mu      sync.RWMutex
	rooms   map[string]domain.Room
	players map[string]domain.Player
}

var Global = NewMemoryStore()

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		rooms:   make(map[string]domain.Room),
		players: make(map[string]domain.Player),
	}
}

func (s *MemoryStore) CreatePlayer(_ context.Context, player domain.Player) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.players[player.ID] = player
	return nil
}

func (s *MemoryStore) GetPlayer(_ context.Context, id string) (domain.Player, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	player, ok := s.players[id]
	if !ok {
		return player, ErrNotFound
	}
	return player, nil
}

func (s *MemoryStore) CreateRoom(_ context.Context, room domain.Room) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rooms[room.ID]; ok {
		return fmt.Errorf("room %s already exists", room.ID)
	}
	// Defensive copy so callers cannot mutate the stored slice.
	stored := room
	stored.PlayerIDs = append([]string(nil), room.PlayerIDs...)
	s.rooms[room.ID] = stored
	return nil
}

func (s *MemoryStore) GetRoom(_ context.Context, id string) (domain.Room, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	room, ok := s.rooms[id]
	if !ok {
		return room, ErrNotFound
	}
	// Return a copy of the membership slice so the caller cannot observe or
	// trigger concurrent mutation of the store's backing array.
	room.PlayerIDs = append([]string(nil), room.PlayerIDs...)
	return room, nil
}

func (s *MemoryStore) AddPlayerToRoom(_ context.Context, roomID, playerID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	room, ok := s.rooms[roomID]
	if !ok {
		return ErrNotFound
	}
	room.PlayerIDs = append(room.PlayerIDs, playerID)
	s.rooms[roomID] = room
	return nil
}

// JoinRoom performs the membership check and insertion under a single write
// lock, so concurrent joins cannot exceed max-players or insert a player twice.
func (s *MemoryStore) JoinRoom(_ context.Context, roomID, playerID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	room, ok := s.rooms[roomID]
	if !ok {
		return ErrNotFound
	}

	for _, pid := range room.PlayerIDs {
		if pid == playerID {
			return ErrAlreadyMember
		}
	}

	if room.MaxPlayers > 0 && len(room.PlayerIDs) >= room.MaxPlayers {
		return ErrRoomFull
	}

	room.PlayerIDs = append(room.PlayerIDs, playerID)
	s.rooms[roomID] = room
	return nil
}

// RemovePlayerFromRoom removes every occurrence of the player from the room.
func (s *MemoryStore) RemovePlayerFromRoom(_ context.Context, roomID, playerID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	room, ok := s.rooms[roomID]
	if !ok {
		return ErrNotFound
	}

	remaining := room.PlayerIDs[:0]
	removed := false
	for _, pid := range room.PlayerIDs {
		if pid == playerID {
			removed = true
			continue
		}
		remaining = append(remaining, pid)
	}
	if !removed {
		return nil
	}
	room.PlayerIDs = remaining
	if len(room.PlayerIDs) == 0 {
		room.PlayerIDs = []string{}
	}
	s.rooms[roomID] = room
	return nil
}
