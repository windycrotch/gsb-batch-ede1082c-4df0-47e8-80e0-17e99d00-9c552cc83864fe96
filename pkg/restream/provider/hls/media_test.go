package hls

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/shaunschembri/restreamer/pkg/restream/provider"
	"github.com/shaunschembri/restreamer/pkg/restream/request"
)

// playlistServer serves mutable playlist bodies keyed by path. Updating the
// body between Get calls simulates a live playlist sliding forward.
type playlistServer struct {
	mu    sync.Mutex
	body  map[string]string
	calls map[string]int
}

func newPlaylistServer() *playlistServer {
	return &playlistServer{
		body:  make(map[string]string),
		calls: make(map[string]int),
	}
}

func (s *playlistServer) set(path, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.body[path] = body
}

func (s *playlistServer) callCount(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[path]
}

func (s *playlistServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	body, ok := s.body[r.URL.Path]
	s.calls[r.URL.Path]++
	s.mu.Unlock()

	if !ok {
		http.NotFound(w, r)
		return
	}

	_, _ = w.Write([]byte(body))
}

type testServer struct {
	ps  *playlistServer
	srv *httptest.Server
}

func newTestServer(t *testing.T) *testServer {
	t.Helper()

	ps := newPlaylistServer()
	srv := httptest.NewServer(ps)
	t.Cleanup(srv.Close)

	return &testServer{ps: ps, srv: srv}
}

func (h *testServer) set(path, body string) { h.ps.set(path, body) }
func (h *testServer) URL() string           { return h.srv.URL }
func (h *testServer) callCount(p string) int {
	return h.ps.callCount(p)
}

func TestMediaSequenceBaselineResetsOnVariantSwitch(t *testing.T) {
	srv := newTestServer(t)

	// Variant A has media sequence 100..102.
	srv.set("/a.m3u8", mediaPlaylist(100, "a", 100, 101, 102))
	// Variant B has a much lower media sequence baseline.
	srv.set("/b.m3u8", mediaPlaylist(10, "b", 10, 11, 12))

	media := NewMedia(request.New("test")).WithPlaylistURL(srv.URL() + "/a.m3u8")

	first, _, err := media.Get(context.Background(), 0)
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	if got := seqs(first); !equalSeqs(got, []uint64{100, 101, 102}) {
		t.Fatalf("variant A first call seqs = %v, want [100 101 102]", got)
	}

	// Nothing new on an immediate poll of the same playlist.
	second, _, err := media.Get(context.Background(), 0)
	if err != nil {
		t.Fatalf("second Get: %v", err)
	}
	if len(second) != 0 {
		t.Fatalf("expected no new segments, got %v", seqs(second))
	}

	// Switch variant: baseline must restart so none of B's segments are lost.
	media.Reset(srv.URL() + "/b.m3u8")

	third, _, err := media.Get(context.Background(), 0)
	if err != nil {
		t.Fatalf("third Get: %v", err)
	}
	if got := seqs(third); !equalSeqs(got, []uint64{10, 11, 12}) {
		t.Fatalf("variant B first call seqs = %v, want [10 11 12]", got)
	}
}

func TestMediaInheritsKeyAcrossSegmentsAndResolvesURL(t *testing.T) {
	srv := newTestServer(t)

	body := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:0\n" +
		"#EXT-X-KEY:METHOD=AES-128,URI=\"k/one.key\",IV=0x0102030405060708090a0b0c0d0e0f\n" +
		"#EXTINF:4,\nseg0.ts\n" +
		"#EXTINF:4,\nseg1.ts\n" +
		"#EXT-X-KEY:METHOD=NONE\n" +
		"#EXTINF:4,\nseg2.ts\n"
	srv.set("/media.m3u8", body)

	media := NewMedia(request.New("test")).WithPlaylistURL(srv.URL() + "/media.m3u8")

	segments, _, err := media.Get(context.Background(), 0)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	if len(segments) != 3 {
		t.Fatalf("expected 3 segments, got %d", len(segments))
	}

	for i := 0; i < 2; i++ {
		if segments[i].KeyMethod != "AES-128" {
			t.Fatalf("segment %d KeyMethod = %q, want AES-128 (key must be inherited)", i, segments[i].KeyMethod)
		}
		if want := srv.URL() + "/k/one.key"; segments[i].KeyURL != want {
			t.Fatalf("segment %d KeyURL = %q, want %q", i, segments[i].KeyURL, want)
		}
		if segments[i].IV != "0x0102030405060708090a0b0c0d0e0f" {
			t.Fatalf("segment %d IV = %q, want the declared IV", i, segments[i].IV)
		}
	}

	if segments[2].KeyMethod != "NONE" {
		t.Fatalf("segment 2 KeyMethod = %q, want NONE after METHOD=NONE", segments[2].KeyMethod)
	}
}

func TestMediaUsesImplicitIVFromSequenceNumber(t *testing.T) {
	srv := newTestServer(t)

	body := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:5\n" +
		"#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n" +
		"#EXTINF:4,\nseg5.ts\n"
	srv.set("/media.m3u8", body)

	media := NewMedia(request.New("test")).WithPlaylistURL(srv.URL() + "/media.m3u8")

	segments, _, err := media.Get(context.Background(), 0)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	if len(segments) != 1 {
		t.Fatalf("expected 1 segment, got %d", len(segments))
	}

	if want := "0x00000000000000000000000000000005"; segments[0].IV != want {
		t.Fatalf("IV = %q, want implicit sequence-number IV %q", segments[0].IV, want)
	}
}

func TestMediaEndsAfterEndlist(t *testing.T) {
	srv := newTestServer(t)

	srv.set("/media.m3u8", "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:0\n"+
		"#EXTINF:4,\nseg0.ts\n#EXT-X-ENDLIST\n")

	media := NewMedia(request.New("test")).WithPlaylistURL(srv.URL() + "/media.m3u8")

	segments, delay, err := media.Get(context.Background(), 0)
	if err != nil {
		t.Fatalf("first Get: %v", err)
	}
	if len(segments) != 1 {
		t.Fatalf("expected 1 segment, got %d", len(segments))
	}
	if delay <= 0 {
		t.Fatalf("expected a positive reload delay, got %v", delay)
	}

	_, _, err = media.Get(context.Background(), 0)
	if !errors.Is(err, provider.ErrEndOfStream) {
		t.Fatalf("second Get error = %v, want ErrEndOfStream", err)
	}
}

// mediaPlaylist builds a simple live media playlist with the given sequence
// base and segment sequence numbers.
func mediaPlaylist(base uint64, prefix string, seqs ...uint64) string {
	var b strings.Builder

	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n")
	fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", base)
	for _, seq := range seqs {
		fmt.Fprintf(&b, "#EXTINF:4,\n%s-%d.ts\n", prefix, seq)
	}

	return b.String()
}

func seqs(segments []provider.Segment) []uint64 {
	out := make([]uint64, len(segments))
	for i, s := range segments {
		out[i] = s.SeqNo
	}

	return out
}

func equalSeqs(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}

	return true
}
