package wrtc

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bic4907/webrtc/common"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v3"
)

type Broadcaster struct {
	Pc             *webrtc.PeerConnection
	Ws             *websocket.Conn
	MessageChannel chan []byte

	Uid      uuid.UUID
	Recorder Recorder

	// lastHit is accessed from the health-check callback (write) and the
	// timeout goroutine (read); use the Touch/LastHitMs accessors rather than
	// touching the field directly so the access is race-free.
	lastHit int64

	UserId      string
	RoomId      string
	BroadcastId string

	VideoTrack *webrtc.TrackRemote
	AudioTrack *webrtc.TrackRemote

	BroadcastChannel chan common.BroadcastChunk
	IsBroadcasted    bool

	// DoneChannel is closed once by Close so the media-forward goroutine
	// started by the websocket layer exits instead of blocking on an
	// unclosed channel. It is initialized by the caller before any goroutine
	// starts, and MakeBroadcasterPeerConnection fills it only if unset.
	DoneChannel chan struct{}

	// teardownMu guards the session lifecycle. closeOnce makes the full
	// teardown (recorder finalization + peer connection + websocket) run
	// exactly once even when timeout, disconnect and duplicate-session
	// replacement arrive concurrently.
	teardownMu sync.Mutex
	closeOnce  sync.Once
	closed     bool

	// OnClosed, when set, is invoked exactly once after teardown. The hub
	// uses it to remove the session and notify subscribers. It must never
	// block the media goroutines, so callers wire it to an asynchronous
	// delivery channel.
	OnClosed func(*Broadcaster)
}

// Closed reports whether this broadcaster session has been torn down.
func (b *Broadcaster) Closed() bool {
	b.teardownMu.Lock()
	defer b.teardownMu.Unlock()
	return b.closed
}

// Touch records the latest health-check timestamp (race-free).
func (b *Broadcaster) Touch() {
	atomic.StoreInt64(&b.lastHit, makeTimestamp())
}

// LastHitMs returns the latest health-check timestamp, or 0 before the first
// health check arrives.
func (b *Broadcaster) LastHitMs() int64 {
	return atomic.LoadInt64(&b.lastHit)
}

// Close tears the broadcaster session down exactly once. It is safe to call
// from the video timeout goroutine, the websocket read loop and a concurrent
// duplicate-push replacement: every call after the first is a no-op.
//
// Ordering matters: the recording is finalized first (so no media can be
// stored after teardown begins), then the peer connection is closed (which
// unblocks every ReadRTP loop), and finally the websocket. The OnClosed
// callback fires once so the hub can clean room state and notify subscribers
// a single time.
func (b *Broadcaster) Close() {
	b.closeOnce.Do(func() {
		b.teardownMu.Lock()
		b.closed = true
		done := b.DoneChannel
		b.teardownMu.Unlock()

		if done != nil {
			close(done)
		}

		if b.Recorder != nil {
			if err := b.Recorder.Close(); err != nil {
				log(b.Uid, fmt.Sprintf("Recorder close error: %v", err))
			}
		}

		if b.Pc != nil {
			_ = b.Pc.Close()
		}
		if b.Ws != nil {
			_ = b.Ws.Close()
		}

		log(b.Uid, "Broadcaster session closed")

		if b.OnClosed != nil {
			b.OnClosed(b)
		}
	})
}

// Done returns the channel closed when this session tears down.
func (b *Broadcaster) Done() <-chan struct{} {
	return b.DoneChannel
}

func MakeBroadcasterPeerConnection(description webrtc.SessionDescription, broadcaster *Broadcaster) (*webrtc.PeerConnection, error) {

	m := webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		return nil, err
	}

	api := webrtc.NewAPI(webrtc.WithMediaEngine(&m))

	pc, err := api.NewPeerConnection(WebRTCConfig)
	if err != nil {
		return nil, err
	}

	if _, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio); err != nil {
		_ = pc.Close()
		return nil, err
	}
	if _, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo); err != nil {
		_ = pc.Close()
		return nil, err
	}

	broadcaster.Recorder = NewRecorder(broadcaster)
	broadcaster.Pc = pc
	if broadcaster.DoneChannel == nil {
		broadcaster.DoneChannel = make(chan struct{})
	}

	var videoCheckerChannel *webrtc.DataChannel

	pc.OnTrack(func(track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {

		if track.Kind() == webrtc.RTPCodecTypeVideo {
			broadcaster.VideoTrack = track

			go func() {
				ticker := time.NewTicker(time.Second * 1)
				defer ticker.Stop()
				for range ticker.C {
					if broadcaster.Closed() {
						return
					}
					if errSend := pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(track.SSRC())}}); errSend != nil {
						return
					}
				}
			}()

			go func() {
				ticker := time.NewTicker(time.Second * 1)
				defer ticker.Stop()
				for range ticker.C {
					if broadcaster.Closed() {
						return
					}
					if last := broadcaster.LastHitMs(); last != -1 && makeTimestamp()-last > 3000 {
						log(broadcaster.Uid, "Closed with Time-out")
						broadcaster.Close()
						return
					}

					if videoCheckerChannel != nil {
						if err := videoCheckerChannel.SendText("video-ok"); err != nil {
							return
						}
					}
				}
			}()
		} else {
			broadcaster.AudioTrack = track
		}

		for {
			rtpPacket, _, err := track.ReadRTP()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return
				}
				// Peer connection closed during teardown: stop quietly
				// instead of panicking the whole process.
				if broadcaster.Closed() {
					return
				}
				log(broadcaster.Uid, fmt.Sprintf("ReadRTP ended: %v", err))
				return
			}

			// A session can be torn down while a packet is in flight.
			// Drop it rather than recording or forwarding stale media.
			if broadcaster.Closed() {
				return
			}

			switch track.Kind() {
			case webrtc.RTPCodecTypeAudio:
				if err := broadcaster.Recorder.PushOpus(rtpPacket); err != nil && !errors.Is(err, ErrRecorderClosed) {
					log(broadcaster.Uid, fmt.Sprintf("Recorder PushOpus error: %v", err))
				}

				chunk := common.BroadcastChunk{BroadcastId: broadcaster.BroadcastId, Chunk: rtpPacket, CodecType: webrtc.RTPCodecTypeAudio}
				broadcaster.forwardChunk(chunk)

			case webrtc.RTPCodecTypeVideo:
				if err := broadcaster.Recorder.PushVP8(rtpPacket); err != nil && !errors.Is(err, ErrRecorderClosed) {
					log(broadcaster.Uid, fmt.Sprintf("Recorder PushVP8 error: %v", err))
				}

				chunk := common.BroadcastChunk{BroadcastId: broadcaster.BroadcastId, Chunk: rtpPacket, CodecType: webrtc.RTPCodecTypeVideo}
				broadcaster.forwardChunk(chunk)
			}
		}
	})

	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil || broadcaster.Closed() {
			return
		}

		b, err := json.Marshal(c.ToJSON())
		if err != nil {
			log(broadcaster.Uid, fmt.Sprintf("ICE candidate marshal error: %v", err))
			return
		}

		payload := map[string]interface{}{
			"type":    "iceCandidate",
			"message": string(b),
		}
		message, _ := json.Marshal(payload)

		// Hand the frame to the single write pump instead of touching the
		// websocket here: ICE callbacks run on pion goroutines that must
		// never race the read pump / write pump on the same connection.
		select {
		case broadcaster.MessageChannel <- message:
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
				broadcaster.Touch()
			})
		}

		if d.Label() == "video-check" {
			videoCheckerChannel = d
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

// forwardChunk hands a media chunk to the hub unless the session is gone.
// The send is non-blocking: once the session closes, its forward goroutine
// stops draining the channel, and a blocked send here would pin the RTP read
// loop until the peer connection finally closes. Selecting on Done releases
// it immediately, and the default branch drops a packet for a slow consumer
// rather than stalling the whole media path.
func (b *Broadcaster) forwardChunk(chunk common.BroadcastChunk) {
	select {
	case <-b.DoneChannel:
		return
	default:
	}

	select {
	case <-b.DoneChannel:
		return
	case b.BroadcastChannel <- chunk:
	case <-time.After(100 * time.Millisecond):
		// Slow or absent consumer: drop rather than block the read loop.
	}
}
