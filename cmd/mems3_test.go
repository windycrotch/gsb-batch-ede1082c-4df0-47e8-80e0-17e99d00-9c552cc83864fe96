package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// memS3 is a minimal path-style S3 server serving GET, PUT, and HEAD for an
// in-memory object map. It records the paths of completed PUTs so tests can
// assert exactly which uploads ran.
type memS3 struct {
	server *httptest.Server

	mu         sync.Mutex
	objects    map[string][]byte
	puts       []string
	putStart   chan string
	putRelease chan struct{}
	putDelay   time.Duration
}

func newMemS3(t *testing.T) *memS3 {
	t.Helper()
	m := &memS3{
		objects:    make(map[string][]byte),
		putStart:   make(chan string, 16),
		putRelease: make(chan struct{}),
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.server.Close)
	return m
}

func (m *memS3) endpoint() string {
	return strings.TrimPrefix(m.server.URL, "http://")
}

func (m *memS3) setDelay(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.putDelay = d
}

func (m *memS3) delay() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.putDelay
}

// releasePuts unblocks any PUT handler stalled by a configured delay.
func (m *memS3) releasePuts() {
	select {
	case <-m.putRelease:
	default:
		close(m.putRelease)
	}
}

func (m *memS3) setObject(key string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = append([]byte(nil), data...)
}

func (m *memS3) object(key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[key]
	return data, ok
}

func (m *memS3) completedPuts() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.puts...)
}

func (m *memS3) serve(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/")
	bucket, object, ok := strings.Cut(key, "/")
	if !ok || bucket == "" {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}
	key = object
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		data, ok := m.object(key)
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			w.Write(data)
		}
	case http.MethodPut:
		select {
		case m.putStart <- key:
		default:
		}
		if delay := m.delay(); delay > 0 {
			select {
			case <-time.After(delay):
			case <-m.putRelease:
			case <-r.Context().Done():
				return
			}
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := r.Context().Err(); err != nil {
			return
		}
		m.setObject(key, data)
		m.mu.Lock()
		m.puts = append(m.puts, key)
		m.mu.Unlock()
		w.Header().Set("ETag", `"mem"`)
		w.WriteHeader(http.StatusOK)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
