package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AlyxPink/yt-dlp-restream/internal/fakebin"
)

// ---------------------------------------------------------------------------
// Request validation unit tests (no external processes needed)
// ---------------------------------------------------------------------------

func TestNewStreamHandler_MissingURL(t *testing.T) {
	ytdlp := &YtDlp{Path: "yt-dlp"}
	handler := NewStreamHandler(ytdlp)

	req := httptest.NewRequest(http.MethodGet, "/stream", nil)
	rec := httptest.NewRecorder()
	handler(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if !strings.Contains(rec.Body.String(), "Missing 'url' query parameter") {
		t.Errorf("Body = %q", rec.Body.String())
	}
}

func TestNewStreamHandler_EmptyURL(t *testing.T) {
	ytdlp := &YtDlp{Path: "yt-dlp"}
	handler := NewStreamHandler(ytdlp)

	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, "/stream?url=", nil))

	if rec.Code != http.StatusBadRequest {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestNewStreamHandler_InvalidURLs(t *testing.T) {
	tests := []struct {
		name     string
		urlParam string
		wantBody string
	}{
		{"no scheme", "example.com/video", "Invalid URL"},
		{"ftp scheme", "ftp://example.com/video", "Invalid URL"},
		{"file scheme", "file:///etc/passwd", "Invalid URL"},
		{"javascript scheme", "javascript:alert(1)", "Invalid URL"},
		{"data scheme", "data:text/html,<h1>x</h1>", "Invalid URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ytdlp := &YtDlp{Path: "yt-dlp"}
			handler := NewStreamHandler(ytdlp)

			rec := httptest.NewRecorder()
			handler(rec, httptest.NewRequest(http.MethodGet, "/stream?url="+tt.urlParam, nil))

			if rec.Code != http.StatusBadRequest {
				t.Errorf("Status = %d, want %d", rec.Code, http.StatusBadRequest)
			}
			if !strings.Contains(rec.Body.String(), tt.wantBody) {
				t.Errorf("Body = %q, want to contain %q", rec.Body.String(), tt.wantBody)
			}
		})
	}
}

func TestNewStreamHandler_Methods(t *testing.T) {
	allowed := map[string]bool{http.MethodGet: true, http.MethodHead: true}
	for _, method := range []string{
		http.MethodPost, http.MethodPut, http.MethodDelete,
		http.MethodPatch, http.MethodOptions, http.MethodConnect, http.MethodTrace,
	} {
		t.Run(method, func(t *testing.T) {
			ytdlp := &YtDlp{Path: "yt-dlp"}
			handler := NewStreamHandler(ytdlp)

			rec := httptest.NewRecorder()
			handler(rec, httptest.NewRequest(method, "/stream?url=https://example.com/v", nil))

			if allowed[method] {
				if rec.Code == http.StatusMethodNotAllowed {
					t.Errorf("method %s should be allowed", method)
				}
				return
			}
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("Status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
			}
		})
	}
}

func TestNewStreamHandler_StreamStartFailure(t *testing.T) {
	// Validation passes, then the missing binary makes Stream() fail: the
	// caller must see an explicit 500 rather than an empty 200.
	ytdlp := &YtDlp{Path: "/nonexistent/yt-dlp-xyz"}
	handler := NewStreamHandler(ytdlp)

	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, "/stream?url=https://example.com/v", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	if !strings.Contains(rec.Body.String(), "Failed to start stream") {
		t.Errorf("Body = %q", rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// In-process mock Streamer tests (handler contract without real processes)
// ---------------------------------------------------------------------------

type mockReader struct {
	data []byte
	pos  int
	err  error
}

func (m *mockReader) Read(p []byte) (int, error) {
	if m.err != nil {
		return 0, m.err
	}
	if m.pos >= len(m.data) {
		return 0, io.EOF
	}
	n := copy(p, m.data[m.pos:])
	m.pos += n
	return n, nil
}

func (m *mockReader) Close() error { return nil }

type mockStreamer struct {
	data []byte
	err  error
}

func (m *mockStreamer) Stream(_ context.Context, _ string) (*StreamResult, error) {
	if m.err != nil {
		return nil, m.err
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	close(done) // No external processes: reaping is trivially complete.
	return &StreamResult{
		Stdout:    &mockReader{data: m.data},
		ctx:       ctx,
		parentCtx: ctx,
		cancel:    cancel,
		done:      done,
	}, nil
}

func TestHandler_MockSuccess_HeadersAndBody(t *testing.T) {
	handler := NewStreamHandler(&mockStreamer{data: []byte("mock mp3 data")})
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, "/stream?url=https://example.com/v", nil))

	if rec.Code != http.StatusOK {
		t.Errorf("Status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "audio/mpeg" {
		t.Errorf("Content-Type = %q", ct)
	}
	if rec.Body.String() != "mock mp3 data" {
		t.Errorf("Body = %q", rec.Body.String())
	}
}

func TestHandler_MockHEAD_NoBody(t *testing.T) {
	handler := NewStreamHandler(&mockStreamer{data: []byte("mock mp3 data")})
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodHead, "/stream?url=https://example.com/v", nil))

	if rec.Code != http.StatusOK {
		t.Errorf("Status = %d, want 200", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("HEAD body = %q, want empty", rec.Body.String())
	}
}

func TestHandler_MockStreamError(t *testing.T) {
	handler := NewStreamHandler(&mockStreamer{err: errors.New("boom")})
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, "/stream?url=https://example.com/v", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("Status = %d, want 500", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// End-to-end handler tests driving the REAL fake process chain over HTTP.
// ---------------------------------------------------------------------------

// newTestServer starts an httptest server whose /stream handler is backed by
// the given (real) streamer. It is torn down automatically.
func newTestServer(t *testing.T, streamer Streamer) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/stream", NewStreamHandler(streamer))
	mux.HandleFunc("/health", HealthHandler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// recordingStreamer wraps the real YtDlp streamer so tests can inspect the
// StreamResult (and thus the live processes) produced for each request.
type recordingStreamer struct {
	inner   Streamer
	mu      sync.Mutex
	results []*StreamResult
}

func (r *recordingStreamer) Stream(ctx context.Context, url string) (*StreamResult, error) {
	res, err := r.inner.Stream(ctx, url)
	if err == nil {
		r.mu.Lock()
		r.results = append(r.results, res)
		r.mu.Unlock()
	}
	return res, err
}

func (r *recordingStreamer) snapshot() []*StreamResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*StreamResult, len(r.results))
	copy(out, r.results)
	return out
}

// TestHandlerHTTP_NormalPlayback: full chain delivers the complete body and
// all processes are reaped after the response finishes.
func TestHandlerHTTP_NormalPlayback(t *testing.T) {
	streamer := &recordingStreamer{
		inner: newFakeYtDlp(t, fakeEnv(fakebin.ModeData, fakebin.EnvBytes+"=131072")),
	}
	srv := newTestServer(t, streamer)

	resp, err := http.Get(srv.URL + "/stream?url=" + testURL)
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Status = %d, want 200", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	if len(body) != 131072 {
		t.Errorf("body size = %d, want 131072", len(body))
	}

	for _, res := range streamer.snapshot() {
		assertReaped(t, res)
		if err := res.UpstreamErr(); err != nil {
			t.Errorf("unexpected upstream error: %v", err)
		}
	}
}

// TestHandlerHTTP_UpstreamFailsBeforeFirstByte: yt-dlp fails immediately. The
// caller must receive an explicit 502, not a successful empty stream.
func TestHandlerHTTP_UpstreamFailsBeforeFirstByte(t *testing.T) {
	streamer := &recordingStreamer{
		inner: newFakeYtDlp(t, fakeEnv(fakebin.ModeFail, fakebin.EnvExitCode+"=3")),
	}
	srv := newTestServer(t, streamer)

	resp, err := http.Get(srv.URL + "/stream?url=" + testURL)
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("Status = %d, want 502", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "Upstream process failed") {
		t.Errorf("body = %q", string(body))
	}
	for _, res := range streamer.snapshot() {
		assertReaped(t, res)
	}
}

// TestHandlerHTTP_FFmpegFailsBeforeFirstByte also surfaces as 502.
func TestHandlerHTTP_FFmpegFailsBeforeFirstByte(t *testing.T) {
	ytEnv, ffEnv := roleEnv(fakebin.ModeSlow, fakebin.ModeFail)
	streamer := &recordingStreamer{inner: newFakeYtDlpRoles(t, ytEnv, ffEnv)}
	srv := newTestServer(t, streamer)

	resp, err := http.Get(srv.URL + "/stream?url=" + testURL)
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("Status = %d, want 502", resp.StatusCode)
	}
	for _, res := range streamer.snapshot() {
		assertReaped(t, res)
	}
}

// TestHandlerHTTP_ClientDisconnectMidStream models the receiver pausing /
// losing network mid-playback. The client cancels after receiving some bytes;
// the server handler must then terminate and reap both processes.
func TestHandlerHTTP_ClientDisconnectMidStream(t *testing.T) {
	streamer := &recordingStreamer{
		inner: newFakeYtDlp(t, fakeEnv(fakebin.ModeSlow,
			fakebin.EnvChunk+"=128",
			fakebin.EnvInterval+"=10",
		)),
	}
	srv := newTestServer(t, streamer)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/stream?url="+testURL, nil)
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}

	// Read a little, then abruptly disconnect.
	head := make([]byte, 256)
	n, err := io.ReadFull(resp.Body, head)
	if err != nil || n != 256 {
		t.Fatalf("expected initial 256 bytes, got n=%d err=%v", n, err)
	}
	_ = resp.Body.Close()
	cancel()

	// The handler's deferred Close must reap the whole chain promptly.
	deadline := deadlineAfter(5_000)
	for len(streamer.snapshot()) == 0 && !deadlineReached(deadline) {
		sleepBrief()
	}
	results := streamer.snapshot()
	if len(results) == 0 {
		t.Fatal("handler never started a stream")
	}
	for _, res := range results {
		assertReaped(t, res)
	}
}

// TestHandlerHTTP_FailureAfterBytesIsInterruption: once bytes are committed the
// HTTP status stays 200 and the stream simply ends early; processes are still
// reaped and the failure is observable via UpstreamErr for the interruption
// log path.
func TestHandlerHTTP_FailureAfterBytesIsInterruption(t *testing.T) {
	ytEnv, ffEnv := roleEnv(
		fakebin.ModeData,
		fakebin.ModeFailAfter,
		fakebin.EnvAfterBytes+"=2048",
		fakebin.EnvBytes+"=1048576",
	)
	streamer := &recordingStreamer{inner: newFakeYtDlpRoles(t, ytEnv, ffEnv)}
	srv := newTestServer(t, streamer)

	resp, err := http.Get(srv.URL + "/stream?url=" + testURL)
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Status = %d, want 200 (headers already committed)", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	if len(body) < 2048 {
		t.Errorf("expected >=2048 bytes before interruption, got %d", len(body))
	}
	if len(body) >= 1048576 {
		t.Errorf("stream should have been interrupted early, got full %d bytes", len(body))
	}
	for _, res := range streamer.snapshot() {
		assertReaped(t, res)
		if err := res.UpstreamErr(); err == nil {
			t.Error("expected an upstream error for the interruption path")
		}
	}
}

// TestHandlerHTTP_ConcurrentRequests verifies several real chains run at once
// and each is independently reaped on completion.
func TestHandlerHTTP_ConcurrentRequests(t *testing.T) {
	streamer := &recordingStreamer{
		inner: newFakeYtDlp(t, fakeEnv(fakebin.ModeData, fakebin.EnvBytes+"=65536")),
	}
	srv := newTestServer(t, streamer)

	const n = 5
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Get(srv.URL + "/stream?url=" + testURL)
			if err != nil {
				errs <- err
				return
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				errs <- err
				return
			}
			if resp.StatusCode != http.StatusOK || len(body) != 65536 {
				errs <- errors.New("bad concurrent response")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	if got := len(streamer.snapshot()); got != n {
		t.Errorf("started %d streams, want %d", got, n)
	}
	for _, res := range streamer.snapshot() {
		assertReaped(t, res)
	}
}
