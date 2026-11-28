package pubsub_test

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tengen-io/server/pubsub"
	"github.com/tengen-io/server/test"
)

// waitFor polls until cond is true or the deadline passes. It keeps the tests
// free of brittle fixed sleeps while still bounding how long they wait.
func waitFor(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

func TestPubSub_SubscribeReceivesEventsAndClosesOnUnsubscribe(t *testing.T) {
	broker := test.PubSub()
	topic := pubsub.MkTopic(pubsub.TopicCategoryMatchmakeRequests, "pubsub-lifecycle-user")

	sub := broker.Subscribe(topic)

	// An event published after subscribing must be delivered through the
	// broker's Postgres listener and emitter.
	event := pubsub.Event{
		Subject: "pubsub-lifecycle-user",
		Event:   "matched",
		Payload: map[string]interface{}{"game": "42"},
	}
	if err := broker.Publish(pubsub.TopicCategoryMatchmakeRequests, event); err != nil {
		t.Fatalf("publish: %s", err)
	}

	select {
	case got := <-sub.Events:
		if got.Subject != event.Subject || got.Event != event.Event || got.Payload["game"] != "42" {
			t.Fatalf("unexpected event: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for subscribed event")
	}

	// Closing the subscription must close its Events channel (no writes after
	// close, no blocked goroutine).
	sub.Close()
	if !waitFor(2*time.Second, func() bool {
		_, open := <-sub.Events
		return !open
	}) {
		t.Fatal("subscription Events channel was not closed after Close")
	}

	// Close is idempotent.
	sub.Close()
}

func TestPubSub_ResubscriptionRetiresOldSubscription(t *testing.T) {
	broker := test.PubSub()
	topic := pubsub.MkTopic(pubsub.TopicCategoryMatchmakeRequests, "pubsub-resubscribe-user")

	first := broker.Subscribe(topic)
	second := broker.Subscribe(topic)

	// The old subscription must be cleanly retired...
	if !waitFor(2*time.Second, func() bool {
		_, open := <-first.Events
		return !open
	}) {
		t.Fatal("old subscription was not closed when a new one was created")
	}

	// ...while the new subscription keeps receiving subsequent events.
	event := pubsub.Event{
		Subject: "pubsub-resubscribe-user",
		Event:   "matched",
		Payload: map[string]interface{}{"game": "77"},
	}
	if err := broker.Publish(pubsub.TopicCategoryMatchmakeRequests, event); err != nil {
		t.Fatalf("publish: %s", err)
	}

	select {
	case got, ok := <-second.Events:
		if !ok {
			t.Fatal("new subscription channel was unexpectedly closed")
		}
		if got.Payload["game"] != "77" {
			t.Fatalf("unexpected event on new subscription: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("new subscription did not receive the event")
	}

	second.Close()
}

func TestPubSub_ContinuesDeliveringMultipleEvents(t *testing.T) {
	broker := test.PubSub()
	topic := pubsub.MkTopic(pubsub.TopicCategoryMatchmakeRequests, "pubsub-stream-user")
	sub := broker.Subscribe(topic)
	defer sub.Close()

	const count = 5
	for i := 0; i < count; i++ {
		if err := broker.Publish(pubsub.TopicCategoryMatchmakeRequests, pubsub.Event{
			Subject: "pubsub-stream-user",
			Event:   "matched",
			Payload: map[string]interface{}{"game": string(rune('0' + i))},
		}); err != nil {
			t.Fatalf("publish %d: %s", i, err)
		}
	}

	received := 0
	for received < count {
		select {
		case <-sub.Events:
			received++
		case <-time.After(5 * time.Second):
			t.Fatalf("only received %d of %d events", received, count)
		}
	}
}

func TestPubSub_NewSubscriptionAfterBrokerCloseFinishesCleanly(t *testing.T) {
	broker := test.NewIsolatedPubSub(t)
	if err := broker.Close(); err != nil {
		t.Fatalf("close: %s", err)
	}

	sub := broker.Subscribe(pubsub.MkTopic(pubsub.TopicCategoryMatchmakeRequests, "anyone"))
	_, open := <-sub.Events
	if open {
		t.Fatal("subscription on a closed broker should return a closed channel")
	}
	// Must not panic or block.
	sub.Close()
	if err := broker.Close(); err != nil {
		t.Fatalf("double close should be a no-op, got: %s", err)
	}
}

func TestPubSub_CloseStopsAllGoroutines(t *testing.T) {
	// Count how many pubsub goroutines exist before creating the isolated
	// broker: the test binary keeps a separate shared broker alive, so a
	// whole-process stack grep would produce false positives.
	baseline := countPubSubGoroutines()

	broker := test.NewIsolatedPubSub(t)
	subA := broker.Subscribe(pubsub.MkTopic(pubsub.TopicCategoryMatchmakeRequests, "close-a"))
	subB := broker.Subscribe(pubsub.MkTopic(pubsub.TopicCategoryMatchmakeRequests, "close-b"))

	if !waitFor(2*time.Second, func() bool {
		return countPubSubGoroutines() >= baseline+3 // listener + two forwarders
	}) {
		t.Fatalf("expected %d pubsub goroutines after subscribe, got %d", baseline+3, countPubSubGoroutines())
	}

	if err := broker.Close(); err != nil {
		t.Fatalf("close: %s", err)
	}

	for name, sub := range map[string]*pubsub.Subscription{"a": subA, "b": subB} {
		if !waitFor(2*time.Second, func() bool {
			_, open := <-sub.Events
			return !open
		}) {
			t.Fatalf("subscription %s channel not closed after broker shutdown", name)
		}
	}

	// Once Close returns, the isolated broker's listener and every forwarder
	// must have exited, leaving only the baseline shared-broker goroutines.
	if !waitFor(3*time.Second, func() bool {
		return countPubSubGoroutines() == baseline
	}) {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		t.Fatalf("pubsub goroutines leaked after Close (baseline %d, now %d):\n%s", baseline, countPubSubGoroutines(), string(buf[:n]))
	}
}

// countPubSubGoroutines reports how many goroutines currently have their
// innermost frame inside the pubsub listener/forwarder machinery.
func countPubSubGoroutines() int {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	stack := string(buf[:n])
	count := 0
	for _, line := range strings.Split(stack, "\n") {
		if strings.Contains(line, "pubsub.(*DbPubSub).forward") ||
			strings.Contains(line, "pubsub.(*DbPubSub).listen") {
			count++
		}
	}
	return count
}
