package hls

import (
	"context"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/grafov/m3u8"

	"github.com/shaunschembri/restreamer/pkg/restream/provider"
	"github.com/shaunschembri/restreamer/pkg/restream/request"
)

const mbDivider = 1048576

// minReloadInterval protects against playlists that omit or set a zero
// EXT-X-TARGETDURATION, which would otherwise cause a busy reload loop.
const minReloadInterval = 100 * time.Millisecond

type Media struct {
	request     request.Request
	playlistURL string

	// lastSeq is the highest media sequence number emitted for the current
	// playlist. It is valid only when hasLastSeq is true; a variant switch
	// clears it so the media sequence baseline restarts for the new variant.
	lastSeq    uint64
	hasLastSeq bool

	// activeKey carries the EXT-X-KEY that applies to the segments following
	// it. Per the HLS specification a key applies until the next EXT-X-KEY
	// tag, so it must be inherited across segments that do not repeat it.
	activeKey *m3u8.Key

	// ended is set once the playlist carries EXT-X-ENDLIST and its final
	// window has been emitted.
	ended bool
}

func NewMedia(request request.Request) *Media {
	return &Media{
		request: request,
	}
}

func (m Media) WithPlaylistURL(playlistURL string) *Media {
	m.playlistURL = playlistURL
	return &m
}

// Reset switches the media playlist to playlistURL and clears all per-playlist
// state. It must be used when the master playlist selects a different variant:
// the new variant has its own EXT-X-MEDIA-SEQUENCE baseline, so any previous
// high-water mark would otherwise either suppress the first segments of the
// new variant or replay segments that were already written.
func (m *Media) Reset(playlistURL string) {
	m.playlistURL = playlistURL
	m.lastSeq = 0
	m.hasLastSeq = false
	m.activeKey = nil
	m.ended = false
}

func (m Media) Info() string {
	return "Media"
}

func (m *Media) Get(ctx context.Context, bandwidth uint32) ([]provider.Segment, time.Duration, error) {
	if m.ended {
		return nil, 0, provider.ErrEndOfStream
	}

	playlist, err := GetPlaylist(ctx, m.request, m.playlistURL)
	if err != nil {
		return nil, 0, err
	}

	mediaPlaylist, ok := playlist.playlist.(*m3u8.MediaPlaylist)
	if !ok {
		return nil, 0, fmt.Errorf("cannot assert to a media playlist from url %s", m.playlistURL)
	}

	// A key declared in the playlist header applies to the first segment and
	// to every following segment until another EXT-X-KEY overrides it.
	if m.activeKey == nil && mediaPlaylist.Key != nil {
		m.activeKey = mediaPlaylist.Key
	}

	newSegmentsFound := false
	segments := make([]provider.Segment, 0)

	for _, mediaSegment := range mediaPlaylist.Segments {
		if mediaSegment == nil {
			continue
		}

		if mediaSegment.Key != nil {
			m.activeKey = mediaSegment.Key
		}

		if m.hasLastSeq && mediaSegment.SeqId <= m.lastSeq {
			continue
		}

		key := m.activeKey
		if key != nil && key.Method == "NONE" {
			key = nil
		}

		url, err := m.request.ResolveReference(mediaSegment.URI, playlist.referenceURL)
		if err != nil {
			return nil, 0, fmt.Errorf("cannot resolve reference URL: %w", err)
		}

		segment := provider.Segment{
			SeqNo:     mediaSegment.SeqId,
			URL:       url.String(),
			KeyMethod: "NONE",
			Duration:  mediaSegment.Duration,
		}

		if key != nil {
			segment.KeyMethod = key.Method
			segment.KeyURL = key.URI
			segment.IV = key.IV

			if segment.KeyURL != "" {
				keyURL, err := m.request.ResolveReference(key.URI, playlist.referenceURL)
				if err != nil {
					return nil, 0, fmt.Errorf("cannot resolve key URL: %w", err)
				}

				segment.KeyURL = keyURL.String()
			}

			// When the IV is omitted the segment's media sequence number is
			// used as the IV (HLS specification, section 5.2).
			if segment.IV == "" {
				segment.IV = "0x" + hex.EncodeToString(seqNoIV(mediaSegment.SeqId))
			}
		}

		segments = append(segments, segment)

		m.lastSeq = mediaSegment.SeqId
		m.hasLastSeq = true
		newSegmentsFound = true
	}

	// Reload playlist according to https://tools.ietf.org/html/draft-pantos-http-live-streaming-19#section-6.3.4
	reloadPlaylistAfter := time.Duration(mediaPlaylist.TargetDuration * float64(time.Second))
	if mediaPlaylist.Closed {
		// The playlist is final; poll again quickly so the session can end
		// instead of waiting a full target duration for content that never
		// arrives.
		reloadPlaylistAfter = minReloadInterval
	} else if !newSegmentsFound {
		reloadPlaylistAfter /= 2
	}
	if reloadPlaylistAfter < minReloadInterval {
		reloadPlaylistAfter = minReloadInterval
	}

	if mediaPlaylist.Closed {
		m.ended = true

		if !newSegmentsFound {
			return nil, 0, provider.ErrEndOfStream
		}
	}

	return segments, reloadPlaylistAfter, nil
}

// seqNoIV returns the 16 byte big-endian representation of seqNo, as used for
// the implicit AES-128 IV.
func seqNoIV(seqNo uint64) []byte {
	iv := make([]byte, 16)
	for i := 15; i >= 0; i-- {
		iv[i] = byte(seqNo)
		seqNo >>= 8
	}

	return iv
}
