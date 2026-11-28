package gql

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/tengen-io/server/models"
	"github.com/tengen-io/server/pubsub"
	"github.com/tengen-io/server/repository"
	"github.com/tengen-io/server/test"
)

func newTestResolver() *Resolver {
	repo := repository.NewRepository(test.DB(), test.PubSub())
	return &Resolver{repo: repo, auth: auth{repo: *repo}}
}

func authedContext(user models.User) context.Context {
	return context.WithValue(context.Background(), IdentityContextKey, models.Identity{User: user})
}

func waitClosed(t *testing.T, ch <-chan *models.MatchmakingRequestCompletionPayload) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, open := <-ch; !open {
			return
		}
	}
	t.Fatal("subscription output channel was not closed")
}

// TestSubscription_DeliversCompletionThenClosesOnDisconnect verifies the
// resolver streams a real completion event and, when the subscriber
// disconnects (context cancellation), closes its output channel without
// leaking the underlying broker subscription.
func TestSubscription_DeliversCompletionThenClosesOnDisconnect(t *testing.T) {
	r := newTestResolver()

	identity, err := r.repo.CreateIdentity("sub-deliver@tengen.io", []byte("h"), "sub deliver")
	assert.NoError(t, err)
	user := identity.User

	game, err := r.repo.CreateGame(models.GameTypeStandard, 19, models.GameStateNegotiation, []models.User{user})
	assert.NoError(t, err)

	ctx, cancel := context.WithCancel(authedContext(user))
	ch, err := r.Subscription().MatchmakingRequestCompletions(ctx)
	assert.NoError(t, err)

	// A real published "matched" notification must reach the subscriber as a
	// completion payload referencing the game.
	err = r.repo.Publish(pubsub.TopicCategoryMatchmakeRequests, pubsub.Event{
		Subject: user.Id,
		Event:   "matched",
		Payload: map[string]interface{}{"game": game.Id},
	})
	assert.NoError(t, err)

	select {
	case payload, ok := <-ch:
		assert.True(t, ok)
		assert.Equal(t, game.Id, payload.Game.Id)
	case <-time.After(5 * time.Second):
		t.Fatal("did not receive completion payload")
	}

	// Disconnect: the goroutine must exit and the channel close.
	cancel()
	waitClosed(t, ch)
}

// TestSubscription_RepeatedSubscriptionRetiresOldOne ensures that when the
// same player subscribes twice, the old subscription is torn down while the
// new one keeps receiving later events.
func TestSubscription_RepeatedSubscriptionRetiresOldOne(t *testing.T) {
	r := newTestResolver()

	identity, err := r.repo.CreateIdentity("sub-resub@tengen.io", []byte("h"), "sub resub")
	assert.NoError(t, err)
	user := identity.User

	game, err := r.repo.CreateGame(models.GameTypeStandard, 19, models.GameStateNegotiation, []models.User{user})
	assert.NoError(t, err)

	ctx1, cancel1 := context.WithCancel(authedContext(user))
	first, err := r.Subscription().MatchmakingRequestCompletions(ctx1)
	assert.NoError(t, err)

	ctx2, cancel2 := context.WithCancel(authedContext(user))
	second, err := r.Subscription().MatchmakingRequestCompletions(ctx2)
	assert.NoError(t, err)
	defer cancel2()

	// The broker retires the previous subscription for this topic; the first
	// resolver goroutine must observe that and close its output.
	waitClosed(t, first)

	err = r.repo.Publish(pubsub.TopicCategoryMatchmakeRequests, pubsub.Event{
		Subject: user.Id,
		Event:   "matched",
		Payload: map[string]interface{}{"game": game.Id},
	})
	assert.NoError(t, err)

	select {
	case payload, ok := <-second:
		assert.True(t, ok)
		assert.Equal(t, game.Id, payload.Game.Id)
	case <-time.After(5 * time.Second):
		t.Fatal("new subscription did not receive the later event")
	}

	cancel1()
	cancel2()
	waitClosed(t, second)
}
