package restream

import (
	"context"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	"github.com/grafov/m3u8"

	"github.com/shaunschembri/restreamer/pkg/restream/provider"
	"github.com/shaunschembri/restreamer/pkg/restream/provider/hls"
	"github.com/shaunschembri/restreamer/pkg/restream/request"
)

// Start converts the HLS stream referenced by playlistURL into a single byte
// stream written to r.Writer.
//
// The session ends and Start returns when:
//   - the caller's context is cancelled (client disconnect, download duration
//     elapsed, ...), in which case nil is returned;
//   - the playlist ends (EXT-X-ENDLIST), in which case the already queued
//     segments are still written before nil is returned;
//   - a segment, key or playlist request exhausts its retry budget or an
//     unsupported key method is encountered, in which case the error is
//     returned and no further bytes are appended to the output.
//
// In every case the background segment writer is stopped and joined before
// Start returns, so no goroutine keeps writing after the session is over.
func (r *Restream) Start(ctx context.Context, playlistURL string) error {
	if err := r.init(ctx, playlistURL); err != nil {
		return err
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	segments := make(chan provider.Segment, segmentQueueSize)
	writeErr := make(chan error, 1)
	writerDone := make(chan struct{})

	go r.getSegments(runCtx, segments, writeErr, writerDone, cancel)

	pollErr := r.poll(runCtx, segments, writeErr)

	// A writer failure cancels runCtx so an in-flight playlist request aborts
	// immediately; recover that error as the session failure. When the
	// *caller's* context is already done this is a graceful stop, so a writer
	// error caused by the cancellation must not be reported as a failure.
	if pollErr == nil && ctx.Err() == nil {
		select {
		case err := <-writeErr:
			pollErr = err
		default:
		}
	}
	if pollErr != nil {
		// Failure: stop immediately rather than appending queued bytes.
		cancel()
		close(segments)
		<-writerDone
		return pollErr
	}

	// Graceful stop: drain whatever is already queued. When the caller's
	// context is still live (end of playlist) the writer keeps its usable
	// context so the queued segments are written; when the caller cancelled,
	// the inherited cancellation already stops the writer from adding bytes.
	close(segments)
	<-writerDone

	return nil
}

// poll feeds the writer with newly discovered segments. It returns nil when the
// stream ended gracefully and a non-nil error when the session must fail.
func (r *Restream) poll(ctx context.Context, segments chan<- provider.Segment, writeErr <-chan error) error {
	for {
		segmentsFound, sleepTime, err := r.SegmentProvider.Get(ctx, r.getCurrentBandwidth())
		if err != nil {
			if ctx.Err() != nil {
				r.displayStats()
				return nil
			}

			if isEndOfStream(err) {
				r.displayStats()
				return nil
			}

			return fmt.Errorf("failed to get new segments: %w", err)
		}

		for _, segment := range segmentsFound {
			// Each media sequence number is written at most once per session,
			// even when a variant switch replays an overlapping window.
			if !r.written.markSeen(segment.SeqNo) {
				continue
			}

			select {
			case segments <- segment:
			case <-ctx.Done():
				r.displayStats()
				return nil
			case err := <-writeErr:
				return err
			}
		}

		select {
		case <-ctx.Done():
			r.displayStats()
			return nil
		case err := <-writeErr:
			return err
		case <-time.After(sleepTime):
			r.displayStats()
		}
	}
}

func (r *Restream) displayStats() {
	statsString := fmt.Sprintf("Streamed: %5.1fMB | Calculated Bandwidth: %4.1fMb/s",
		float64(atomic.LoadInt64(&r.streamedBytes))/mbDivider,
		float64(r.getCurrentBandwidth())/mbDivider)

	if name, ok := r.decrypterName.Load().(string); ok && name != "" {
		statsString += fmt.Sprintf(" | Decrypter %s", name)
	}

	log.Printf("%s | Playlist Type: %s", statsString, r.SegmentProvider.Info())
}

func (r *Restream) detectStream(ctx context.Context, playlistURL string) (provider.Provider, error) {
	req := r.newRequest()
	playlist, err := hls.GetPlaylist(ctx, req, playlistURL)
	if err != nil {
		return nil, fmt.Errorf("cannot get playlist: %w", err)
	}

	switch playlist.Type() {
	case m3u8.MEDIA:
		return hls.NewMedia(req).WithPlaylistURL(playlistURL), nil
	case m3u8.MASTER:
		return hls.NewMaster(req, r.MaxBandwidth).WithPlaylist(playlist), nil
	default:
		return nil, fmt.Errorf("invalid playlist list type found at %s", playlistURL)
	}
}

// newRequest builds a request client that uses the session's retry policy.
func (r *Restream) newRequest() request.Request {
	return request.New(r.UserAgent).WithRetryPolicy(r.retryPolicy.MaxRetries, r.retryPolicy.Delay)
}

func isEndOfStream(err error) bool {
	return provider.IsEndOfStream(err)
}
