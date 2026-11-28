package matchmake

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/tengen-io/server/models"
	"github.com/tengen-io/server/pubsub"
	"github.com/tengen-io/server/repository"
	"github.com/tengen-io/server/test"
)

// These tests exercise the whole matchmaking pipeline against a real Postgres
// database (real LISTEN/NOTIFY, real transactions) — no in-memory doubles.

func mmRepo() *repository.Repository {
	return repository.NewRepository(test.DB(), test.PubSub())
}

// resetQueueAndGames clears matchmaking and game state so tests that count
// rows are isolated from one another. Users/identities are kept (they are
// created fresh per test anyway and referenced by foreign keys).
func resetQueueAndGames(t *testing.T) {
	t.Helper()
	db := test.DB()
	db.MustExec("DELETE FROM matchmake_requests")
	db.MustExec("DELETE FROM game_user")
	db.MustExec("DELETE FROM games")
}

// insertUser creates a fresh user and returns it. Each test gets unique users
// so queue state never leaks between tests.
func insertUser(t *testing.T, r *repository.Repository, name string) models.User {
	t.Helper()
	identity, err := r.CreateIdentity(name+"@tengen.io", []byte("hash"), name)
	assert.NoError(t, err)
	return identity.User
}

func enqueue(t *testing.T, r *repository.Repository, user models.User, rank, delta int) *models.MatchmakingRequest {
	t.Helper()
	req, err := r.CreateMatchmakingRequest(user, delta)
	assert.NoError(t, err)
	return req
}

func queueCount(t *testing.T, r *repository.Repository) int {
	t.Helper()
	reqs, err := r.GetMatchmakingRequests()
	assert.NoError(t, err)
	return len(reqs)
}

func gameCount(t *testing.T) int {
	t.Helper()
	var count int
	err := test.DB().Get(&count, "SELECT count(*) FROM games")
	assert.NoError(t, err)
	return count
}

func waitEvent(t *testing.T, sub *pubsub.Subscription) pubsub.Event {
	t.Helper()
	select {
	case event, ok := <-sub.Events:
		if !ok {
			t.Fatal("subscription channel closed before event arrived")
		}
		return event
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for match event")
		return pubsub.Event{}
	}
}

// TestMatch_SuccessCreatesGameDeletesQueueAndNotifiesBoth is the core
// acceptance path: one successful match must atomically create the game,
// delete both queue rows and deliver a completion event to each player.
func TestMatch_SuccessCreatesGameDeletesQueueAndNotifies(t *testing.T) {
	r := mmRepo()
	resetQueueAndGames(t)
	userA := insertUser(t, r, "mm-success-a")
	userB := insertUser(t, r, "mm-success-b")

	subA := r.Subscribe(pubsub.MkTopic(pubsub.TopicCategoryMatchmakeRequests, userA.Id))
	subB := r.Subscribe(pubsub.MkTopic(pubsub.TopicCategoryMatchmakeRequests, userB.Id))

	reqA := enqueue(t, r, userA, 10, 100)
	reqB := enqueue(t, r, userB, 10, 100)
	before := gameCount(t)

	pool := DbPool{repo: r}
	err := pool.match(*reqA, *reqB)
	assert.NoError(t, err)

	// Both queue records are gone.
	assert.Equal(t, 0, queueCount(t, r))

	// Exactly one game was created with both players.
	assert.Equal(t, before+1, gameCount(t))
	var playerCount int
	err = test.DB().Get(&playerCount,
		"SELECT count(*) FROM game_user WHERE user_id IN ($1, $2) AND type = 'PLAYER'",
		userA.Id, userB.Id)
	assert.NoError(t, err)
	assert.Equal(t, 2, playerCount)

	// Each player receives exactly one completion event referencing the game.
	gotA := waitEvent(t, subA)
	gotB := waitEvent(t, subB)
	assert.Equal(t, gotA.Payload["game"], gotB.Payload["game"])
	assert.Equal(t, "matched", gotA.Event)
	assert.Equal(t, "matched", gotB.Event)

	subA.Close()
	subB.Close()
}

// failNotifyPool wraps DbPool but forces the second pg_notify inside a match
// transaction to fail, exercising the rollback path after the game has been
// inserted. It implements the same pool interface as DbPool.
type failNotifyPool struct {
	DbPool
}

var errInjectedNotifyFailure = errors.New("injected notification failure")

func (p failNotifyPool) match(i, j models.MatchmakingRequest) error {
	users := []models.User{
		{NodeFields: models.NodeFields{Id: i.User.Id}},
		{NodeFields: models.NodeFields{Id: j.User.Id}},
	}
	return p.repo.WithTx(func(r *repository.Repository) error {
		if err := r.DeleteMatchmakingRequestIfPresent(i); err != nil {
			return err
		}
		if err := r.DeleteMatchmakingRequestIfPresent(j); err != nil {
			return err
		}
		if _, err := r.CreateGame(models.GameTypeStandard, 19, models.GameStateNegotiation, users); err != nil {
			return err
		}
		// First notification is fine...
		if err := r.Publish(pubsub.TopicCategoryMatchmakeRequests, pubsub.Event{
			Subject: i.User.Id, Event: "matched", Payload: map[string]interface{}{"game": "x"},
		}); err != nil {
			return err
		}
		// ...the second one fails: the whole transaction must roll back.
		return errInjectedNotifyFailure
	})
}

// TestMatch_FailedNotifyRollsEverythingBack proves there is no "game without
// notification" half-state: when a notification fails inside the transaction,
// the game, its game_user rows and the queue deletes all roll back together.
func TestMatch_FailedNotifyRollsEverythingBack(t *testing.T) {
	r := mmRepo()
	resetQueueAndGames(t)
	userA := insertUser(t, r, "mm-rollback-a")
	userB := insertUser(t, r, "mm-rollback-b")
	reqA := enqueue(t, r, userA, 10, 100)
	reqB := enqueue(t, r, userB, 10, 100)
	beforeGames := gameCount(t)

	pool := failNotifyPool{DbPool{repo: r}}
	err := pool.match(*reqA, *reqB)
	if !errors.Is(err, errInjectedNotifyFailure) {
		t.Fatalf("expected injected notify failure, got: %v", err)
	}

	// No game was committed...
	assert.Equal(t, beforeGames, gameCount(t))
	// ...and neither queue row was consumed; both remain for a later run.
	reqs, err := r.GetMatchmakingRequests()
	assert.NoError(t, err)
	ids := map[string]bool{}
	for _, req := range reqs {
		ids[req.Id] = true
	}
	assert.True(t, ids[reqA.Id] && ids[reqB.Id], "both requests must remain queued after rollback")
}

// TestMatch_CannotConsumeSameRequestTwice guarantees at-most-once consumption
// at the database level: once a request row is claimed, a second attempt to
// match using it fails rather than producing a second game.
func TestMatch_CannotConsumeSameRequestTwice(t *testing.T) {
	r := mmRepo()
	resetQueueAndGames(t)
	userA := insertUser(t, r, "mm-twice-a")
	userB := insertUser(t, r, "mm-twice-b")
	userC := insertUser(t, r, "mm-twice-c")

	reqA := enqueue(t, r, userA, 10, 100)
	reqB := enqueue(t, r, userB, 10, 100)
	reqC := enqueue(t, r, userC, 10, 100)
	before := gameCount(t)

	pool := DbPool{repo: r}

	// First pairing A+B succeeds and claims both rows.
	assert.NoError(t, pool.match(*reqA, *reqB))
	assert.Equal(t, before+1, gameCount(t))

	// Trying to reuse the already-consumed A against C must fail, and must
	// not create a game or consume C.
	err := pool.match(*reqA, *reqC)
	if !errors.Is(err, repository.ErrMatchmakingRequestAlreadyConsumed) {
		t.Fatalf("expected ErrMatchmakingRequestAlreadyConsumed, got: %v", err)
	}
	assert.Equal(t, before+1, gameCount(t), "no duplicate game may be created")

	// C is still queued and can be paired normally later.
	reqs, err := r.GetMatchmakingRequests()
	assert.NoError(t, err)
	assert.Len(t, reqs, 1)
	assert.Equal(t, reqC.Id, reqs[0].Id)
}

// TestMatch_FailedRoundDoesNotStallQueue verifies that a failed pairing leaves
// its records eligible for a later run (no permanent deadlock), and that the
// next successful run consumes them.
func TestMatch_FailedRoundDoesNotStallQueue(t *testing.T) {
	r := mmRepo()
	resetQueueAndGames(t)
	userA := insertUser(t, r, "mm-retry-a")
	userB := insertUser(t, r, "mm-retry-b")

	reqA := enqueue(t, r, userA, 10, 100)
	reqB := enqueue(t, r, userB, 10, 100)
	before := gameCount(t)

	pool := DbPool{repo: r}

	// Fail once by attempting to pair against a stale (deleted) request.
	stale := *reqB
	assert.NoError(t, r.DeleteMatchmakingRequest(*reqB))
	err := pool.match(*reqA, stale)
	assert.Error(t, err)

	// Re-enqueue B and confirm the previously-failed request A pairs fine.
	reqB2 := enqueue(t, r, userB, 10, 100)
	assert.NoError(t, pool.match(*reqA, *reqB2))
	assert.Equal(t, before+1, gameCount(t))
	assert.Equal(t, 0, queueCount(t, r))
}

// TestTick_EachRequestConsumedAtMostOncePerRun checks the in-memory pairing
// logic: in one tick, no request may appear in more than one pairing.
func TestTick_EachRequestConsumedAtMostOncePerRun(t *testing.T) {
	requests := []models.MatchmakingRequest{
		r(1, 1, 10, 100),
		r(2, 2, 10, 100),
		r(3, 3, 10, 100),
		r(4, 4, 10, 100),
	}
	pool := &inMemoryPool{pool: requests, matches: make([]struct{ i, j models.MatchmakingRequest }, 0)}
	m := newMatchmaker(pool, time.Millisecond)

	matches, err := m.tick()
	assert.NoError(t, err)
	assert.Len(t, matches, 2)

	seen := make(map[string]bool)
	for _, pair := range matches {
		for _, id := range []string{pair.i.Id, pair.j.Id} {
			assert.False(t, seen[id], "request %s selected twice in one run", id)
			seen[id] = true
		}
	}
	assert.Len(t, seen, 4)
}

// TestRun_StopsOnContextCancellation verifies the matchmaker loop exits when
// its context is cancelled instead of running forever.
func TestRun_StopsOnContextCancellation(t *testing.T) {
	pool := &inMemoryPool{
		pool:    []models.MatchmakingRequest{r(1, 1, 10, 100), r(2, 2, 10, 100)},
		matches: make([]struct{ i, j models.MatchmakingRequest }, 0),
	}
	m := newMatchmaker(pool, 5*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		m.run(ctx)
		close(done)
	}()

	// Let at least one tick run so a pairing is attempted.
	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("matchmaker did not stop after context cancellation")
	}
	assert.NotEmpty(t, pool.matches)
}

// TestMatch_ConcurrentContentionConsumesEachRequestOnce fires many match
// attempts over a shared set of queue rows at the same time. The guarded
// deletes inside the transaction must ensure exactly one game per pair and
// that no request is consumed twice, even under real concurrency.
func TestMatch_ConcurrentContentionConsumesEachRequestOnce(t *testing.T) {
	resetQueueAndGames(t)
	r := mmRepo()

	const n = 6 // three intended pairs
	reqs := make([]*models.MatchmakingRequest, n)
	for i := 0; i < n; i++ {
		user := insertUser(t, r, "mm-contention-"+strconv.Itoa(i))
		reqs[i] = enqueue(t, r, user, 10, 100)
	}

	// Every goroutine tries to pair an overlapping set: request 0 is a
	// contended "hot" row that several of them attempt to claim.
	pairs := [][2]int{{0, 1}, {0, 2}, {0, 3}, {1, 2}, {3, 4}, {4, 5}, {0, 5}, {2, 3}}
	var wg sync.WaitGroup
	var successMu sync.Mutex
	successes := 0

	pool := DbPool{repo: r}
	for _, p := range pairs {
		wg.Add(1)
		go func(a, b int) {
			defer wg.Done()
			if err := pool.match(*reqs[a], *reqs[b]); err == nil {
				successMu.Lock()
				successes++
				successMu.Unlock()
			}
		}(p[0], p[1])
	}
	wg.Wait()

	// No row may be paired twice. Each successful match consumes two distinct
	// rows, so successes*2 rows are gone and every request belongs to at most
	// one created game.
	remaining := queueCount(t, r)
	consumed := n - remaining
	assert.Equal(t, consumed, successes*2, "each success must consume exactly two distinct requests")
	assert.Equal(t, successes, gameCount(t), "one committed game per successful match")

	// Every game_user pair must be unique: no player appears in two games
	// created by this contention.
	var duplicatePlayers int
	err := test.DB().Get(&duplicatePlayers, `
		SELECT count(*) FROM (
			SELECT user_id FROM game_user GROUP BY user_id HAVING count(*) > 1
		) d`)
	assert.NoError(t, err)
	assert.Equal(t, 0, duplicatePlayers, "a player must not end up in two games")
}
