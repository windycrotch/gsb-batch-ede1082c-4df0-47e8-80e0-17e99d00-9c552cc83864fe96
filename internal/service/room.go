package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"game-server/internal/error_handling"
	"game-server/internal/redis"
	"game-server/internal/server/domain"
	"game-server/internal/server/id"
	"game-server/internal/store"
)

type RoomService struct {
	store store.Store
	redis *redis.Client
}

func (svc *RoomService) CreateRoom(ctx context.Context, name string, maxPlayers int) (*domain.Room, *error_handling.AppError) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, error_handling.BadRequestError("Room name is required")
	}
	if maxPlayers < 0 {
		return nil, error_handling.BadRequestError("max-players must be zero or greater")
	}

	var room domain.Room
	for i := 0; i < 20; i++ {
		code := id.GenerateRoomCode()

		// Check if code is already taken
		_, err := svc.store.GetRoom(ctx, code)
		if err == nil {
			continue
		}
		if !errors.Is(err, store.ErrNotFound) {
			return nil, error_handling.InternalErrorWrap("Could not check room code", err)
		}

		room = domain.Room{
			ID:         code,
			Name:       name,
			PlayerIDs:  []string{},
			MaxPlayers: maxPlayers,
		}

		if err := svc.store.CreateRoom(ctx, room); err != nil {
			if strings.Contains(err.Error(), "already exists") {
				continue
			}
			return nil, error_handling.InternalErrorWrap("Could not create room", err)
		}

		svc.publishEvent(ctx, domain.Event{
			Type:      domain.EventRoomCreated,
			RoomID:    code,
			Timestamp: time.Now(),
		})

		return &room, nil
	}

	return nil, error_handling.InternalError("Could not generate unique room code after 20 attempts")
}

func (svc *RoomService) GetRoom(ctx context.Context, roomID string) (*domain.Room, *error_handling.AppError) {
	roomID = strings.TrimSpace(roomID)
	if roomID == "" {
		return nil, error_handling.BadRequestError("roomId is required")
	}

	room, err := svc.store.GetRoom(ctx, roomID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, error_handling.NotFoundError("Room not found: " + roomID)
		}
		return nil, error_handling.InternalErrorWrap("Could not retrieve room", err)
	}

	return &room, nil
}

// JoinRoom adds a player to a room. The uniqueness and capacity checks are
// performed atomically by the store, so concurrent joins for the same room can
// never exceed max-players nor insert the same player twice. Clients that lose
// the race receive a 409 CONFLICT.
func (svc *RoomService) JoinRoom(ctx context.Context, roomID, playerID string) *error_handling.AppError {
	roomID = strings.TrimSpace(roomID)
	playerID = strings.TrimSpace(playerID)
	if roomID == "" || playerID == "" {
		return error_handling.BadRequestError("RoomID and PlayerID are required")
	}

	switch err := svc.store.JoinRoom(ctx, roomID, playerID); {
	case err == nil:
	case errors.Is(err, store.ErrNotFound):
		return error_handling.NotFoundError("Room not found: " + roomID)
	case errors.Is(err, store.ErrAlreadyMember):
		return error_handling.ConflictError("Player is already in the room")
	case errors.Is(err, store.ErrRoomFull):
		return error_handling.ConflictError("Room is full")
	default:
		return error_handling.InternalErrorWrap("Could not join room", err)
	}

	// Presence events (player_joined) are emitted by the WebSocket hub when a
	// live connection registers, so this HTTP path intentionally does not
	// publish one. This keeps each player's join event delivered exactly once
	// whether or not Redis fan-out is available.
	return nil
}

// LeaveRoom removes a player's membership from a room, keeping the persisted
// membership set in sync with the real-time WebSocket state. It is idempotent
// and does not error when the room or membership no longer exists.
func (svc *RoomService) LeaveRoom(ctx context.Context, roomID, playerID string) *error_handling.AppError {
	roomID = strings.TrimSpace(roomID)
	playerID = strings.TrimSpace(playerID)
	if roomID == "" || playerID == "" {
		return nil
	}

	if err := svc.store.RemovePlayerFromRoom(ctx, roomID, playerID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return error_handling.InternalErrorWrap("Could not leave room", err)
	}

	svc.publishEvent(ctx, domain.Event{
		Type:      domain.EventPlayerLeft,
		RoomID:    roomID,
		PlayerID:  playerID,
		Timestamp: time.Now(),
	})

	return nil
}

// EnsureMember makes the persisted membership reflect a live WebSocket
// connection. It is idempotent and ignores errors that are expected when the
// room does not exist or is already full, so it can be used for real-time-only
// rooms without affecting the connection. It publishes no events.
func (svc *RoomService) EnsureMember(ctx context.Context, roomID, playerID string) {
	_ = svc.store.JoinRoom(ctx, roomID, playerID)
}

// RemoveMember removes membership when a live connection departs. It publishes
// no events.
func (svc *RoomService) RemoveMember(ctx context.Context, roomID, playerID string) {
	_ = svc.store.RemovePlayerFromRoom(ctx, roomID, playerID)
}

func (svc *RoomService) publishEvent(ctx context.Context, event domain.Event) {
	if svc.redis == nil {
		return
	}
	data, err := json.Marshal(event)
	if err != nil {
		return
	}
	// Redis is best-effort for real-time fan-out; HTTP correctness must not
	// depend on it. Errors (including an unavailable Redis) are ignored.
	svc.redis.Publish(ctx, "room:"+event.RoomID, string(data))
}
