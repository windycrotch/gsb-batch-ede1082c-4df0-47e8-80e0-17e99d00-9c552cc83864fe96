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

package progress

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/porjo/youtubeuploader/internal/limiter"
)

type drainTransport struct{}

func (drainTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("{}")),
		Request:    r,
	}, nil
}

func uploadRequest(size int64) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "https://example.com/upload", bytes.NewReader(make([]byte, size)))
	r.Header.Set("Content-Type", "application/octet-stream")
	return r
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestOutputSuppressedBeforeStart(t *testing.T) {
	lt, err := limiter.NewLimitTransport(drainTransport{}, limiter.LimitRange{}, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}

	p, err := NewProgress(lt, 0) // quiet mode
	if err != nil {
		t.Fatal(err)
	}
	out := &syncBuffer{}
	p.SetOutput(out)

	p.Output()

	if got := out.String(); got != "" {
		t.Errorf("expected no output before upload starts, got %q", got)
	}
}

func TestOutputReflectsCurrentUpload(t *testing.T) {
	lt, err := limiter.NewLimitTransport(drainTransport{}, limiter.LimitRange{}, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lt.RoundTrip(uploadRequest(1000)); err != nil {
		t.Fatal(err)
	}

	p, err := NewProgress(lt, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := &syncBuffer{}
	p.SetOutput(out)

	p.Output()

	got := out.String()
	if !strings.Contains(got, "100.0%") {
		t.Errorf("output %q should show 100.0%%", got)
	}
	if !strings.Contains(got, "Progress:") {
		t.Errorf("output %q should contain a formatted progress line", got)
	}
}

func TestOutputAfterCancelIsEmpty(t *testing.T) {
	// 1 kbps with a 1MiB body ensures the read blocks long enough to cancel.
	lt, err := limiter.NewLimitTransport(drainTransport{}, limiter.LimitRange{}, 1<<20, 1)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := uploadRequest(1 << 20)
		_, _ = lt.RoundTrip(req.WithContext(ctx))
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("upload did not stop after cancellation")
	}

	p, err := NewProgress(lt, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := &syncBuffer{}
	p.SetOutput(out)

	p.Output()

	if got := out.String(); got != "" {
		t.Errorf("expected no progress output after cancellation, got %q", got)
	}
}

func TestOutputAfterResetStartsFromZero(t *testing.T) {
	lt, err := limiter.NewLimitTransport(drainTransport{}, limiter.LimitRange{}, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lt.RoundTrip(uploadRequest(1000)); err != nil {
		t.Fatal(err)
	}

	p, err := NewProgress(lt, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := &syncBuffer{}
	p.SetOutput(out)
	p.Output()
	if !strings.Contains(out.String(), "100.0%") {
		t.Fatalf("first upload output = %q, want 100.0%%", out.String())
	}

	// A retry resets the transport; the progress must not carry over.
	lt.Reset()
	p.Reset()

	out2 := &syncBuffer{}
	p.SetOutput(out2)
	p.Output()
	if got := out2.String(); got != "" {
		t.Errorf("progress after reset should be empty until the new upload starts, got %q", got)
	}
}

func TestRunStopsOnCancel(t *testing.T) {
	lt, err := limiter.NewLimitTransport(drainTransport{}, limiter.LimitRange{}, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewProgress(lt, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	p.SetOutput(&syncBuffer{})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx, make(chan os.Signal, 1))
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}
}
