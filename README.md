# WebRTC Broadcasting Recording
This repository is not a peer-to-peer example. The server totally cares signaling and broadcasting

## Features
- Multiple Broadcaster, multiple subscribers architecture (1:N SFU)
- Subscribers listen events `Broadcaster Connected`, `Broadcaster Disconnected`
- Recording Broadcaster's Tracks as `.mp4` using ffmpeg
- Go-lang SFU server, web-based demostration client
- Signaling (Offer, Answer) using gorilla websocket

## How To Run

### Dockerfile
You need to install Docker (Windows, Linux, MacOS) on your computer.

```
cd WebRTC-Broadcast-Recording
docker-compose up
```
You also change exposed port using docker-compose's port-forwarding option.
Our Dockerfile will automatically install go-lang and FFmpeg on docker image.


### Go compiling
If you didn't install FFmpeg, you need to install your own version of FFmpeg binaries.
On your command line, `ffmpeg` command should be available. FFmpeg is needed to record your video and audio track as a MPEG4 media file.

```
cd src/github.com/bic4907/webrtc   
go run main.go
```

## Architecture
Our repository is Server (Go)-Client (Javascript) architecture. 
WIP  


## Session lifecycle and concurrency guarantees

Each room is guarded by its own lock, so the following invariants hold even
when events arrive concurrently:

- **One active broadcaster session per room.** A duplicate push with the same
  room id atomically replaces the old session: the old recording is finalized
  once, the old peer connection and websocket are closed, and subscribers are
  detached from the old session before the replacement starts sending media.
  A stale teardown event from the replaced session is a no-op and never
  produces a second notification.
- **One session per subscriber.** A leaving/disconnected subscriber is removed
  from the room and stops receiving media; a broadcaster that comes online
  later never negotiates with a gone subscriber. Subscribers waiting for a
  stream are attached exactly once when the first media packet arrives.
- **Single exit notification.** When the broadcaster disconnects, every
  remaining subscriber receives exactly one `broadcasterExited` renegotiation.
  Repeated disconnect/timeout events cannot duplicate it.
- **Idempotent recording.** The `Recorder` adapter is wrapped by a lifecycle
  guard: `Start` runs at most once (lazily on the first packet), `Close` runs
  at most once regardless of how many sources trigger it, and after close (or
  a failed start) every packet is rejected with `ErrRecorderClosed` before it
  can touch a writer. A start failure leaves no half-initialized state.

The storage adapter behind `Recorder` is pluggable via
`wrtc.SetRecorderFactory`, which the tests use to inject startup failures and
post-close write attempts. The default adapter writes per-session `.rtp`
files under `videos/`.

## Testing

```
cd src/github.com/bic4907/webrtc
go test ./...          # functional tests (HTTP/WebSocket entry + lifecycle)
go test -race ./...    # same suite under the race detector
```

### Hub Events
Some events regarding broadcasting service. Please check out [hub.go](/src/github.com/bic4907/webrtc/web/hub.go) source code.

```Register```
A broadcaster event when a broadcaster joined to the server. The broadcaster offers to begin audio/video track and negotiate with server. When broadcaster begin to send RTC packet, the entered notification is sent once to users already connected via a websocket event. Then, clients and server re-negotiate to make new media tracks.
When the broadcaster starts to send RTC packets, the server records audio/video through the pluggable `Recorder` adapter.

```Unregister```
A broadcaster event when a broadcaster exited from the server. The server removes the session only if it is still the active one and sends each remaining subscriber a single exit renegotiation.

```Subscribe```
A subscriber event when a receiver joined to the server. The hub will find whether the broadcaster is existing and offer video/audio tracks to user via websocket. If the broadcaster not joined yet, the server do not anything and the user will be wait for the broadcaster join.
  
```Unsubscribe```
A subscriber event when a receiver exited from the server. The hub will remove user from a room's user list.
  
```Broadcast```
A broadcaster event when a broadcaster sends a RTC packet. The hub publishes this packet to the users where the broadcaster have opened.
  

## Author
- [In-chang Baek](https://github.com/bic4907)
### Special thanks
- [JooYoung Lim](https://github.com/DevRockstarZ)

## References
- [pion/webrtc](https://github.com/pion/webrtc)
- [pion/example-webrtc-applications](https://github.com/pion/example-webrtc-applications)
- [gorilla/websocket](https://github.com/gorilla/websocket)  

Those are most useful materials for you understanding webrtc sigaling paradism.  
Keep in your mind that websocket communication is just one of lots of signaling methods. 
