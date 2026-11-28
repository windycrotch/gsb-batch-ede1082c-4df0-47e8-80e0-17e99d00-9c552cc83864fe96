package restream

import (
	"context"
	"io"
	"sync/atomic"
	"time"

	"github.com/shaunschembri/restreamer/pkg/restream/provider"
)

const (
	defaultUserAgent      = "restreamer"
	defaultBandwidth      = 10485760
	defaultReadBufferSize = 1048576
	defaultMaxRetries     = 5
	defaultRetryDelay     = time.Second
	mbDivider             = 1048576

	// segmentQueueSize bounds the in-memory queue between the playlist poller
	// and the segment writer. It is deliberately small enough that a slow
	// writer back-pressures the poller instead of buffering an unbounded
	// amount of media in memory.
	segmentQueueSize = 32
)

// RetryPolicy controls how many times a single HTTP request (playlist, key or
// segment) is retried before the playback session is terminated.
type RetryPolicy struct {
	// MaxRetries is the number of retries performed after the initial
	// attempt. Zero disables retries.
	MaxRetries int
	// Delay is the wait between attempts.
	Delay time.Duration
}

// Restream converts an HLS playlist into a single byte stream written to
// Writer. A Restream value is intended to be used for a single playback
// session and is not safe for concurrent use by multiple Start calls.
type Restream struct {
	UserAgent       string
	MaxBandwidth    uint32
	Writer          io.Writer
	SegmentProvider provider.Provider
	ReadBufferSize  int
	Retry           *RetryPolicy

	streamedBytes    int64
	currentBandwidth uint32
	decrypter        decrypter
	decrypterName    atomic.Value
	written          *seqSet
	retryPolicy      RetryPolicy
}

func (r *Restream) init(ctx context.Context, playlistURL string) error {
	if r.MaxBandwidth == 0 {
		r.MaxBandwidth = defaultBandwidth
	}
	r.setCurrentBandwidth(r.MaxBandwidth)

	if r.ReadBufferSize == 0 {
		r.ReadBufferSize = defaultReadBufferSize
	}

	if r.UserAgent == "" {
		r.UserAgent = defaultUserAgent
	}

	if r.Retry != nil {
		r.retryPolicy = *r.Retry
	} else {
		r.retryPolicy = RetryPolicy{MaxRetries: defaultMaxRetries, Delay: defaultRetryDelay}
	}
	if r.retryPolicy.MaxRetries < 0 {
		r.retryPolicy.MaxRetries = 0
	}
	if r.retryPolicy.Delay < 0 {
		r.retryPolicy.Delay = 0
	}

	if r.written == nil {
		r.written = newSeqSet()
	}

	if r.SegmentProvider == nil {
		segmentProvider, err := r.detectStream(ctx, playlistURL)
		if err != nil {
			return err
		}

		r.SegmentProvider = segmentProvider
	}

	return nil
}

func (r *Restream) setCurrentBandwidth(bandwidth uint32) {
	atomic.StoreUint32(&r.currentBandwidth, bandwidth)
}

func (r *Restream) getCurrentBandwidth() uint32 {
	return atomic.LoadUint32(&r.currentBandwidth)
}

// seqSet remembers which media sequence numbers have already been written
// during the current playback session. Using a set (instead of only a
// high-water mark) guarantees that a sequence number is written at most once
// even when the provider switches variants and re-sends a window that
// overlaps with segments already written.
type seqSet struct {
	seen map[uint64]struct{}
}

func newSeqSet() *seqSet {
	return &seqSet{seen: make(map[uint64]struct{})}
}

// markSeen records seqNo and reports whether it was not seen before. It
// returns true exactly once per sequence number so the caller can write each
// media sequence number at most once.
func (s *seqSet) markSeen(seqNo uint64) bool {
	if _, ok := s.seen[seqNo]; ok {
		return false
	}

	s.seen[seqNo] = struct{}{}

	return true
}
