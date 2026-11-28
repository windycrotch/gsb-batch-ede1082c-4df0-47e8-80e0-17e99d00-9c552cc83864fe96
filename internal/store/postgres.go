package store

import (
	"context"
	"errors"
	"fmt"

	"game-server/internal/database"
	"game-server/internal/server/domain"

	"github.com/jackc/pgx/v5"
)

type PostgresStore struct {
	db *database.Postgres
}

func NewPostgresStore(db *database.Postgres) *PostgresStore {
	return &PostgresStore{db: db}
}

func (s *PostgresStore) CreatePlayer(ctx context.Context, player domain.Player) error {
	_, err := s.db.Pool.Exec(ctx,
		`INSERT INTO players (id, nickname, hp) VALUES ($1, $2, $3)`,
		player.ID, player.Nickname, player.HP,
	)
	if err != nil {
		return fmt.Errorf("insert player: %w", err)
	}
	return nil
}

func (s *PostgresStore) GetPlayer(ctx context.Context, id string) (domain.Player, error) {
	var player domain.Player
	err := s.db.Pool.QueryRow(ctx,
		`SELECT id, nickname, hp FROM players WHERE id = $1`, id,
	).Scan(&player.ID, &player.Nickname, &player.HP)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return player, ErrNotFound
		}
		return player, fmt.Errorf("get player: %w", err)
	}
	return player, nil
}

func (s *PostgresStore) CreateRoom(ctx context.Context, room domain.Room) error {
	_, err := s.db.Pool.Exec(ctx,
		`INSERT INTO rooms (id, name, max_players) VALUES ($1, $2, $3)`,
		room.ID, room.Name, room.MaxPlayers,
	)
	if err != nil {
		return fmt.Errorf("insert room: %w", err)
	}
	return nil
}

func (s *PostgresStore) GetRoom(ctx context.Context, id string) (domain.Room, error) {
	var room domain.Room
	err := s.db.Pool.QueryRow(ctx,
		`SELECT id, name, max_players FROM rooms WHERE id = $1`, id,
	).Scan(&room.ID, &room.Name, &room.MaxPlayers)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return room, ErrNotFound
		}
		return room, fmt.Errorf("get room: %w", err)
	}

	rows, err := s.db.Pool.Query(ctx,
		`SELECT player_id FROM room_players WHERE room_id = $1 ORDER BY joined_at, player_id`, id,
	)
	if err != nil {
		return room, fmt.Errorf("get room players: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var playerID string
		if err := rows.Scan(&playerID); err != nil {
			return room, fmt.Errorf("scan player id: %w", err)
		}
		room.PlayerIDs = append(room.PlayerIDs, playerID)
	}

	return room, rows.Err()
}

func (s *PostgresStore) AddPlayerToRoom(ctx context.Context, roomID, playerID string) error {
	// ON CONFLICT keeps membership unique even if this legacy path is used.
	_, err := s.db.Pool.Exec(ctx,
		`INSERT INTO room_players (room_id, player_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		roomID, playerID,
	)
	if err != nil {
		return fmt.Errorf("add player to room: %w", err)
	}
	return nil
}

// JoinRoom performs the uniqueness and capacity checks inside a transaction that
// holds a row lock on the room, so concurrent joins serialize and can never
// exceed capacity or insert the same player twice.
func (s *PostgresStore) JoinRoom(ctx context.Context, roomID, playerID string) error {
	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin join tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rollback after commit is a no-op

	var maxPlayers int
	err = tx.QueryRow(ctx,
		`SELECT max_players FROM rooms WHERE id = $1 FOR UPDATE`, roomID,
	).Scan(&maxPlayers)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("lock room: %w", err)
	}

	var exists bool
	err = tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM room_players WHERE room_id = $1 AND player_id = $2)`,
		roomID, playerID,
	).Scan(&exists)
	if err != nil {
		return fmt.Errorf("check membership: %w", err)
	}
	if exists {
		return ErrAlreadyMember
	}

	if maxPlayers > 0 {
		var count int
		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*) FROM room_players WHERE room_id = $1`, roomID,
		).Scan(&count); err != nil {
			return fmt.Errorf("count members: %w", err)
		}
		if count >= maxPlayers {
			return ErrRoomFull
		}
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO room_players (room_id, player_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		roomID, playerID,
	); err != nil {
		return fmt.Errorf("insert membership: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit join tx: %w", err)
	}
	return nil
}

func (s *PostgresStore) RemovePlayerFromRoom(ctx context.Context, roomID, playerID string) error {
	tag, err := s.db.Pool.Exec(ctx,
		`DELETE FROM room_players WHERE room_id = $1 AND player_id = $2`,
		roomID, playerID,
	)
	if err != nil {
		return fmt.Errorf("remove membership: %w", err)
	}
	_ = tag
	return nil
}
