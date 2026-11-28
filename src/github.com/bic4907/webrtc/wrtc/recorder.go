package wrtc

import (
	"errors"

	"github.com/pion/rtp"
)

// ErrRecorderClosed is returned when media is pushed after the recorder has
// been closed. A closed recorder must never accept new packets.
var ErrRecorderClosed = errors.New("recorder already closed")

// Recorder is the storage adapter for one broadcaster session.
//
// Implementations must be safe for concurrent use. Every method is invoked
// from the media forwarding goroutines (one per track) while Close can be
// triggered concurrently by timeout handling, connection teardown or a
// duplicate-push replacement.
type Recorder interface {
	// Start opens the underlying storage. It is called lazily once the
	// first media packet arrives. Returning an error leaves the recorder in
	// a clean, unusable state: later pushes are rejected and Close is a
	// no-op.
	Start() error

	// PushOpus stores an Opus RTP packet. It returns ErrRecorderClosed when
	// the recorder has already been closed (or never started successfully).
	PushOpus(packet *rtp.Packet) error

	// PushVP8 stores a VP8 RTP packet. It returns ErrRecorderClosed when
	// the recorder has already been closed (or never started successfully).
	PushVP8(packet *rtp.Packet) error

	// Close finalizes the recording. It is idempotent: only the first call
	// closes the underlying storage, every later call returns the same
	// result without side effects.
	Close() error

	// Closed reports whether the recorder is closed.
	Closed() bool
}

// RecorderFactory builds a Recorder for one broadcaster session. Tests swap
// the global factory to inject startup failures and post-close writes.
type RecorderFactory func(broadcaster *Broadcaster) Recorder
