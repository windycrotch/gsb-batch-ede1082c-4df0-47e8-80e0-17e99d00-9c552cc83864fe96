package repository

import (
	"errors"

	"github.com/lib/pq"
	"github.com/tengen-io/server/models"
	"strconv"
	"time"
)

// ErrMatchmakingRequestAlreadyConsumed is returned when a matchmaking request
// can no longer be found at match time. It means another run already paired
// (or otherwise removed) the record, so the caller must skip this pairing
// rather than creating a duplicate game.
var ErrMatchmakingRequestAlreadyConsumed = errors.New("matchmaking request has already been consumed")

func (r *Repository) GetMatchmakingRequests() ([]models.MatchmakingRequest, error) {
	rows, err := r.execer().Query("SELECT id, user_id, rank, rank_delta, created_at, updated_at FROM matchmake_requests")
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	requests := make([]models.MatchmakingRequest, 0)
	for rows.Next() {
		var request models.MatchmakingRequest
		if err := rows.Scan(&request.Id, &request.User.Id, &request.Rank, &request.Delta, &request.CreatedAt, &request.UpdatedAt); err != nil {
			return nil, err
		}

		requests = append(requests, request)
	}

	return requests, rows.Err()
}

func (r *Repository) GetMatchmakingRequestsForUser(user models.User) ([]models.MatchmakingRequest, error) {
	rows, err := r.execer().Query("SELECT id, user_id, rank, rank_delta, created_at, updated_at FROM matchmake_requests WHERE user_id = $1", user.Id)
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	requests := make([]models.MatchmakingRequest, 0)
	for rows.Next() {
		var request models.MatchmakingRequest
		if err := rows.Scan(&request.Id, &request.User.Id, &request.Rank, &request.Delta, &request.CreatedAt, &request.UpdatedAt); err != nil {
			return nil, err
		}

		requests = append(requests, request)
	}

	return requests, rows.Err()
}

func (r *Repository) CreateMatchmakingRequest(user models.User, delta int) (*models.MatchmakingRequest, error) {
	now := time.Now().UTC()
	ts := pq.FormatTimestamp(now)

	// TODO(eac): add real ranks and queues
	row := r.execer().QueryRowx("INSERT INTO matchmake_requests (queue, user_id, rank, rank_delta, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6) RETURNING id", "FIXME", user.Id, 10, delta, ts, ts)
	var id int64
	if err := row.Scan(&id); err != nil {
		return nil, err
	}

	return &models.MatchmakingRequest{
		NodeFields: models.NodeFields{
			Id:        strconv.FormatInt(id, 10),
			CreatedAt: now,
		},
		User:  user,
		Delta: delta,
		Rank:  10,
		Queue: "FIXME",
	}, nil
}

func (r *Repository) DeleteMatchmakingRequest(request models.MatchmakingRequest) error {
	_, err := r.execer().Exec("DELETE FROM matchmake_requests WHERE id = $1", request.Id)
	return err
}

// DeleteMatchmakingRequestIfPresent deletes a queued request and verifies that
// the row actually existed. If it was already removed (by a concurrent or
// earlier matchmaking run), ErrMatchmakingRequestAlreadyConsumed is returned.
//
// The check-and-delete is a single atomic statement, so two matchmakers
// pairing the same request can never both observe success: exactly one
// DELETE affects the row, the other gets zero rows and fails its
// transaction, which rolls back the game and both notifications.
func (r *Repository) DeleteMatchmakingRequestIfPresent(request models.MatchmakingRequest) error {
	result, err := r.execer().Exec("DELETE FROM matchmake_requests WHERE id = $1", request.Id)
	if err != nil {
		return err
	}

	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}

	if affected == 0 {
		return ErrMatchmakingRequestAlreadyConsumed
	}

	return nil
}
