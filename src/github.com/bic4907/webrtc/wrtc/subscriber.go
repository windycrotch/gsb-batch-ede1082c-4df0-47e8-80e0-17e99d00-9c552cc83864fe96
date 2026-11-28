package wrtc

import (
	"encoding/json"
	"strings"
	"sync"

	"github.com/bic4907/webrtc/common"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/pion/webrtc/v3"
)

type Subscriber struct {
	Pc             *webrtc.PeerConnection
	Ws             *websocket.Conn
	MessageChannel chan []byte

	Uid uuid.UUID

	LastHit int64

	UserId      string
	RoomId      string
	BroadcastId string

	VideoTrack *webrtc.TrackLocalStaticRTP
	AudioTrack *webrtc.TrackLocalStaticRTP

	Receiver chan common.BroadcastChunk

	// DoneChannel is closed once by Close so the media receiver goroutine
	// exits instead of blocking forever on a channel that nobody closes.
	DoneChannel chan struct{}

	// lifecycleMu + closeOnce make leave/teardown idempotent: a websocket
	// disconnect, an explicit unsubscribe and a hub-driven removal all
	// converge on the single Close call.
	lifecycleMu sync.Mutex
	closeOnce   sync.Once
	closed      bool

	// Attached marks whether the subscriber currently has a media
	// relationship with a broadcaster. The hub flips it under its own
	// serialization so a subscriber never holds relationships with two
	// broadcaster sessions at once.
	Attached bool
}

// Closed reports whether the subscriber has left.
func (s *Subscriber) Closed() bool {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	return s.closed
}

// Close tears down the subscriber exactly once. Closing DoneChannel stops the
// media receiver goroutine; the peer connection and websocket are released too.
func (s *Subscriber) Close() {
	s.closeOnce.Do(func() {
		s.lifecycleMu.Lock()
		s.closed = true
		done := s.DoneChannel
		s.lifecycleMu.Unlock()

		if done != nil {
			close(done)
		}
		if s.Pc != nil {
			_ = s.Pc.Close()
		}
		if s.Ws != nil {
			_ = s.Ws.Close()
		}
	})
}

func MakeSubscriberPeerConnection(description webrtc.SessionDescription, subscriber *Subscriber) (*webrtc.PeerConnection, error) {

	m := webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		return nil, err
	}

	api := webrtc.NewAPI(webrtc.WithMediaEngine(&m))

	pc, err := api.NewPeerConnection(WebRTCConfig)
	if err != nil {
		return nil, err
	}

	subscriber.Pc = pc

	if subscriber.DoneChannel == nil {
		subscriber.DoneChannel = make(chan struct{})
	}
	done := subscriber.DoneChannel

	go func() {
		for {
			select {
			case <-done:
				return
			case chunk, ok := <-subscriber.Receiver:
				if !ok {
					return
				}
				if subscriber.Closed() {
					// Subscriber left: drop the packet; the hub uses a
					// non-blocking send so it never waits on us anyway.
					continue
				}

				switch chunk.CodecType {
				case webrtc.RTPCodecTypeAudio:
					if subscriber.AudioTrack != nil {
						_ = subscriber.AudioTrack.WriteRTP(chunk.Chunk)
					}
				default:
					if subscriber.VideoTrack != nil {
						_ = subscriber.VideoTrack.WriteRTP(chunk.Chunk)
					}
				}
			}
		}
	}()

	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil || subscriber.Closed() {
			return
		}

		b, err := json.Marshal(c.ToJSON())
		if err != nil {
			return
		}

		payload := map[string]interface{}{
			"type":    "iceCandidate",
			"message": string(b),
		}
		message, _ := json.Marshal(payload)

		// Route through the single write pump via MessageChannel so pion
		// goroutines never write the websocket concurrently.
		select {
		case subscriber.MessageChannel <- message:
		default:
		}
	})

	pc.OnDataChannel(func(d *webrtc.DataChannel) {
		if d.Label() == "health-check" {
			d.OnMessage(func(msg webrtc.DataChannelMessage) {
				arr := strings.Split(string(msg.Data), "-")
				if len(arr) > 1 {
					d.SendText("pong-" + arr[1])
				}
				subscriber.LastHit = makeTimestamp()
			})
		}
	})

	if err = pc.SetRemoteDescription(description); err != nil {
		_ = pc.Close()
		return nil, err
	}

	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		_ = pc.Close()
		return nil, err
	}

	if err = pc.SetLocalDescription(answer); err != nil {
		_ = pc.Close()
		return nil, err
	}

	return pc, nil
}
