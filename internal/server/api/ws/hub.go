package ws

import (
	"context"
	"encoding/json"
	"log"
	"sync"
	"time"

	"game-server/internal/redis"
	"game-server/internal/server/domain"
)

type PlayerPos struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// Default spawn position used when a member has not moved yet but must appear in
// a reconnect snapshot.
const (
	defaultSpawnX = 400
	defaultSpawnY = 300
)

// Membership keeps the persisted room membership in sync with live WebSocket
// connections. Implementations must be safe for concurrent use. Both methods
// are best-effort: failures (unknown room, full room, Redis down) must not
// break real-time delivery.
type Membership interface {
	EnsureMember(ctx context.Context, roomID, playerID string)
	RemoveMember(ctx context.Context, roomID, playerID string)
}

// Hub owns the real-time state for every room. A room maps playerID -> Client,
// so a given player can hold at most one live connection per room. Membership,
// nicknames and positions are all keyed by playerID, which keeps the member set
// unique under concurrent joins and reconnects.
type Hub struct {
	// mu guards all maps below. It is held across (non-blocking) channel sends
	// so that a channel can never be closed while another goroutine is sending
	// on it.
	mu        sync.Mutex
	rooms     map[string]map[string]*Client
	positions map[string]map[string]PlayerPos
	nicknames map[string]map[string]string

	register   chan *Client
	unregister chan *Client
	// done is closed when Run exits, so client goroutines never block forever
	// trying to hand a client back to a stopped hub.
	done chan struct{}

	membership Membership
}

func NewHub() *Hub {
	return &Hub{
		rooms:      make(map[string]map[string]*Client),
		positions:  make(map[string]map[string]PlayerPos),
		nicknames:  make(map[string]map[string]string),
		register:   make(chan *Client, 64),
		unregister: make(chan *Client, 64),
		done:       make(chan struct{}),
	}
}

// retireClient asks the hub to process the client as a normal departure. It is
// safe to call multiple times (and from both pumps); the hub ignores duplicates.
// It never blocks indefinitely: once Run has stopped the call returns.
func (h *Hub) retireClient(client *Client) {
	select {
	case h.unregister <- client:
	case <-h.done:
	}
}

// SetMembership wires an optional membership store. It may be called before Run
// starts; nil disables store synchronization.
func (h *Hub) SetMembership(m Membership) {
	h.mu.Lock()
	h.membership = m
	h.mu.Unlock()
}

func (h *Hub) membershipOrNil() Membership {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.membership
}

// RoomSnapshot is the point-in-time view of a room's live membership: the player
// IDs with a live connection, their nicknames, and their last known positions.
// The player list is the same membership set reflected by the HTTP room query
// (modulo HTTP-only members that never opened a WebSocket).
func (h *Hub) RoomSnapshot(roomID string) (players, nicknames []string, positions map[string]PlayerPos) {
	h.mu.Lock()
	defer h.mu.Unlock()

	positions = make(map[string]PlayerPos, len(h.positions[roomID]))
	for pid, pos := range h.positions[roomID] {
		positions[pid] = pos
	}
	for pid := range h.rooms[roomID] {
		players = append(players, pid)
		if nick, ok := h.nicknames[roomID][pid]; ok {
			nicknames = append(nicknames, nick)
		}
	}
	return players, nicknames, positions
}

// ClientCount returns the number of live connections in a room.
func (h *Hub) ClientCount(roomID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.rooms[roomID])
}

func (h *Hub) Run(ctx context.Context, rdb *redis.Client) {
	defer close(h.done)
	go h.startRedisSubscriber(ctx, rdb)

	for {
		select {
		case client := <-h.register:
			h.handleRegister(client)
		case client := <-h.unregister:
			h.handleUnregister(client)
		case <-ctx.Done():
			return
		}
	}
}

func (h *Hub) handleRegister(client *Client) {
	// Ensure the persisted membership reflects this live connection so the HTTP
	// room query and the WebSocket room state agree. This is idempotent and
	// ignores capacity/unknown-room errors (a WS connection may target a room
	// that only exists in real-time).
	if m := h.membershipOrNil(); m != nil {
		m.EnsureMember(context.Background(), client.RoomID, client.PlayerID)
	}

	nickname := client.Nickname
	if nickname == "" {
		nickname = client.PlayerID
	}

	h.mu.Lock()
	roomClients := h.rooms[client.RoomID]
	if roomClients == nil {
		roomClients = make(map[string]*Client)
		h.rooms[client.RoomID] = roomClients
	}
	old := roomClients[client.PlayerID]
	roomClients[client.PlayerID] = client

	if h.nicknames[client.RoomID] == nil {
		h.nicknames[client.RoomID] = make(map[string]string)
	}
	h.nicknames[client.RoomID][client.PlayerID] = nickname

	superseded := old != nil && old != client
	if superseded {
		// Close the superseded connection's channel while holding the lock, so
		// no concurrent broadcast can be sending on it. It is already out of the
		// room map, so this is the only close it will ever get.
		safeClose(old.Send)
	}
	h.mu.Unlock()

	if superseded {
		// The reconnecting player immediately gets a full snapshot so refreshing
		// restores every other player's position and nickname. No player_joined
		// is broadcast: the player was already a member, so others must not see a
		// duplicate join.
		h.sendRoomState(client, true)
		return
	}

	// Fresh connection: deliver a snapshot only when there is existing position
	// state (historical behaviour). Then announce the join exactly once.
	h.sendRoomState(client, false)

	h.BroadcastToRoom(client.RoomID, domain.Event{
		Type:      domain.EventPlayerJoined,
		RoomID:    client.RoomID,
		PlayerID:  client.PlayerID,
		Payload:   map[string]string{"nickname": nickname},
		Timestamp: time.Now(),
	})
}

func (h *Hub) handleUnregister(client *Client) {
	h.mu.Lock()
	roomClients := h.rooms[client.RoomID]
	if roomClients == nil || roomClients[client.PlayerID] != client {
		// Superseded by a reconnect, or already evicted by a failed broadcast.
		// Do not touch the (new) live connection or remove membership.
		h.mu.Unlock()
		return
	}

	delete(roomClients, client.PlayerID)
	if nicks := h.nicknames[client.RoomID]; nicks != nil {
		delete(nicks, client.PlayerID)
	}
	if pos := h.positions[client.RoomID]; pos != nil {
		delete(pos, client.PlayerID)
	}
	lastOne := len(roomClients) == 0
	if lastOne {
		delete(h.rooms, client.RoomID)
		delete(h.nicknames, client.RoomID)
		delete(h.positions, client.RoomID)
	}
	// client is no longer in the map, so this is the single close for it.
	safeClose(client.Send)
	h.mu.Unlock()

	if m := h.membershipOrNil(); m != nil {
		m.RemoveMember(context.Background(), client.RoomID, client.PlayerID)
	}

	h.BroadcastToRoom(client.RoomID, domain.Event{
		Type:      domain.EventPlayerLeft,
		RoomID:    client.RoomID,
		PlayerID:  client.PlayerID,
		Timestamp: time.Now(),
	})
}

// sendRoomState sends the current positions and nicknames to a single client.
//
// When force is true (a reconnect), every live member is included: members with
// no recorded movement get the default spawn position, so the payload always
// describes all current players. When force is false (a fresh connection) it is
// a no-op unless some player has already moved, preserving the historical
// event ordering where a fresh joiner first receives player_joined.
func (h *Hub) sendRoomState(client *Client, force bool) {
	h.mu.Lock()
	positions := make(map[string]PlayerPos, len(h.positions[client.RoomID]))
	for pid, pos := range h.positions[client.RoomID] {
		positions[pid] = pos
	}
	if force {
		for pid := range h.rooms[client.RoomID] {
			if _, ok := positions[pid]; !ok {
				positions[pid] = PlayerPos{X: defaultSpawnX, Y: defaultSpawnY}
			}
		}
	}
	nicknames := make(map[string]string, len(h.nicknames[client.RoomID]))
	for pid, nick := range h.nicknames[client.RoomID] {
		nicknames[pid] = nick
	}
	h.mu.Unlock()

	if !force && len(positions) == 0 {
		return
	}

	event := domain.Event{
		Type:   domain.EventRoomState,
		RoomID: client.RoomID,
		Payload: map[string]interface{}{
			"positions": positions,
			"nicknames": nicknames,
		},
		Timestamp: time.Now(),
	}

	data, err := json.Marshal(event)
	if err != nil {
		return
	}

	h.mu.Lock()
	current := h.rooms[client.RoomID][client.PlayerID] == client
	if current {
		select {
		case client.Send <- data:
		default:
			// A brand-new connection has an empty buffer; dropping here would
			// only drop a state snapshot, which the client can recover from.
		}
	}
	h.mu.Unlock()
}

// HandleMessage processes a client-originated message. Messages from a client
// that has been superseded by a reconnect are ignored.
func (h *Hub) HandleMessage(client *Client, data []byte) {
	if !h.isCurrent(client) {
		return
	}

	var msg struct {
		Type   string   `json:"type"`
		X      *float64 `json:"x,omitempty"`
		Y      *float64 `json:"y,omitempty"`
		CoinId string   `json:"coinId,omitempty"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return
	}

	switch msg.Type {
	case "move":
		if msg.X == nil || msg.Y == nil {
			return
		}

		h.mu.Lock()
		if h.positions[client.RoomID] == nil {
			h.positions[client.RoomID] = make(map[string]PlayerPos)
		}
		h.positions[client.RoomID][client.PlayerID] = PlayerPos{X: *msg.X, Y: *msg.Y}
		h.mu.Unlock()

		event := domain.Event{
			Type:     domain.EventPlayerMoved,
			RoomID:   client.RoomID,
			PlayerID: client.PlayerID,
			Payload: map[string]float64{
				"x": *msg.X,
				"y": *msg.Y,
			},
			Timestamp: time.Now(),
		}
		h.BroadcastToRoom(client.RoomID, event)

	case "collect":
		if msg.CoinId == "" {
			return
		}

		event := domain.Event{
			Type:     domain.EventCoinCollected,
			RoomID:   client.RoomID,
			PlayerID: client.PlayerID,
			Payload: map[string]interface{}{
				"coinId": msg.CoinId,
			},
			Timestamp: time.Now(),
		}
		h.BroadcastToRoom(client.RoomID, event)
	}
}

func (h *Hub) isCurrent(client *Client) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.rooms[client.RoomID][client.PlayerID] == client
}

// BroadcastToRoom delivers an event to every live client in the room without
// blocking on slow consumers. A client whose send buffer is full is treated as
// failed: it is removed from the room (membership, nickname and position) and
// closed exactly once, then a player_left event is broadcast so everyone else
// observes a clean departure.
//
// All map mutation and channel sends happen under h.mu, so a closed channel is
// never sent on and a channel is never closed twice.
func (h *Hub) BroadcastToRoom(roomID string, event domain.Event) {
	data, err := json.Marshal(event)
	if err != nil {
		return
	}

	h.mu.Lock()
	roomClients := h.rooms[roomID]
	var failed []*Client
	for playerID, client := range roomClients {
		select {
		case client.Send <- data:
		default:
			delete(roomClients, playerID)
			if nicks := h.nicknames[roomID]; nicks != nil {
				delete(nicks, playerID)
			}
			if pos := h.positions[roomID]; pos != nil {
				delete(pos, playerID)
			}
			failed = append(failed, client)
		}
	}
	if len(roomClients) == 0 {
		delete(h.rooms, roomID)
		delete(h.nicknames, roomID)
		delete(h.positions, roomID)
	}
	for _, client := range failed {
		safeClose(client.Send)
	}
	h.mu.Unlock()

	if len(failed) == 0 {
		return
	}

	m := h.membershipOrNil()
	for _, client := range failed {
		if m != nil {
			m.RemoveMember(context.Background(), roomID, client.PlayerID)
		}
		h.BroadcastToRoom(roomID, domain.Event{
			Type:      domain.EventPlayerLeft,
			RoomID:    roomID,
			PlayerID:  client.PlayerID,
			Timestamp: time.Now(),
		})
	}
}

// safeClose closes a send channel at most once. Callers must guarantee that no
// other goroutine can send on the channel concurrently (the hub's mutex).
func safeClose(ch chan []byte) {
	defer func() {
		// A concurrent close is a no-op failure mode; never let it crash the
		// server.
		_ = recover()
	}()
	close(ch)
}

func (h *Hub) startRedisSubscriber(ctx context.Context, rdb *redis.Client) {
	if rdb == nil {
		return
	}

	pubsub := rdb.PSubscribe(ctx, "room:*")
	defer pubsub.Close()

	ch := pubsub.Channel()
	for msg := range ch {
		var event domain.Event
		if err := json.Unmarshal([]byte(msg.Payload), &event); err != nil {
			log.Printf("Failed to unmarshal Redis event: %v", err)
			continue
		}
		h.BroadcastToRoom(event.RoomID, event)
	}
}
