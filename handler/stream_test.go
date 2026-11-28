package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/guohuiyuan/go-music-api/service"
	"github.com/guohuiyuan/music-lib/model"
)

// streamTestEngine mounts the stream handler on a minimal engine, mirroring
// searchTestEngine without importing the router package.
func streamTestEngine() *gin.Engine {
	engine := gin.New()
	engine.GET("/api/v1/music/stream", StreamMusic)
	return engine
}

// blockingReader blocks its Read until released, simulating an upstream body
// that keeps the proxy copy in flight.
type blockingReader struct {
	release chan struct{}
	closed  int32
}

func newBlockingReader() *blockingReader {
	return &blockingReader{release: make(chan struct{})}
}

func (b *blockingReader) Read(p []byte) (int, error) {
	<-b.release
	return 0, io.EOF
}

func (b *blockingReader) Close() error {
	if atomic.CompareAndSwapInt32(&b.closed, 0, 1) {
		close(b.release)
	}
	return nil
}

// TestCopyStreamWithContextReturnsOnCancellation is the deterministic core of
// the disconnect handling: the pump must stop waiting on the upstream body as
// soon as the request context is cancelled, so the handler can return and its
// deferred body close can release the upstream connection.
func TestCopyStreamWithContextReturnsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	reader := newBlockingReader()
	done := make(chan struct{})

	go func() {
		copyStreamWithContext(ctx, io.Discard, reader)
		close(done)
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("copyStreamWithContext did not return after context cancellation")
	}
}

// TestCopyStreamWithContextDrainsFiniteReader verifies the normal path still
// copies the entire payload when the context stays alive.
func TestCopyStreamWithContextDrainsFiniteReader(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 4096)
	var sink bytes.Buffer
	copyStreamWithContext(context.Background(), &sink, bytes.NewReader(payload))
	if sink.Len() != len(payload) {
		t.Fatalf("copied %d bytes, want %d", sink.Len(), len(payload))
	}
}

// TestStreamMusicHappyPathProxiesUpstream verifies a resolved URL is proxied
// end to end and the resolved quality tier is surfaced as a response header.
func TestStreamMusicHappyPathProxiesUpstream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = io.WriteString(w, "AUDIO-BYTES")
	}))
	defer upstream.Close()

	restore := service.ResolveDownloadURLFuncForTest(
		func(source string, song *model.Song, quality string) (service.ResolvedAudioQuality, error) {
			if quality != "high" {
				t.Fatalf("quality = %q, want high", quality)
			}
			return service.ResolvedAudioQuality{URL: upstream.URL, Quality: "high"}, nil
		})
	defer restore()

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet,
		"/api/v1/music/stream?source=netease&id=123&quality=high", nil)
	streamTestEngine().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	if recorder.Header().Get("X-Audio-Quality") != "high" {
		t.Fatalf("X-Audio-Quality = %q, want high", recorder.Header().Get("X-Audio-Quality"))
	}
	if !strings.Contains(recorder.Body.String(), "AUDIO-BYTES") {
		t.Fatalf("proxied body = %q", recorder.Body.String())
	}
}

// TestStreamMusicPropagatesResolvedQualityError makes sure an exhausted quality
// ladder produces an explicit failure response rather than silently serving a
// different (auto) tier.
func TestStreamMusicPropagatesResolvedQualityError(t *testing.T) {
	restore := service.ResolveDownloadURLFuncForTest(
		func(source string, song *model.Song, quality string) (service.ResolvedAudioQuality, error) {
			return service.ResolvedAudioQuality{}, &service.QualityFallbackError{
				Source:       source,
				StartQuality: model.AudioQualityHigh,
				LastError:    errors.New("quality unavailable"),
			}
		})
	defer restore()

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet,
		"/api/v1/music/stream?source=netease&id=123&quality=high", nil)
	streamTestEngine().ServeHTTP(recorder, request)

	if recorder.Code == http.StatusOK {
		t.Fatalf("failed quality resolution must not stream audio: %s", recorder.Body.String())
	}
	if body := recorder.Body.String(); body == "" {
		t.Fatal("error response must explain the failed resolution")
	}
}
