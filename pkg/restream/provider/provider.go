package provider

import (
	"context"
	"errors"
	"time"
)

// ErrEndOfStream is returned by a Provider when the playlist has ended (for
// example because it contains an EXT-X-ENDLIST tag) and no further segments
// will ever become available. It allows a caller to finish the session
// cleanly after the already queued segments have been written.
var ErrEndOfStream = errors.New("end of stream")

// IsEndOfStream reports whether err (or any error it wraps) signals that the
// playlist has ended and no further segments will become available.
func IsEndOfStream(err error) bool {
	return errors.Is(err, ErrEndOfStream)
}

type Segment struct {
	// SeqNo is the HLS media sequence number of the segment. It is used to
	// guarantee that each sequence number is written at most once per
	// playback session, even across variant switches.
	SeqNo     uint64
	URL       string
	KeyMethod string
	KeyURL    string
	IV        string
	Duration  float64
}

type Provider interface {
	Get(ctx context.Context, bandwidth uint32) ([]Segment, time.Duration, error)
	Info() string
}
