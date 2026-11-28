package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/AlyxPink/yt-dlp-restream/internal/fakebin"
)

func TestGetEnv_WithEnvVar(t *testing.T) {
	key := "TEST_GETENV_VAR"
	os.Setenv(key, "test_value")
	defer os.Unsetenv(key)

	if result := getEnv(key, "fallback"); result != "test_value" {
		t.Errorf("getEnv = %q, want test_value", result)
	}
}

func TestGetEnv_WithEmptyEnvVar(t *testing.T) {
	key := "TEST_GETENV_EMPTY"
	os.Setenv(key, "")
	defer os.Unsetenv(key)

	if result := getEnv(key, "fallback"); result != "" {
		t.Errorf("getEnv = %q, want empty", result)
	}
}

func TestGetEnv_WithoutEnvVar(t *testing.T) {
	if result := getEnv("TEST_GETENV_NONEXISTENT_12345", "fallback_value"); result != "fallback_value" {
		t.Errorf("getEnv = %q, want fallback_value", result)
	}
}

func TestHealthHandler(t *testing.T) {
	rec := httptest.NewRecorder()
	HealthHandler(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

	if rec.Code != http.StatusOK {
		t.Errorf("Status = %d, want 200", rec.Code)
	}
	if rec.Body.String() != "ok" {
		t.Errorf("Body = %q, want ok", rec.Body.String())
	}
}

func TestServerRoutes(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/stream", NewStreamHandler(&YtDlp{Path: "yt-dlp"}))
	mux.HandleFunc("/health", HealthHandler)
	server := httptest.NewServer(mux)
	defer server.Close()

	resp, err := http.Get(server.URL + "/health")
	if err != nil {
		t.Fatalf("health request failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Errorf("health = %d %q", resp.StatusCode, string(body))
	}

	resp, err = http.Get(server.URL + "/stream")
	if err != nil {
		t.Fatalf("stream request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("missing-url status = %d, want 400", resp.StatusCode)
	}

	resp, err = http.Get(server.URL + "/unknown")
	if err != nil {
		t.Fatalf("unknown request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown status = %d, want 404", resp.StatusCode)
	}
}

func TestYtDlpConfiguration(t *testing.T) {
	y := &YtDlp{Path: "yt-dlp"}
	if y.Path != "yt-dlp" || y.FFmpeg != "" {
		t.Errorf("unexpected default config: %+v", y)
	}

	y2 := &YtDlp{Path: "/usr/local/bin/yt-dlp", FFmpeg: "/usr/local/bin/ffmpeg"}
	if y2.Path != "/usr/local/bin/yt-dlp" || y2.FFmpeg != "/usr/local/bin/ffmpeg" {
		t.Errorf("unexpected custom config: %+v", y2)
	}
}

// ---------------------------------------------------------------------------
// Shutdown lifecycle tests
// ---------------------------------------------------------------------------

// newShutdownServer builds a real HTTP server (not httptest) whose request
// contexts derive from rootCtx, mirroring main.run's wiring, and starts it on
// an ephemeral port.
func newShutdownServer(t *testing.T, rootCtx context.Context, streamer Streamer) *http.Server {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("/stream", NewStreamHandler(streamer))
	mux.HandleFunc("/health", HealthHandler)
	return newRawShutdownServer(t, rootCtx, mux)
}

// newRawShutdownServer starts a server with an arbitrary handler, used to test
// shutdown behavior independently of the streaming handler.
func newRawShutdownServer(t *testing.T, rootCtx context.Context, handler http.Handler) *http.Server {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	srv := &http.Server{
		Handler:     handler,
		BaseContext: func(net.Listener) context.Context { return rootCtx },
	}
	go func() { _ = srv.Serve(ln) }()

	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})

	srv.Addr = ln.Addr().String()
	return srv
}

// TestShutdown_CancelsInFlightStreams interleaves several concurrent
// on-demand streams (real process chains) with service shutdown. Cancelling
// the root context must cancel every in-flight request, and shutdown must
// return promptly with all child processes reaped — never waiting forever.
func TestShutdown_CancelsInFlightStreams(t *testing.T) {
	rootCtx, cancelRoot := context.WithCancel(context.Background())

	streamer := &recordingStreamer{
		inner: newFakeYtDlp(t, fakeEnv(fakebin.ModeSlow,
			fakebin.EnvChunk+"=128",
			fakebin.EnvInterval+"=10",
		)),
	}
	srv := newShutdownServer(t, rootCtx, streamer)

	const numStreams = 4
	var clients sync.WaitGroup
	clientErr := make(chan error, numStreams)

	// Start long-running streams and confirm they actually receive data.
	for i := 0; i < numStreams; i++ {
		clients.Add(1)
		go func() {
			defer clients.Done()
			req, _ := http.NewRequestWithContext(rootCtx, http.MethodGet,
				"http://"+srv.Addr+"/stream?url="+testURL, nil)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				// Context cancellation surfacing here is expected on shutdown.
				return
			}
			defer resp.Body.Close()
			buf := make([]byte, 256)
			if _, err := io.ReadFull(resp.Body, buf); err != nil {
				clientErr <- err
			}
			// Keep reading until the server tears the stream down.
			_, _ = io.Copy(io.Discard, resp.Body)
		}()
	}

	// Wait until every request has started its process chain.
	deadline := deadlineAfter(5_000)
	for len(streamer.snapshot()) < numStreams && !deadlineReached(deadline) {
		sleepBrief()
	}
	if got := len(streamer.snapshot()); got != numStreams {
		t.Fatalf("only %d of %d streams started", got, numStreams)
	}

	// Trigger service shutdown: cancel root context, then Shutdown with a bound.
	cancelRoot()
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancelShutdown()

	shutdownStart := time.Now()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- srv.Shutdown(shutdownCtx) }()

	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Errorf("Shutdown returned error: %v", err)
		}
	case <-time.After(shutdownTimeout + 3*time.Second):
		t.Fatal("Shutdown did not return within the bound — shutdown waited indefinitely")
	}
	if elapsed := time.Since(shutdownStart); elapsed > shutdownTimeout+2*time.Second {
		t.Errorf("shutdown took %v, expected bounded", elapsed)
	}

	clients.Wait()
	close(clientErr)
	for err := range clientErr {
		t.Errorf("client error before shutdown: %v", err)
	}

	// Every process chain spawned by an in-flight request must be reaped.
	for _, res := range streamer.snapshot() {
		assertReaped(t, res)
		if err := res.UpstreamErr(); err != nil {
			t.Errorf("server-initiated cancel must not be reported as upstream error: %v", err)
		}
	}
}

// TestShutdown_BoundedWhenHandlerBlocks proves the run() shutdown path is
// bounded even if a handler ignores its context: server.Close() forces the
// accept loop and connections closed rather than hanging forever.
func TestShutdown_BoundedWhenHandlerBlocks(t *testing.T) {
	rootCtx, cancelRoot := context.WithCancel(context.Background())

	blocking := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Intentionally ignore r.Context() to simulate a stuck handler.
		select {}
	})
	srv := newRawShutdownServer(t, rootCtx, blocking)

	go func() {
		resp, err := http.Get("http://" + srv.Addr + "/stream?url=" + testURL)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	// Give the blocked request time to establish.
	time.Sleep(100 * time.Millisecond)

	cancelRoot()
	shortCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	// Shutdown will time out because the handler never returns; run() then
	// forces Close. Assert the whole sequence stays bounded.
	done := make(chan struct{})
	go func() {
		_ = srv.Shutdown(shortCtx)
		_ = srv.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("forced shutdown was not bounded")
	}
}

// TestBaseContext_PropagatesCancellation checks the BaseContext wiring itself:
// a request whose context derives from a cancelled root must observe
// cancellation, which is what drives process cleanup in the real server.
func TestBaseContext_PropagatesCancellation(t *testing.T) {
	rootCtx, cancel := context.WithCancel(context.Background())

	sawCancel := make(chan struct{})
	handler := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		close(sawCancel)
	})
	srv := newRawShutdownServer(t, rootCtx, handler)

	go func() {
		_, _ = http.Get("http://" + srv.Addr + "/anything")
	}()

	cancel()
	select {
	case <-sawCancel:
	case <-time.After(3 * time.Second):
		t.Fatal("request context was not cancelled with root context")
	}
}
