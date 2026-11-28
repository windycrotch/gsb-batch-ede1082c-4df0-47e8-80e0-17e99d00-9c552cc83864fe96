package repository

import (
	"database/sql"
	"encoding/json"
	"log"

	"github.com/jmoiron/sqlx"
	"github.com/tengen-io/server/pubsub"
)

type Repository struct {
	db     *sqlx.DB
	tx     *sqlx.Tx
	pubsub *pubsub.DbPubSub
}

func NewRepository(db *sqlx.DB, pubsub *pubsub.DbPubSub) *Repository {
	return &Repository{
		db:     db,
		pubsub: pubsub,
	}
}

// execer returns the handle that repository methods should run against: the
// ongoing transaction when the repository was created by WithTx, otherwise
// the shared connection pool.
func (r *Repository) execer() sqlx.Ext {
	if r.tx != nil {
		return r.tx
	}
	return r.db
}

// WithTx runs f inside a single database transaction.
//
// The transaction-scoped repository handed to f shares the pubsub handle, so
// Publish calls participate in the transaction (pg_notify only fires when the
// transaction commits). If f returns an error, or the commit itself fails,
// the transaction is rolled back and nothing the function did is visible —
// no half-created games and no notifications without a backing game.
func (r *Repository) WithTx(f func(r *Repository) error) error {
	tx, err := r.db.Beginx()
	if err != nil {
		return err
	}

	// Committing below sets the committed flag; Rollback after commit is a
	// no-op, so this is safe on every exit path.
	committed := false
	defer func() {
		if !committed {
			if rbErr := tx.Rollback(); rbErr != nil && rbErr != sql.ErrTxDone {
				log.Printf("repository: error rolling back transaction: %s", rbErr)
			}
		}
	}()

	rTx := &Repository{
		db:     r.db,
		tx:     tx,
		pubsub: r.pubsub,
	}

	if err := f(rTx); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

func (r *Repository) Publish(topic pubsub.TopicCategory, payload pubsub.Event) error {
	var tx *sqlx.Tx
	if r.tx == nil {
		itx, err := r.db.Beginx()
		if err != nil {
			return err
		}

		tx = itx
		defer tx.Rollback()
	} else {
		tx = r.tx
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	if _, err := tx.Exec("SELECT pg_notify($1, $2)", string(topic), string(payloadBytes)); err != nil {
		return err
	}

	if r.tx == nil {
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	return nil
}

func (r *Repository) Subscribe(topic pubsub.Topic) *pubsub.Subscription {
	return r.pubsub.Subscribe(topic)
}
