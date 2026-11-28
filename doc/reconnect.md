# Reconnect: the timeline and the parameter sets

A camera reconnecting to the gateway is a new RTSP session. Two things go wrong for the viewers
that stay connected across it, and this note says how each is handled and how to see it work.

## What was wrong

- **The timeline leapt.** A new session starts the camera's RTP timestamps at a fresh random value
  (RFC 3550). Passed on as they came, on the same SSRC, the browser took the frames for old ones,
  dropped them, and the last picture stayed.
- **The decoder was left without its parameter sets.** A browser is offered no
  `sprop-parameter-sets` (WebRTC carries none), so the SPS and PPS only reach it in-band. A new
  session that opened on a frame other than a key frame, or before the camera resent them, left the
  viewers' decoders unable to start: a black or a torn picture.

## What it does now

- `RtpTimeline` (one per track) maps the source's values onto a timeline of the track's own. An
  ordinary forward step - no more than 30 s - passes through untouched. A step back, a jump beyond
  30 s, or a session the client reports as reconnected starts a new offset: the track goes on from
  the last timestamp sent, by the time that passed, kept between 20 ms and 30 s. So the timestamps
  a viewer sees never go back, and no gap is ever larger than 30 s.
- `VideoForwarder` holds the video's parameter sets as one immutable snapshot, and decides per
  access unit whether the sets go before it. They are due when the unit is a key frame, a second has
  passed, the stream reconnected, or the viewer does not hold the current generation (a viewer that
  joined). `VideoDelivery` sends the sets and the frame to one viewer in one call, so a viewer is
  never sent one without the other. The sound's timeline is its own; none of this touches it.

## Reproducing it locally

The work is in `src/SharpRTSPtoWebRTC/WebRTCProxy/`:

- `RtpTimeline.cs` - the timestamps of one track.
- `VideoParameterSets.cs` - one immutable generation of the sets.
- `VideoForwarder.cs` - which sets go before which frame, and to whom.
- `ViewerSink.cs` - `IViewerSink`, and `VideoDelivery`, which sends the sets and the frame together.

The tests drive them without a camera, a browser or a socket:

```
dotnet test src/SharpRTSPtoWebRTC.Tests/SharpRTSPtoWebRTC.Tests.csproj
```

`RtpTimelineTests` covers the timestamp contract: an ordinary stream is untouched, a reconnect never
goes back, the step after one is the time that passed kept within 20 ms and 30 s, a five hour gap is
capped at 30 s, a value far back is caught even without the client's event, the clock wraps without a
jump, and a packet of the same frame keeps its timestamp.

`VideoForwarderTests` covers the sets: every key frame is preceded by the SPS and PPS, for every
viewer; they are not repeated on every frame; a viewer joining between access units - or in the
middle of one - is sent them with the next access unit that starts; a reconnect sends them to every
viewer; a set the stream updates is the one sent afterwards, never the old one; an access unit that
carries its own sets is not given the held ones twice; one viewer leaving mid-send does not stop the
others; and a reconnect and a join at the same time leave no viewer without the sets.

### Against a live camera

Point two browsers at the same camera and pull the camera's connection, then let it come back:

1. Both players keep playing across the reconnect - neither stops on its last frame.
2. A viewer that opens its page **after** the reconnect starts showing at once, on the next key
   frame, without waiting for one it missed.
3. The timestamps the browser reports only ever move forward; the gap across the reconnect is the
   outage, at most 30 s.
4. The sound carries on; it does not jump with the video's reconnect.

The server logs `The RTSP session was set up again` at the reconnect, which is the moment the
viewers' timelines and sets are carried over.
