package web

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"net/http"
	"os"
	"sync"

	"github.com/bic4907/webrtc/common"
	"github.com/bic4907/webrtc/wrtc"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v3"
)

var upgrader = websocket.Upgrader{} // use default options

func StartWebService() {
	var address = ":10001"

	http.HandleFunc("/", indexHandler)

	pwd, _ := os.Getwd()
	http.Handle("/static/", http.StripPrefix("/static", http.FileServer(http.Dir(pwd+"/web/src/static"))))

	hub := NewHub()
	go hub.Run()
	http.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		websocketHandler(hub, w, r)
	})

	var err error
	if fileExists("certs/cert.pem") && fileExists("certs/privkey.pem") {
		fmt.Println(fmt.Sprintf("Server opened as HTTPS (%s, %s)", "https://127.0.0.1"+address, "https://0.0.0.0"+address))
		err = http.ListenAndServeTLS(address, "certs/cert.pem", "certs/privkey.pem", nil)
	} else {
		fmt.Println(fmt.Sprintf("Server opened as HTTP (%s, %s)", "http://127.0.0.1"+address, "http://0.0.0.0"+address))
		err = http.ListenAndServe(address, nil)
	}

	if err != nil {
		fmt.Println(err)
	}
}

func indexHandler(w http.ResponseWriter, r *http.Request) {
	pwd, _ := os.Getwd()
	data, err := ioutil.ReadFile(pwd + "/web/src/index.html")
	if err != nil {
		fmt.Println(err)
	}
	_, _ = w.Write(data)
}

// connectionState tracks the single role owned by one websocket. A connection
// is either a broadcaster or a subscriber; the teardown flags ensure the
// cleanup runs exactly once even though read-loop failure, writer failure and
// process-level events can all trigger it.
type connectionState struct {
	hub *Hub
	c   *websocket.Conn

	// writeMu serializes every write on c. gorilla/websocket permits one
	// concurrent writer at most, and writes originate from several places:
	// the read pump (responses, duplicatedSession), the write pump
	// (signaling offers) and pion ICE-candidate callbacks. Without this
	// lock those goroutines race on the connection.
	writeMu sync.Mutex

	mu          sync.Mutex
	broadcaster *wrtc.Broadcaster
	subscriber  *wrtc.Subscriber

	// roleReady is closed once a role (broadcaster/subscriber) is assigned,
	// waking the write pump without any polling.
	roleReady chan struct{}
	roleOnce  sync.Once

	cleanedUp bool
	done      chan struct{}
}

// write is the only supported way to send a frame on this connection.
func (s *connectionState) write(messageType int, data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.c.WriteMessage(messageType, data)
}

func websocketHandler(hub *Hub, w http.ResponseWriter, r *http.Request) {
	c, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	state := &connectionState{
		hub:       hub,
		c:         c,
		done:      make(chan struct{}),
		roleReady: make(chan struct{}),
	}

	// Single cleanup path. Idempotent and safe under any failure ordering.
	defer state.cleanup()

	go state.writePump()

	state.readPump()
}

func (s *connectionState) cleanup() {
	s.mu.Lock()
	if s.cleanedUp {
		s.mu.Unlock()
		return
	}
	s.cleanedUp = true
	b := s.broadcaster
	sub := s.subscriber
	s.mu.Unlock()

	close(s.done)
	_ = s.c.Close()

	if b != nil {
		// Broadcaster.Close is idempotent (closeOnce): it finalizes the
		// recording once and fires the hub's one-shot unregister callback.
		b.Close()
		b.Ws = nil
	}
	if sub != nil {
		s.hub.RemoveSubscriber(sub)
		sub.Ws = nil
	}
}

// markRole stores the negotiated role and wakes the write pump exactly once.
func (s *connectionState) markRole(b *wrtc.Broadcaster, sub *wrtc.Subscriber) {
	s.mu.Lock()
	s.broadcaster = b
	s.subscriber = sub
	s.mu.Unlock()
	s.roleOnce.Do(func() { close(s.roleReady) })
}

// writePump forwards signaling messages produced by the hub to the websocket.
// It waits (without polling) for a role assignment or teardown, then blocks on
// the role's MessageChannel. Hub sends use non-blocking channels so a dead
// pump cannot stall room processing.
func (s *connectionState) writePump() {
	select {
	case <-s.roleReady:
	case <-s.done:
		return
	}

	for {
		s.mu.Lock()
		b := s.broadcaster
		sub := s.subscriber
		s.mu.Unlock()

		var message []byte
		switch {
		case b != nil:
			select {
			case message = <-b.MessageChannel:
			case <-s.done:
				return
			}
		case sub != nil:
			select {
			case message = <-sub.MessageChannel:
			case <-s.done:
				return
			}
		default:
			return
		}

		if err := s.write(websocket.TextMessage, message); err != nil {
			// Write failure means the peer is gone; trigger the single
			// cleanup path and stop the pump.
			go s.cleanup()
			return
		}
	}
}

func (s *connectionState) readPump() {
	for {
		mt, message, err := s.c.ReadMessage()
		if err != nil {
			return
		}

		var data map[string]string
		if err = json.Unmarshal(message, &data); err != nil {
			fmt.Println(err)
			continue
		}

		switch data["type"] {
		case "broadcastRequest":
			if err := s.handleBroadcastRequest(mt, data); err != nil {
				fmt.Println(err)
				return
			}
		case "subscribeRequest":
			if err := s.handleSubscribeRequest(mt, data); err != nil {
				fmt.Println(err)
				return
			}
		case "iceCandidate":
			var actual webrtc.ICECandidateInit
			if err := json.Unmarshal([]byte(data["message"]), &actual); err == nil {
				if s.broadcaster != nil && s.broadcaster.Pc != nil {
					_ = s.broadcaster.Pc.AddICECandidate(actual)
				} else if s.subscriber != nil && s.subscriber.Pc != nil {
					_ = s.subscriber.Pc.AddICECandidate(actual)
				}
			}
		case "remoteAnswer":
			b, decErr := base64.StdEncoding.DecodeString(data["message"])
			if decErr != nil {
				fmt.Println(decErr)
				continue
			}
			answer := webrtc.SessionDescription{}
			if err := json.Unmarshal(b, &answer); err != nil {
				fmt.Println(err)
				continue
			}
			if s.broadcaster != nil && s.broadcaster.Pc != nil {
				_ = s.broadcaster.Pc.SetRemoteDescription(answer)
			} else if s.subscriber != nil && s.subscriber.Pc != nil {
				_ = s.subscriber.Pc.SetRemoteDescription(answer)
			}
		}
	}
}

func (s *connectionState) handleBroadcastRequest(mt int, data map[string]string) error {
	b, err := base64.StdEncoding.DecodeString(data["message"])
	if err != nil {
		return err
	}

	offer := webrtc.SessionDescription{}
	if err = json.Unmarshal(b, &offer); err != nil {
		return err
	}

	uid, _ := uuid.NewRandom()
	broadcaster := &wrtc.Broadcaster{
		Ws:               s.c,
		Uid:              uid,
		UserId:           data["userId"],
		RoomId:           data["roomId"],
		BroadcastId:      data["roomId"] + "_" + data["userId"],
		BroadcastChannel: make(chan common.BroadcastChunk),
		IsBroadcasted:    false,
		MessageChannel:   make(chan []byte, 16),
		DoneChannel:      make(chan struct{}),
	}

	// Build the new peer connection (and its idempotent recorder) first so a
	// duplicate-push replacement installs a fully usable session rather than
	// a bare registry entry.
	pc, err := wrtc.MakeBroadcasterPeerConnection(offer, broadcaster)
	if err != nil {
		return err
	}

	go func() {
		// Media packets from this session are handed to the hub. The select
		// on the session's Done channel guarantees the goroutine exits on
		// teardown instead of blocking on a channel that is never closed.
		for {
			select {
			case <-broadcaster.Done():
				return
			case chunk, ok := <-broadcaster.BroadcastChannel:
				if !ok {
					return
				}
				if broadcaster.Closed() {
					return
				}
				s.hub.BroadcastChunk(chunk)
			}
		}
	}()

	// Duplicate push: atomically replace the previous session. The old
	// recording is finalized, the old connection is told it is duplicated and
	// closed, and subscribers are moved off the old session before the new
	// one can send media. The new connection still completes its own WebRTC
	// handshake below via a normal remoteDescription response.
	if prev := s.hub.GetBroadcaster(broadcaster.BroadcastId); prev != nil {
		// Notify the old session through its own MessageChannel so the frame
		// is emitted by that connection's single write pump, never written
		// directly here (which would race the pump on the same websocket).
		dupMsg, _ := json.Marshal(map[string]interface{}{"type": "duplicatedSession"})
		select {
		case prev.MessageChannel <- dupMsg:
		default:
		}
		// ReplaceBroadcaster closes the old peer connection, recorder and
		// websocket through its idempotent Close, which also stops the old
		// write pump once the frame above is flushed.
		s.hub.ReplaceBroadcaster(broadcaster)
	}

	payload := map[string]interface{}{
		"type":    "remoteDescription",
		"message": pc.LocalDescription(),
	}
	msg, _ := json.Marshal(payload)
	if err = s.write(mt, msg); err != nil {
		return err
	}

	s.markRole(broadcaster, nil)
	// On a duplicate push the session is already installed by
	// ReplaceBroadcaster; registering again is a harmless no-op guarded by
	// the room identity checks. Register unconditionally keeps both paths
	// converging on the same wiring.
	if s.hub.GetBroadcaster(broadcaster.BroadcastId) != broadcaster {
		s.hub.RegisterBroadcaster(broadcaster)
	}
	return nil
}

func (s *connectionState) handleSubscribeRequest(mt int, data map[string]string) error {
	b, err := base64.StdEncoding.DecodeString(data["message"])
	if err != nil {
		return err
	}

	offer := webrtc.SessionDescription{}
	if err = json.Unmarshal(b, &offer); err != nil {
		return err
	}

	uid, _ := uuid.NewRandom()
	subscriber := &wrtc.Subscriber{
		Ws:             s.c,
		Uid:            uid,
		UserId:         data["userId"],
		RoomId:         data["roomId"],
		BroadcastId:    data["roomId"] + "_" + data["userId"],
		Receiver:       make(chan common.BroadcastChunk, 64),
		MessageChannel: make(chan []byte, 16),
		DoneChannel:    make(chan struct{}),
	}

	pc, err := wrtc.MakeSubscriberPeerConnection(offer, subscriber)
	if err != nil {
		return err
	}

	payload := map[string]interface{}{
		"type":    "remoteDescription",
		"message": pc.LocalDescription(),
	}
	msg, _ := json.Marshal(payload)
	if err = s.write(mt, msg); err != nil {
		return err
	}

	s.markRole(nil, subscriber)
	s.hub.AddSubscriber(subscriber)
	return nil
}
