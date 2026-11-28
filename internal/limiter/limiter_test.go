/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package limiter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testTimeLayout = "15:04"

func localTime(day, hour, min, sec int) time.Time {
	return time.Date(2026, time.November, day, hour, min, sec, 0, time.Local)
}

// advancingClock returns a clock anchored at anchor that advances with real
// time. This keeps rate-limiter token accounting realistic while pinning the
// wall-clock time-of-day for deterministic window checks.
func advancingClock(anchor time.Time) func() time.Time {
	start := time.Now()
	return func() time.Time {
		return anchor.Add(time.Since(start))
	}
}

// readingTransport consumes the request body and reports how many bytes it read.
type readingTransport struct {
	read int64
	err  error
}

func (rt *readingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	n, err := io.Copy(io.Discard, r.Body)
	rt.read = n
	if err != nil {
		rt.err = err
		return nil, err
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("{}")),
		Request:    r,
	}, nil
}

func uploadRequest(ctx context.Context, size int64) *http.Request {
	body := bytes.NewReader(make([]byte, size))
	r := httptest.NewRequest(http.MethodPost, "https://example.com/upload", body)
	r.Header.Set("Content-Type", "application/octet-stream")
	return r.WithContext(ctx)
}

func chunkRequest(ctx context.Context, offset, size int64, total int64) *http.Request {
	r := uploadRequest(ctx, size)
	r.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+size-1, total))
	return r
}

func TestLimitRangeContains(t *testing.T) {
	tests := []struct {
		name  string
		spec  string
		now   time.Time
		times []struct {
			at   time.Time
			want bool
		}
	}{
		{
			name: "normal daytime window",
			spec: "10:00-14:00",
			now:  localTime(29, 12, 0, 0),
			times: []struct {
				at   time.Time
				want bool
			}{
				{localTime(29, 9, 59, 59), false},
				{localTime(29, 10, 0, 0), true},
				{localTime(29, 13, 59, 59), true},
				{localTime(29, 14, 0, 0), false},
				{localTime(30, 12, 0, 0), true}, // next day, same wall clock
			},
		},
		{
			name: "cross-midnight window",
			spec: "23:50-00:10",
			now:  localTime(29, 0, 5, 0),
			times: []struct {
				at   time.Time
				want bool
			}{
				{localTime(28, 23, 49, 59), false},
				{localTime(28, 23, 50, 0), true},
				{localTime(28, 23, 59, 59), true},
				{localTime(29, 0, 0, 0), true},
				{localTime(29, 0, 5, 0), true},
				{localTime(29, 0, 9, 59), true},
				{localTime(29, 0, 10, 0), false},
				{localTime(29, 12, 0, 0), false},
				{localTime(30, 23, 55, 0), true}, // window recurs daily
			},
		},
		{
			name: "full-day window when start equals end",
			spec: "08:00-08:00",
			now:  localTime(29, 12, 0, 0),
			times: []struct {
				at   time.Time
				want bool
			}{
				{localTime(29, 0, 0, 0), true},
				{localTime(29, 12, 0, 0), true},
				{localTime(29, 23, 59, 59), true},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lr, err := ParseLimitBetweenAt(tt.spec, testTimeLayout, tt.now)
			if err != nil {
				t.Fatalf("ParseLimitBetweenAt(%q): %v", tt.spec, err)
			}
			for _, tc := range tt.times {
				if got := lr.Contains(tc.at); got != tc.want {
					t.Errorf("Contains(%s) = %v, want %v", tc.at, got, tc.want)
				}
			}
		})
	}
}

func TestParseLimitBetweenCrossMidnightAnchoring(t *testing.T) {
	inputLayout := "15:04"

	tests := []struct {
		name      string
		now       time.Time
		wantStart time.Time
		wantEnd   time.Time
	}{
		{
			name:      "after midnight anchors start to previous day",
			now:       localTime(29, 0, 5, 0),
			wantStart: localTime(28, 23, 50, 0),
			wantEnd:   localTime(29, 0, 10, 0),
		},
		{
			name:      "before midnight anchors end to next day",
			now:       localTime(29, 20, 0, 0),
			wantStart: localTime(29, 23, 50, 0),
			wantEnd:   localTime(30, 0, 10, 0),
		},
		{
			name:      "inside evening part",
			now:       localTime(29, 23, 55, 0),
			wantStart: localTime(29, 23, 50, 0),
			wantEnd:   localTime(30, 0, 10, 0),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lr, err := ParseLimitBetweenAt("23:50-00:10", inputLayout, tt.now)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if !lr.start.Equal(tt.wantStart) {
				t.Errorf("start = %s, want %s", lr.start, tt.wantStart)
			}
			if !lr.end.Equal(tt.wantEnd) {
				t.Errorf("end = %s, want %s", lr.end, tt.wantEnd)
			}
		})
	}
}

func TestParseLimitBetweenInvalid(t *testing.T) {
	for _, spec := range []string{"", "10:00", "10:00-", "-14:00", "a-b", "10:00-14:00-18:00"} {
		if _, err := ParseLimitBetween(spec, testTimeLayout); err == nil {
			t.Errorf("expected error for %q", spec)
		}
	}
}

func TestRateLimitActiveInsideWindowOnly(t *testing.T) {
	// Window 23:50-00:10; anchor at 23:58 => inside.
	lr, err := ParseLimitBetweenAt("23:50-00:10", testTimeLayout, localTime(29, 23, 58, 0))
	if err != nil {
		t.Fatal(err)
	}

	backend := &readingTransport{}
	lt, err := NewLimitTransport(backend, lr, 48*1024, 500)
	if err != nil {
		t.Fatal(err)
	}
	lt.SetClock(advancingClock(localTime(29, 23, 58, 0)))
	lt.Reset()

	start := time.Now()
	if _, err := lt.RoundTrip(uploadRequest(context.Background(), 48*1024)); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	inWindow := time.Since(start)

	if backend.read != 48*1024 {
		t.Errorf("read %d bytes, want %d", backend.read, 48*1024)
	}
	// 48KiB with a 16KiB burst at 62.5KiB/s takes at least ~0.5s.
	if inWindow < 300*time.Millisecond {
		t.Errorf("upload inside window completed too quickly (%s); rate limit not applied", inWindow)
	}

	// Same transport/window, but the clock is outside the window (noon).
	backend2 := &readingTransport{}
	lt2, err := NewLimitTransport(backend2, lr, 48*1024, 500)
	if err != nil {
		t.Fatal(err)
	}
	lt2.SetClock(advancingClock(localTime(29, 12, 0, 0)))
	lt2.Reset()

	start = time.Now()
	if _, err := lt2.RoundTrip(uploadRequest(context.Background(), 48*1024)); err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	outsideWindow := time.Since(start)

	if outsideWindow > 150*time.Millisecond {
		t.Errorf("upload outside window was throttled (%s); expected no limit", outsideWindow)
	}
	if backend2.read != 48*1024 {
		t.Errorf("read %d bytes, want %d", backend2.read, 48*1024)
	}
}

func TestWindowSwitchDropsStaleTokens(t *testing.T) {
	lr, err := ParseLimitBetween("10:00-14:00", testTimeLayout)
	if err != nil {
		t.Fatal(err)
	}

	lt, err := NewLimitTransport(&readingTransport{}, lr, 1000, 100)
	if err != nil {
		t.Fatal(err)
	}

	base := localTime(29, 12, 0, 0)
	var mu sync.Mutex
	current := base
	lt.SetClock(func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return current
	})
	lt.Reset()

	state := lt.state
	state.mu.Lock()
	lim, _ := state.limiterFor(base)
	state.mu.Unlock()
	if lim == nil {
		t.Fatal("expected a limiter inside the window")
	}
	// Drain the bucket so there are no tokens left.
	lim.ReserveN(base, defaultBurstLimit)

	// Move outside the window: limiterFor must drop the bucket.
	outside := localTime(29, 15, 0, 0)
	state.mu.Lock()
	limOutside, _ := state.limiterFor(outside)
	state.mu.Unlock()
	if limOutside != nil {
		t.Error("expected no limiter outside the window")
	}
	if state.limiter != nil {
		t.Error("stale limiter bucket should have been discarded outside the window")
	}

	// Re-enter the window: a fresh, full bucket must be built (not the drained
	// one), so the first read is not stalled.
	reentry := localTime(29, 12, 30, 0)
	state.mu.Lock()
	limReentry, _ := state.limiterFor(reentry)
	state.mu.Unlock()
	if limReentry == nil {
		t.Fatal("expected a fresh limiter on re-entry")
	}
	if limReentry == lim {
		t.Error("expected a new limiter instance on re-entry")
	}
	if tokens := limReentry.TokensAt(reentry); tokens < float64(defaultBurstLimit) {
		t.Errorf("fresh bucket has %.0f tokens, want %d", tokens, defaultBurstLimit)
	}
}

func TestCancellationUnblocksRead(t *testing.T) {
	// A zero LimitRange means rate limiting (when configured) always applies.
	// 1 kbps is so slow that the second 16KiB read would block for minutes.
	lt, err := NewLimitTransport(&readingTransport{}, LimitRange{}, 64*1024, 1)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := lt.RoundTrip(uploadRequest(ctx, 64*1024))
		done <- err
	}()

	// Let the first (free) chunk be consumed, then cancel while the read is
	// waiting for tokens.
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error after cancellation")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("read did not return promptly after cancellation")
	}

	if got := lt.GetMonitorStatus(); got.Bytes != 0 {
		t.Errorf("progress bytes after cancel = %d, want 0", got.Bytes)
	}
	if got := lt.GetMonitorStatus(); !got.Start.IsZero() {
		t.Error("cancelled upload should report a zero start time so progress is suppressed")
	}
}

func TestResetClearsProgressAndRebuildsLimiter(t *testing.T) {
	lt, err := NewLimitTransport(&readingTransport{}, LimitRange{}, 1000, 100)
	if err != nil {
		t.Fatal(err)
	}

	// First upload fills the progress counters and drains the token bucket.
	if _, err := lt.RoundTrip(uploadRequest(context.Background(), 1000)); err != nil {
		t.Fatalf("first upload: %v", err)
	}
	status := lt.GetMonitorStatus()
	if status.Bytes != 1000 {
		t.Fatalf("first upload bytes = %d, want 1000", status.Bytes)
	}

	lt.state.mu.Lock()
	lt.state.limiter.ReserveN(time.Now(), defaultBurstLimit)
	oldLimiter := lt.state.limiter
	lt.state.mu.Unlock()

	lt.Reset()

	if lt.HasStarted() {
		t.Error("HasStarted() after Reset should be false")
	}
	if got := lt.GetMonitorStatus(); got.Bytes != 0 || got.Progress != "" || !got.Start.IsZero() {
		t.Errorf("status after Reset = %+v, want zero", got)
	}

	lt.state.mu.Lock()
	newLimiter := lt.state.limiter
	lt.state.mu.Unlock()
	if newLimiter != nil {
		t.Error("token bucket should be empty after Reset")
	}

	// A subsequent read must start from a clean, full bucket.
	if _, err := lt.RoundTrip(uploadRequest(context.Background(), 1000)); err != nil {
		t.Fatalf("second upload: %v", err)
	}
	status = lt.GetMonitorStatus()
	if status.Bytes != 1000 {
		t.Errorf("second upload bytes = %d, want 1000 (progress must restart from zero)", status.Bytes)
	}
	if status.Progress != "100.0%" {
		t.Errorf("second upload progress = %q, want 100.0%%", status.Progress)
	}

	lt.state.mu.Lock()
	rebuilt := lt.state.limiter
	lt.state.mu.Unlock()
	if rebuilt != nil && rebuilt == oldLimiter {
		t.Error("expected the limiter to be rebuilt after Reset")
	}
}

func TestReusedTransportStartsFreshUpload(t *testing.T) {
	lt, err := NewLimitTransport(&readingTransport{}, LimitRange{}, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}

	// First chunked request: bytes 0-499.
	if _, err := lt.RoundTrip(chunkRequest(context.Background(), 0, 500, 1000)); err != nil {
		t.Fatal(err)
	}
	if got := lt.GetMonitorStatus().Bytes; got != 500 {
		t.Fatalf("after chunk 0: bytes = %d, want 500", got)
	}

	// Continuation chunk: bytes 500-999.
	if _, err := lt.RoundTrip(chunkRequest(context.Background(), 500, 500, 1000)); err != nil {
		t.Fatal(err)
	}
	if got := lt.GetMonitorStatus().Bytes; got != 1000 {
		t.Fatalf("after chunk 1: bytes = %d, want 1000", got)
	}

	// A brand-new upload beginning at byte 0 must reset, not accumulate.
	if _, err := lt.RoundTrip(chunkRequest(context.Background(), 0, 500, 1000)); err != nil {
		t.Fatal(err)
	}
	st := lt.GetMonitorStatus()
	if st.Bytes != 500 {
		t.Errorf("new upload bytes = %d, want 500 (progress must not inherit previous upload)", st.Bytes)
	}
}

func TestConcurrentUploadsDoNotShareProgress(t *testing.T) {
	const uploads = 8

	var wg sync.WaitGroup
	errs := make(chan error, uploads)

	transports := make([]*LimitTransport, uploads)
	sizes := make([]int64, uploads)

	for i := 0; i < uploads; i++ {
		size := int64(1024 * (i + 1))
		sizes[i] = size

		lt, err := NewLimitTransport(&readingTransport{}, LimitRange{}, size, 0)
		if err != nil {
			t.Fatal(err)
		}
		transports[i] = lt

		wg.Add(1)
		go func(lt *LimitTransport, size int64) {
			defer wg.Done()
			if _, err := lt.RoundTrip(uploadRequest(context.Background(), size)); err != nil {
				errs <- err
			}
		}(lt, size)
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent upload failed: %v", err)
	}

	for i, lt := range transports {
		st := lt.GetMonitorStatus()
		if st.Bytes != sizes[i] {
			t.Errorf("upload %d bytes = %d, want %d", i, st.Bytes, sizes[i])
		}
		if st.TotalBytes != sizes[i] {
			t.Errorf("upload %d total = %d, want %d", i, st.TotalBytes, sizes[i])
		}
		if st.Progress != "100.0%" {
			t.Errorf("upload %d progress = %q, want 100.0%%", i, st.Progress)
		}
	}
}

func TestContentRangeStart(t *testing.T) {
	tests := []struct {
		in     string
		want   int64
		wantOK bool
	}{
		{"bytes 0-16383/*", 0, true},
		{"bytes 16384-32767/40000", 16384, true},
		{"bytes */40000", -1, false},
		{"", -1, false},
		{"garbage", -1, false},
	}
	for _, tt := range tests {
		got, ok := contentRangeStart(tt.in)
		if got != tt.want || ok != tt.wantOK {
			t.Errorf("contentRangeStart(%q) = (%d,%v), want (%d,%v)", tt.in, got, ok, tt.want, tt.wantOK)
		}
	}
}
