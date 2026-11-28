package matchmake

import (
	"context"
	"log"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"syscall"
	"time"

	"github.com/tengen-io/server/db"
	"github.com/tengen-io/server/models"
	"github.com/tengen-io/server/pubsub"
	"github.com/tengen-io/server/repository"
)

type pool interface {
	requests() ([]models.MatchmakingRequest, error)
	match(models.MatchmakingRequest, models.MatchmakingRequest) error
}

type DbPool struct {
	repo *repository.Repository
}

func (p DbPool) requests() ([]models.MatchmakingRequest, error) {
	return p.repo.GetMatchmakingRequests()
}

// match pairs two queued requests atomically. A successful call does all of
// the following in one database transaction:
//
//  1. claims both queue rows (conditional DELETE — the transaction fails if
//     either row has already been consumed by another run, so no request can
//     ever be paired twice),
//  2. creates the game with both players,
//  3. enqueues a "matched" notification for each player (pg_notify only
//     fires when the transaction commits).
//
// If any step fails the transaction is rolled back: there is no game without
// notifications, no notification without a game, and no half-deleted queue.
// The queued records stay in place and become eligible for a later run.
func (p DbPool) match(i models.MatchmakingRequest, j models.MatchmakingRequest) error {
	log.Printf("matched: %+v, %+v", i, j)
	users := []models.User{
		{NodeFields: models.NodeFields{Id: i.User.Id}},
		{NodeFields: models.NodeFields{Id: j.User.Id}},
	}

	return p.repo.WithTx(func(r *repository.Repository) error {
		// Claim the queue rows first. These guarded deletes are the
		// at-most-once gate: if either request is gone the tx aborts before
		// any game or notification is created.
		if err := r.DeleteMatchmakingRequestIfPresent(i); err != nil {
			return err
		}
		if err := r.DeleteMatchmakingRequestIfPresent(j); err != nil {
			return err
		}

		game, err := r.CreateGame(models.GameTypeStandard, 19, models.GameStateNegotiation, users)
		if err != nil {
			return err
		}

		if err := r.Publish(pubsub.TopicCategoryMatchmakeRequests, pubsub.Event{
			Subject: i.User.Id,
			Event:   "matched",
			Payload: map[string]interface{}{"game": game.Id},
		}); err != nil {
			return err
		}

		if err := r.Publish(pubsub.TopicCategoryMatchmakeRequests, pubsub.Event{
			Subject: j.User.Id,
			Event:   "matched",
			Payload: map[string]interface{}{"game": game.Id},
		}); err != nil {
			return err
		}

		return nil
	})
}

type match struct {
	i models.MatchmakingRequest
	j models.MatchmakingRequest
}

type matchmaker struct {
	pool         pool
	tickInterval time.Duration
}

func newMatchmaker(pool pool, tick time.Duration) *matchmaker {
	return &matchmaker{
		pool:         pool,
		tickInterval: tick,
	}
}

// run ticks the matchmaker until the context is cancelled. Each pairing is
// attempted independently: a failure (for example a lost claim against a
// concurrent matchmaker) is logged and the remaining pairs of the run are
// still attempted; the losing records simply stay queued for the next run.
func (m *matchmaker) run(ctx context.Context) {
	ticker := time.NewTicker(m.tickInterval)
	defer ticker.Stop()

	for {
		log.Println("starting matchmaking run...")
		start := time.Now()
		matches, err := m.tick()
		if err != nil {
			log.Printf("error in matchmaking run: %s", err)
		} else {
			log.Printf("matchmaking done. matches: %d", len(matches))
			for _, match := range matches {
				if err := m.pool.match(match.i, match.j); err != nil {
					log.Printf("could not match %s with %s: %s", match.i.Id, match.j.Id, err)
				}
			}
		}
		log.Printf("elapsed: %dms", time.Since(start)/time.Millisecond)

		select {
		case <-ctx.Done():
			log.Println("matchmaker shutting down")
			return
		case <-ticker.C:
		}
	}
}

// tick computes the set of pairings for one run. Each request is considered
// at most once: once paired it is marked removed and cannot be selected
// again within this run, regardless of how many other requests it is
// compatible with.
func (m *matchmaker) tick() ([]match, error) {
	requests, err := m.pool.requests()
	if err != nil {
		return nil, err
	}

	removed := make([]bool, len(requests))
	matches := make([]match, 0)

	for i := 0; i < len(requests); i++ {
		if removed[i] {
			continue
		}

		r1 := requests[i]
		pairs := make([]models.MatchmakingRequest, 0)

		for j := 0; j < len(requests); j++ {
			if i == j || removed[j] {
				continue
			}

			r2 := requests[j]
			delta := abs(r1.Rank - r2.Rank)
			if delta < r1.Delta && delta < r2.Delta {
				pairs = append(pairs, r2)
			}
		}

		if len(pairs) > 0 {
			sort.Slice(pairs, func(a, b int) bool {
				da := abs(r1.Rank - pairs[a].Rank)
				db := abs(r1.Rank - pairs[b].Rank)
				return da < db
			})

			chosen := pairs[0]
			removed[i] = true
			// Mark the chosen request by its stable id rather than comparing
			// whole structs, so duplicate-valued but distinct rows are handled
			// correctly.
			for j, r2 := range requests {
				if r2.Id == chosen.Id {
					removed[j] = true
				}
			}

			matches = append(matches, match{r1, chosen})
		}
	}

	return matches, nil
}

func Start() {
	repo := makeRepo()
	pool := DbPool{repo: repo}

	log.Printf("starting matchmaker")
	tickTimeStr := os.Getenv("TENGEN_MATCHMAKE_TICK_TIME_MS")
	tickTimeMs, err := strconv.Atoi(tickTimeStr)
	if err != nil {
		log.Fatalf("Could not parse TENGEN_MATCHMAKE_TICK_TIME_MS")
	}
	tickTime := time.Duration(tickTimeMs) * time.Millisecond

	// Stop the run loop on interrupt/termination so the process exits instead
	// of leaking the ticker and any in-flight matchmaking goroutine.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	matchmaker := newMatchmaker(pool, tickTime)
	matchmaker.run(ctx)
}

func abs(n int) int {
	if n < 0 {
		return -1 * n
	}
	return n
}

func makeRepo() *repository.Repository {
	port, err := strconv.Atoi(os.Getenv("TENGEN_DB_PORT"))
	if err != nil {
		log.Fatal("Cold not parse TENGEN_DB_PORT")
	}

	config := db.PostgresDBConfig{
		Host:     os.Getenv("TENGEN_DB_HOST"),
		Port:     port,
		User:     os.Getenv("TENGEN_DB_USER"),
		Database: os.Getenv("TENGEN_DB_DATABASE"),
		Password: os.Getenv("TENGEN_DB_PASSWORD"),
	}

	conn, err := db.NewPostgresDb(config)
	if err != nil {
		log.Fatal("Unable to connect to DB.", err)
	}

	// The matchmaker only publishes notifications (pg_notify inside the match
	// transaction); it never subscribes, so the pubsub listener is not started.
	ps := pubsub.NewDbPubSub(config.Url())

	return repository.NewRepository(conn, ps)
}
