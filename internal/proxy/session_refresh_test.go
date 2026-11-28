package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// serveRangePayload writes the requested byte range of payload, honouring the
// Content-Type and 206/200 semantics of http.ServeContent.
func serveRangePayload(w http.ResponseWriter, r *http.Request, payload []byte, ct string) {
	w.Header().Set("Content-Type", ct)
	http.ServeContent(w, r, "media.bin", time.Unix(0, 0), bytes.NewReader(payload))
}

func rangeStart(hdr string) int64 {
	s, _, _, ok := parseSingleByteRange(hdr)
	if !ok {
		return 0
	}
	return s
}

// Concurrent chunks that all hit 401/403 must coalesce into a single address
// refresh, then continue with the refreshed address and headers.
func TestSessionConcurrentPrefetchRefreshCoalesces(t *testing.T) {
	payload := make([]byte, 3*prefetchChunkSize+4096)
	_, _ = rand.Read(payload)

	var (
		refreshes atomic.Int32
		oldAuth   atomic.Int32
		mu        sync.Mutex
		oldIn     int
		maxOldIn  int
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only the refreshed address *and* the refreshed header are accepted, so
		// a half-updated address/header pair would fail here.
		if r.URL.Path == "/new.mp4" && r.Header.Get("Cookie") == "token=fresh" {
			serveRangePayload(w, r, payload, "video/mp4")
			return
		}
		if r.URL.Path == "/old.mp4" {
			mu.Lock()
			oldIn++
			if oldIn > maxOldIn {
				maxOldIn = oldIn
			}
			mu.Unlock()
			defer func() {
				mu.Lock()
				oldIn--
				mu.Unlock()
			}()
			// The first chunk still plays; later chunks are rejected at the
			// same time so several workers trip auth together.
			if rangeStart(r.Header.Get("Range")) == 0 {
				serveRangePayload(w, r, payload, "video/mp4")
				return
			}
			oldAuth.Add(1)
			time.Sleep(30 * time.Millisecond)
			http.Error(w, "expired", http.StatusForbidden)
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	p, err := Start(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	_, localURL := p.RegisterSession(SessionConfig{
		URL:      upstream.URL + "/old.mp4",
		Headers:  map[string]string{"Cookie": "token=stale"},
		Filename: "movie.mp4",
		Prefetch: true,
		Refresh: func(context.Context) (string, map[string]string, error) {
			refreshes.Add(1)
			time.Sleep(20 * time.Millisecond)
			return upstream.URL + "/new.mp4", map[string]string{"Cookie": "token=fresh"}, nil
		},
	})

	resp, err := http.Get(localURL)
	if err != nil {
		t.Fatal(err)
	}
	got, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		t.Fatalf("stream failed: %v (got %d bytes)", readErr, len(got))
	}
	if resp.StatusCode != http.StatusOK || !bytes.Equal(got, payload) {
		t.Fatalf("prefetch mismatch: status=%d len=%d want=%d", resp.StatusCode, len(got), len(payload))
	}
	if n := refreshes.Load(); n != 1 {
		t.Fatalf("concurrent prefetch triggered %d refreshes, want exactly 1", n)
	}
	if oldAuth.Load() < 2 {
		t.Fatalf("test did not exercise concurrent auth failures, old 403s=%d", oldAuth.Load())
	}
	if maxOldIn < 2 {
		t.Fatalf("auth failures were not concurrent, max in-flight old requests=%d", maxOldIn)
	}
}

// A session whose refreshed address is still rejected must fail the request
// explicitly (not silently keep using stale bytes), and a later retry may
// refresh again and succeed.
func TestSessionRefreshFailureFailsExplicitlyAndRetries(t *testing.T) {
	payload := make([]byte, 2*prefetchChunkSize+777)
	_, _ = rand.Read(payload)

	var refreshFails atomic.Bool
	refreshFails.Store(true)
	var refreshes atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/media.mp4" && r.Header.Get("Cookie") == "token=fresh" {
			serveRangePayload(w, r, payload, "video/mp4")
			return
		}
		http.Error(w, "expired", http.StatusForbidden)
	}))
	defer upstream.Close()

	p, err := Start(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	oldCooldown := refreshCooldown
	refreshCooldown = 50 * time.Millisecond
	defer func() { refreshCooldown = oldCooldown }()

	_, localURL := p.RegisterSession(SessionConfig{
		URL:      upstream.URL + "/stale.mp4",
		Headers:  map[string]string{"Cookie": "token=stale"},
		Filename: "movie.mp4",
		Prefetch: true,
		Refresh: func(context.Context) (string, map[string]string, error) {
			refreshes.Add(1)
			if refreshFails.Load() {
				return "", nil, errors.New("refresh token rejected")
			}
			return upstream.URL + "/media.mp4", map[string]string{"Cookie": "token=fresh"}, nil
		},
	})

	resp, err := http.Get(localURL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("auth failure with failed refresh returned %d, want explicit 403 (body=%q)", resp.StatusCode, body)
	}
	if n := refreshes.Load(); n != 1 {
		t.Fatalf("failed refresh attempted %d times for one request, want 1", n)
	}

	// Upstream keeps rejecting during the cooldown: no refresh storm.
	resp, err = http.Get(localURL)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if refreshes.Load() != 1 {
		t.Fatalf("cooldown did not suppress repeated refresh, refreshes=%d", refreshes.Load())
	}

	// A user-initiated retry after the cooldown refreshes again and succeeds.
	time.Sleep(80 * time.Millisecond)
	refreshFails.Store(false)
	resp, err = http.Get(localURL)
	if err != nil {
		t.Fatal(err)
	}
	got, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(got, payload) {
		t.Fatalf("retry after refresh failed: status=%d err=%v len=%d", resp.StatusCode, readErr, len(got))
	}
	if refreshes.Load() != 2 {
		t.Fatalf("retry did not refresh, refreshes=%d", refreshes.Load())
	}
}

// Removing a session must stop in-flight prefetch upstream reads promptly, and
// must never hand already-fetched chunks to the invalidated playback.
func TestSessionRemovalCancelsPrefetchAndInvalidatesURL(t *testing.T) {
	payload := make([]byte, 4*prefetchChunkSize)
	_, _ = rand.Read(payload)

	var (
		upstreamReqs atomic.Int32
		canceled     atomic.Int32
		blocked      = make(chan struct{})
		blockedOnce  sync.Once
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamReqs.Add(1)
		if rangeStart(r.Header.Get("Range")) >= prefetchChunkSize {
			blockedOnce.Do(func() { close(blocked) })
			select {
			case <-r.Context().Done():
				canceled.Add(1)
			case <-time.After(5 * time.Second):
			}
			return
		}
		serveRangePayload(w, r, payload, "video/mp4")
	}))
	defer upstream.Close()

	p, err := Start(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	id, localURL := p.RegisterSession(SessionConfig{
		URL:      upstream.URL + "/movie.mp4",
		Filename: "movie.mp4",
		Prefetch: true,
	})

	resp, err := http.Get(localURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	// Consume the first committed chunk, then let the workers block upstream.
	first := make([]byte, prefetchChunkSize)
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("reading first chunk: %v", err)
	}
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("prefetch workers never reached upstream")
	}

	p.RemoveSession(id)

	done := make(chan struct{})
	var got []byte
	var readErr error
	go func() {
		defer close(done)
		got, readErr = io.ReadAll(resp.Body)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight prefetch did not stop after session removal")
	}
	if readErr == nil && len(got) != 0 {
		t.Fatalf("removed session still delivered %d buffered bytes to the player", len(got))
	}
	time.Sleep(300 * time.Millisecond)
	if canceled.Load() == 0 {
		t.Fatal("upstream prefetch requests were not canceled after session removal")
	}

	// Removed session: 404 and no new upstream connection.
	before := upstreamReqs.Load()
	for _, u := range []string{localURL, p.Base() + "/s/" + id + "/sub?url=" + upstream.URL + "%2Fseg.ts"} {
		r, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("removed session URL %s returned %d, want 404", u, r.StatusCode)
		}
	}
	if after := upstreamReqs.Load(); after != before {
		t.Fatalf("removed session re-established %d upstream request(s)", after-before)
	}
}

// A chunk that comes back short must fail the whole range response instead of
// returning a hole that still looks successful.
func TestSessionPrefetchShortChunkFails(t *testing.T) {
	payload := make([]byte, 3*prefetchChunkSize)
	_, _ = rand.Read(payload)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, end, _, _ := parseSingleByteRange(r.Header.Get("Range"))
		if start == prefetchChunkSize && end == 2*prefetchChunkSize-1 {
			// Claim the full span but deliver half, then close.
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end, 10)+"/"+strconv.FormatInt(int64(len(payload)), 10))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[start : start+prefetchChunkSize/2])
			return
		}
		serveRangePayload(w, r, payload, "video/mp4")
	}))
	defer upstream.Close()

	p, err := Start(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	_, localURL := p.RegisterSession(SessionConfig{
		URL:      upstream.URL + "/movie.mp4",
		Filename: "movie.mp4",
		Prefetch: true,
	})

	resp, err := http.Get(localURL)
	if err != nil {
		t.Fatal(err)
	}
	got, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr == nil {
		t.Fatalf("short chunk produced a successful %d-byte response, want a failed stream", len(got))
	}
	if len(got) >= len(payload) {
		t.Fatalf("received the full payload despite a short chunk: %d", len(got))
	}
}

// A successful refresh must drop the session's cached playlists so no request
// keeps being served old segment addresses.
func TestSessionRefreshInvalidatesPlaylistCache(t *testing.T) {
	var oldPlaylistServed atomic.Bool
	oldPlaylistServed.Store(true)
	var subHits atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/main.m3u8":
			if r.Header.Get("Cookie") != "token=fresh" {
				http.Error(w, "expired", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-ENDLIST\n#EXTINF:4,\nfresh.ts\n")
		case "/cached.m3u8":
			subHits.Add(1)
			if !oldPlaylistServed.Load() {
				http.Error(w, "gone", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-ENDLIST\n#EXTINF:4,\nold.ts\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	p, err := Start(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	id, localURL := p.RegisterSession(SessionConfig{
		URL:      upstream.URL + "/main.m3u8",
		Headers:  map[string]string{"Cookie": "token=stale"},
		Filename: "main.m3u8",
		Refresh: func(context.Context) (string, map[string]string, error) {
			oldPlaylistServed.Store(false)
			return upstream.URL + "/main.m3u8", map[string]string{"Cookie": "token=fresh"}, nil
		},
	})
	subURL := p.Base() + "/s/" + id + "/sub?url=" + upstream.URL + "%2Fcached.m3u8"

	get := func(u string) (int, string) {
		resp, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	if code, body := get(subURL); code != http.StatusOK || !strings.Contains(body, "old.ts") {
		t.Fatalf("expected initial cached sub playlist, got %d %q", code, body)
	}
	if n := subHits.Load(); n != 1 {
		t.Fatalf("sub playlist hits=%d, want 1", n)
	}

	// Main request trips auth and refreshes the session.
	if code, body := get(localURL); code != http.StatusOK || !strings.Contains(body, "fresh.ts") {
		t.Fatalf("refresh did not serve the fresh playlist: %d %q", code, body)
	}

	// The pre-refresh cached copy must be gone: this sub request must reach
	// upstream and fail rather than replay the old playlist.
	if code, body := get(subURL); code == http.StatusOK || strings.Contains(body, "old.ts") {
		t.Fatalf("stale playlist cache survived refresh: %d %q", code, body)
	}
	if n := subHits.Load(); n != 2 {
		t.Fatalf("cache was not invalidated: sub playlist hits=%d, want 2", n)
	}
}

// Non-regression: HLS rewriting and header injection still work through the
// session route.
func TestSessionHLSRewriteAndHeadersStillApply(t *testing.T) {
	var gotRef, gotCookie string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRef, gotCookie = r.Header.Get("Referer"), r.Header.Get("Cookie")
		switch r.URL.Path {
		case "/live.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n#EXTINF:4,\nseg.ts\n")
		default:
			_, _ = io.WriteString(w, "payload")
		}
	}))
	defer upstream.Close()

	p, err := Start(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	id, localURL := p.RegisterSession(SessionConfig{
		URL:      upstream.URL + "/live.m3u8",
		Headers:  map[string]string{"Referer": "https://pan.example.com/", "Cookie": "c=1"},
		Filename: "live.m3u8",
		Prefetch: true,
	})
	resp, err := http.Get(localURL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if gotRef != "https://pan.example.com/" || gotCookie != "c=1" {
		t.Fatalf("headers not injected: referer=%q cookie=%q", gotRef, gotCookie)
	}
	text := string(body)
	if strings.Contains(text, "\nseg.ts") || strings.Contains(text, `URI="key.bin"`) {
		t.Fatalf("playlist not rewritten:\n%s", text)
	}
	if !strings.Contains(text, "/s/"+id+"/sub?url=") {
		t.Fatalf("segments did not stay on the session route:\n%s", text)
	}
}
