package request

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestDoRetriesBounded508(t *testing.T) {
	var hits int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	req := New("test").WithRetryPolicy(3, time.Millisecond)

	_, err := req.Do(context.Background(), srv.URL)
	if err == nil {
		t.Fatal("expected error after exhausting retries, got nil")
	}

	if got, want := atomic.LoadInt32(&hits), int32(4); got != want {
		t.Fatalf("request attempted %d times, want %d (initial + 3 retries)", got, want)
	}
}

func TestDoDoesNotRetryNonTransient(t *testing.T) {
	var hits int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)

	req := New("test").WithRetryPolicy(5, time.Millisecond)

	_, err := req.Do(context.Background(), srv.URL)
	if err == nil {
		t.Fatal("expected error for 403, got nil")
	}

	if got, want := atomic.LoadInt32(&hits), int32(1); got != want {
		t.Fatalf("request attempted %d times, want %d (non-transient status is not retried)", got, want)
	}
}

func TestDoSucceedsAfterTransientFailures(t *testing.T) {
	var hits int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)

	req := New("test").WithRetryPolicy(5, time.Millisecond)

	resp, err := req.Do(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func TestDoAbortsImmediatelyOnCancelledContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	req := New("test").WithRetryPolicy(1000, time.Hour)

	start := time.Now()
	_, err := req.Do(ctx, srv.URL)
	if err == nil {
		t.Fatal("expected error for cancelled context, got nil")
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("cancelled request took %v to abort, expected it to abort immediately", elapsed)
	}
}
