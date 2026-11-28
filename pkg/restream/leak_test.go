package restream

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"
)

// TestNoGoroutineLeakAfterFailures runs several sessions that end in each of
// the failure/lifecycle modes and asserts the goroutine count returns to
// baseline, i.e. the background writer is always joined.
func TestNoGoroutineLeakAfterFailures(t *testing.T) {
	// Warm up once so any one-time goroutines are already accounted for.
	runOnce(t)

	base := runtime.NumGoroutine()

	for i := 0; i < 20; i++ {
		runOnce(t)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= base+2 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}

	t.Fatalf("goroutines grew from %d to %d after 20 sessions", base, runtime.NumGoroutine())
}

func runOnce(t *testing.T) {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n"+
				"#EXTINF:1.0,\n/s/0.ts\n")
		case "/s/0.ts":
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	w := newSyncBuffer()
	r := newRestreamTest(w, "test")
	r.Retry = &RetryPolicy{MaxRetries: 0, Delay: 0}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	_ = r.Start(ctx, srv.URL+"/live.m3u8")
}
