package pubsub

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/lib/pq"
	"github.com/olebedev/emitter"
)

type TopicCategory string
type Topic string

const (
	TopicCategoryMatchmakeRequests TopicCategory = "matchmake_requests"
)

// PubSub is the event broker used by the repository and the resolvers.
//
// Subscribe returns a Subscription whose Events channel is closed once the
// subscription terminates: either its Close method is called (which also
// happens automatically when a newer subscription for the same topic is
// created), or the broker itself is shut down via Close.
type PubSub interface {
	Publish(topic TopicCategory, payload Event) error
	Subscribe(topic Topic) *Subscription
}

// Subscription is a handle to a single subscription. Events is closed when
// the subscription ends, so ranging over it terminates cleanly and no
// goroutine can write to it afterwards.
type Subscription struct {
	// Events receives every event published to the subscribed topic.
	Events <-chan Event

	topic      Topic
	out        chan Event
	raw        <-chan emitter.Event
	broker     *DbPubSub
	done       chan struct{}
	terminated bool
}

// Close detaches the subscription from the broker and stops the goroutine
// forwarding events into Events. It is safe to call concurrently and more
// than once.
func (s *Subscription) Close() {
	s.broker.removeSubscription(s)
}

type DbPubSub struct {
	connString string
	e          *emitter.Emitter

	mu            sync.Mutex
	subscriptions map[Topic]map[*Subscription]struct{}
	listener      *pq.Listener
	closed        bool

	// done is closed by Close to signal every internal goroutine to exit.
	done chan struct{}
	// wg tracks the listener loop and every forwarding goroutine so that
	// Close can wait for all of them to finish returning.
	wg sync.WaitGroup
}

type Event struct {
	Subject string                 `json:"subject"`
	Event   string                 `json:"event"`
	Payload map[string]interface{} `json:"payload"`
}

func MkTopic(category TopicCategory, subject string) Topic {
	return Topic(string(category) + ":" + subject)
}

// Publish sends an event onto a Postgres NOTIFY channel. It opens its own
// short-lived connection because notifications are transaction-scoped; most
// callers instead publish via repository.Publish so the notification commits
// atomically with the matching game and queue cleanup.
func (d *DbPubSub) Publish(category TopicCategory, event Event) error {
	conn, err := pq.NewConnector(d.connString)
	if err != nil {
		return fmt.Errorf("pubsub: could not open connection: %w", err)
	}
	db := sql.OpenDB(conn)
	defer db.Close()

	payloadBytes, err := json.Marshal(event)
	if err != nil {
		return err
	}

	if _, err := db.Exec("SELECT pg_notify($1, $2)", string(category), string(payloadBytes)); err != nil {
		return fmt.Errorf("pubsub: could not publish: %w", err)
	}
	return nil
}

func NewDbPubSub(connString string) *DbPubSub {
	return &DbPubSub{
		connString:    connString,
		e:             emitter.New(50),
		subscriptions: make(map[Topic]map[*Subscription]struct{}),
		done:          make(chan struct{}),
	}
}

// Start connects the Postgres listener and begins dispatching NOTIFY
// payloads onto in-process subscriptions.
func (d *DbPubSub) Start() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fmt.Errorf("pubsub: broker has been closed")
	}
	if d.listener != nil {
		d.mu.Unlock()
		return nil
	}

	eventChannel := func(ev pq.ListenerEventType, err error) {
		if err != nil {
			log.Printf("pubsub: listener event %d: %s", ev, err)
		}
	}

	listener := pq.NewListener(d.connString, 10*time.Millisecond, time.Second, eventChannel)
	if err := listener.Listen(string(TopicCategoryMatchmakeRequests)); err != nil {
		d.mu.Unlock()
		listener.Close()
		return fmt.Errorf("pubsub: could not listen: %w", err)
	}
	d.listener = listener
	d.mu.Unlock()

	log.Println("pubsub: listening for notifications")
	d.wg.Add(1)
	go d.listen(listener)
	return nil
}

// Subscribe registers a new subscription for topic.
//
// At most one live subscription per topic is kept: any subscription already
// open for the same topic is closed first (its Events channel is closed), so
// a player that re-subscribes in quick succession has its old subscription
// cleanly torn down while the new one keeps receiving subsequent events.
func (d *DbPubSub) Subscribe(topic Topic) *Subscription {
	sub := &Subscription{
		topic:  topic,
		out:    make(chan Event, 10),
		broker: d,
		done:   make(chan struct{}),
	}
	sub.Events = sub.out

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		// Broker is shutting down: hand back an already-finished subscription
		// rather than a goroutine that can never be cleaned up.
		sub.terminated = true
		close(sub.done)
		close(sub.out)
		return sub
	}

	// Retire any previous subscription for the same topic.
	for existing := range d.subscriptions[topic] {
		existing.terminateLocked()
	}
	if d.subscriptions[topic] == nil {
		d.subscriptions[topic] = make(map[*Subscription]struct{})
	}
	d.subscriptions[topic][sub] = struct{}{}

	raw := d.e.On(string(topic))
	sub.raw = raw
	d.mu.Unlock()

	log.Printf("pubsub: listening on %s", string(topic))

	d.wg.Add(1)
	go d.forward(sub, raw)
	return sub
}

// forward moves events from the emitter channel onto the subscription's
// output channel until either the subscription is closed or the broker shuts
// down. Both paths close sub.out exactly once, so no send can happen on a
// closed channel and this goroutine always exits.
func (d *DbPubSub) forward(sub *Subscription, raw <-chan emitter.Event) {
	defer d.wg.Done()
	for {
		select {
		case <-d.done:
			sub.terminate()
			return
		case <-sub.done:
			return
		case rawEvent, ok := <-raw:
			if !ok {
				// The emitter closed its channel (subscription was removed).
				sub.terminate()
				return
			}
			log.Printf("pubsub: got event %+v", rawEvent)
			if len(rawEvent.Args) == 0 {
				log.Printf("pubsub: received empty event: %+v", rawEvent)
				continue
			}
			event, ok := rawEvent.Args[0].(Event)
			if !ok {
				log.Printf("pubsub: error casting event payload: %+v", rawEvent)
				continue
			}
			select {
			case sub.out <- event:
			case <-sub.done:
				return
			case <-d.done:
				sub.terminate()
				return
			}
		}
	}
}

// removeSubscription detaches a single subscription. It is invoked both by
// Subscription.Close and when a newer subscription replaces an older one.
func (d *DbPubSub) removeSubscription(sub *Subscription) {
	d.mu.Lock()
	defer d.mu.Unlock()
	sub.terminateLocked()
}

// terminateLocked closes the subscription and unregisters it. The caller
// must hold d.mu. Closing the emitter channel is what makes the emitter stop
// delivering events to it. It is a no-op if the subscription has already
// been retired, which also covers subscriptions handed out after the broker
// was closed (their channels are closed eagerly in Subscribe).
func (s *Subscription) terminateLocked() {
	if s.terminated {
		return
	}
	s.terminated = true

	if set := s.broker.subscriptions[s.topic]; set != nil {
		delete(set, s)
		if len(set) == 0 {
			delete(s.broker.subscriptions, s.topic)
		}
	}
	// Off closes the emitter channel and removes the listener; safe
	// because the emitter serializes Emit and Off with its own mutex.
	if s.raw != nil {
		s.broker.e.Off(string(s.topic), s.raw)
	}
	close(s.done)
	close(s.out)
}

// terminate is the mutex-free wrapper used from goroutine exit paths.
func (s *Subscription) terminate() {
	s.broker.mu.Lock()
	defer s.broker.mu.Unlock()
	s.terminateLocked()
}

// listen reads Postgres NOTIFY messages and fans them out through the
// emitter until the broker is closed. pq.Listener.Close does not close its
// Notify channel, so shutdown is driven by d.done instead.
func (d *DbPubSub) listen(listener *pq.Listener) {
	defer d.wg.Done()
	for {
		select {
		case <-d.done:
			log.Printf("pubsub: terminating pg listener")
			return
		case msg, ok := <-listener.Notify:
			if !ok {
				return
			}
			if msg == nil {
				// pq sends a nil notification after a reconnect; nothing to
				// dispatch, just keep listening.
				continue
			}
			d.dispatch(msg.Channel, msg.Extra)
		}
	}
}

func (d *DbPubSub) dispatch(topic string, payload string) {
	var event Event
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		log.Printf("pubsub: unable to unmarshal db event: %s", payload)
		return
	}

	scoped := topic + ":" + event.Subject
	log.Printf("pubsub: emitting: %s, %+v", scoped, event)
	d.e.Emit(scoped, event)
}

// Close shuts the broker down: it stops the Postgres listener, retires every
// subscription (closing their Events channels) and waits for all internal
// goroutines to exit. It is safe to call more than once.
func (d *DbPubSub) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true

	listener := d.listener
	for topic, set := range d.subscriptions {
		for sub := range set {
			sub.terminateLocked()
		}
		delete(d.subscriptions, topic)
	}
	d.mu.Unlock()

	close(d.done)
	if listener != nil {
		if err := listener.Close(); err != nil {
			log.Printf("pubsub: error closing listener: %s", err)
		}
	}
	d.wg.Wait()
	return nil
}

// Ensure DbPubSub satisfies the PubSub interface.
var _ PubSub = (*DbPubSub)(nil)
