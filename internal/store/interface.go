package store

import (
	"context"
	"errors"

	"game-server/internal/server/domain"
)

var (
	// ErrNotFound indicates the requested resource (player or room) does not exist.
	ErrNotFound = errors.New("not found")
	// ErrAlreadyMember indicates the player is already a member of the room.
	ErrAlreadyMember = errors.New("player already in room")
	// ErrRoomFull indicates the room has reached its max-players capacity.
	ErrRoomFull = errors.New("room is full")
)

type Store interface {
	CreatePlayer(ctx context.Context, player domain.Player) error
	GetPlayer(ctx context.Context, id string) (domain.Player, error)
	CreateRoom(ctx context.Context, room domain.Room) error
	GetRoom(ctx context.Context, id string) (domain.Room, error)
	// AddPlayerToRoom appends a player without any uniqueness/capacity checks.
	// Deprecated: prefer JoinRoom, which performs the check-and-add atomically.
	AddPlayerToRoom(ctx context.Context, roomID, playerID string) error
	// JoinRoom atomically verifies that the player is not already a member and
	// that the room has a free slot, then adds the player.
	//
	// It returns ErrNotFound if the room does not exist, ErrAlreadyMember if the
	// player is already in the room, and ErrRoomFull if the room is at capacity
	// (max-players > 0). Concurrent calls for the same room must never exceed
	// the configured capacity or add a player twice.
	JoinRoom(ctx context.Context, roomID, playerID string) error
	// RemovePlayerFromRoom removes a player's membership. Removing a player that
	// is not a member is a no-op. Returns ErrNotFound if the room does not exist.
	RemovePlayerFromRoom(ctx context.Context, roomID, playerID string) error
}
