# 🍓 BerryMSE

Simple low-latency live video streaming from a Raspberry Pi&trade; via the [Media Source Extensions API](//developer.mozilla.org/en-US/docs/Web/API/Media_Source_Extensions_API).

Note: As of March 2020, Safari on iOS devices still does not support this API (excluding iOS 13 on iPad devices, which do support the API).

## Overview

H.264 Network Abstraction Layer (NAL) units are read from `/dev/video0`, a
Video4Linux2 compatible camera interface. Each unit corresponds to one frame.
Frames are packaged into MPEG-4 ISO BMFF (ISO/IEC 14496-12) compliant
fragments and sent via a websocket to the browser client. The client appends
each received buffer to the media source for playback.

## Quickstart

This demo requires a Raspberry Pi with Camera Module (USB Video Class devices
not currently supported). As it uses the Video4Linux2 interface to access the
camera, the Broadcom v4l2 driver must be installed and the camera must be
enabled in `/boot/config.txt`.

To fetch dependencies:

    GOOS=linux go get -v ./...
    go get github.com/markbates/pkger/cmd/pkger

To build:

    make

To run, copy the appropriate `berrymse` executable to the Raspberry Pi and run:

	./berrymse -l <raspberry pi ip address>:2020

For example:

    ./berrymse -l 192.168.2.1:2020

The Raspberry Pi Zero uses the `armv6l/berrymse` executable. Other models use
the `armv7l/berrymse` executable.

The webpage will show a live video stream with approximately 200ms of latency.
The browser will buffer frames, providing a lookback window.

## Local development and testing

The camera (`/dev/video0`) is Linux-only, but the rest of the server runs
anywhere. On non-Linux hosts a synthetic H.264 NAL source stands in for the
camera, emitting an IDR keyframe roughly once a second and non-IDR slices in
between. This lets the complete websocket server and page run on a laptop:

    go build -o berrymse .
    ./berrymse -l localhost:2020

Then open <http://localhost:2020/>. The same `-l host:port` flag is used on
the device and locally.

The test suite is fully local and runs with the race detector enabled:

    make test
    # or: go test -race ./...

It covers the streaming guarantees:

- **Keyframe gate** — a new viewer receives no media fragment until an IDR
  keyframe arrives; frames that depend on an unseen keyframe are never sent.
- **Monotonic ordering** — within each session the MP4 fragment sequence
  number (`mfhd`) and base media decode time (`tfdt`) strictly increase, with
  no repeats or regressions.
- **Fresh reconnects** — reconnecting starts a brand-new playback session:
  the sequence restarts at 1, keyframe state is not inherited, and frames
  from the old connection can never reach the new one.
- **Safe disconnect** — disconnecting stops writes and releases the
  connection exactly once; removing the same viewer repeatedly, or removing
  an unknown viewer, never panics or double-closes.
- **Viewer isolation** — concurrent registrations, disconnects and
  reconnects keep each viewer's fragment timeline independent; a slow
  viewer that falls behind is dropped without affecting anyone else.

## Concurrency model

All viewer state is owned by a single hub goroutine. Registrations,
disconnects and incoming frames are funneled through one FIFO operation
channel, so operations take effect in submission order and cannot interleave.
Only the hub goroutine closes a viewer's fragment channel; the websocket
layer merely requests unregistration and closes its own socket, which
eliminates send-on-closed-channel and close-of-closed-channel races.

