package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ffmpeg-api/api"
)

// These tests drive the real /v1/process handler end to end. Only the FFmpeg
// executable and the S3 endpoint are substituted: FFmpeg runs a controllable
// fake binary (testutil/fakeffmpeg) and S3 runs an in-memory HTTP server. Input
// downloads use local HTTP servers. Everything else is the production path.

var fakeFFmpeg string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "ffmpeg-api-test-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "creating test bin dir:", err)
		os.Exit(1)
	}
	defer os.RemoveAll(dir)

	name := "ffmpeg"
	if filepath.Ext(os.Args[0]) == ".exe" {
		name += ".exe"
	}
	fakeFFmpeg = filepath.Join(dir, name)
	// Tests run with cmd/ as the working directory.
	build := exec.Command("go", "build", "-o", fakeFFmpeg, "../testutil/fakeffmpeg")
	build.Stdout = os.Stdout
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "building fake ffmpeg:", err)
		os.Exit(1)
	}
	// Make the fake binary the first "ffmpeg" on PATH; the handler runs the
	// production lookup unchanged.
	os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	os.Exit(m.Run())
}

// harness creates an isolated job root and fake-FFmpeg marker directory per
// test and dispatches requests through the production handler.
type harness struct {
	t         *testing.T
	jobRoot   string
	markerDir string
	s3        *memS3
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	root := t.TempDir()
	h := &harness{
		t:         t,
		jobRoot:   filepath.Join(root, "jobs"),
		markerDir: filepath.Join(root, "markers"),
		s3:        newMemS3(t),
	}
	if err := os.MkdirAll(h.jobRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(h.markerDir, 0o700); err != nil {
		t.Fatal(err)
	}

	previousRoot := jobRoot
	jobRoot = func() string { return h.jobRoot }
	previousMarker, hadMarker := os.LookupEnv("FAKE_MARKER_DIR")
	os.Setenv("FAKE_MARKER_DIR", h.markerDir)
	t.Cleanup(func() {
		jobRoot = previousRoot
		if hadMarker {
			os.Setenv("FAKE_MARKER_DIR", previousMarker)
		} else {
			os.Unsetenv("FAKE_MARKER_DIR")
		}
	})
	return h
}

func (h *harness) handler() http.Handler {
	return http.HandlerFunc(handleProcess)
}

// jobDirs returns the entries currently present under the job root.
func (h *harness) jobDirs() []string {
	h.t.Helper()
	entries, err := os.ReadDir(h.jobRoot)
	if err != nil {
		h.t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func (h *harness) assertJobDirsCleaned() {
	h.t.Helper()
	if dirs := h.jobDirs(); len(dirs) != 0 {
		h.t.Fatalf("job directories were not cleaned up: %v", dirs)
	}
}

// events returns the marker log written by fake FFmpeg runs.
func (h *harness) events() []string {
	data, err := os.ReadFile(filepath.Join(h.markerDir, "events.log"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// post sends a request through the production handler synchronously.
func (h *harness) post(t *testing.T, req api.ProcessRequest) (*httptest.ResponseRecorder, *http.Response) {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/process", bytes.NewReader(body)))
	return rec, rec.Result()
}

func (h *harness) s3Config() api.S3Config {
	useSSL := false
	return api.S3Config{
		Endpoint:  h.s3.endpoint(),
		Region:    "us-east-1",
		AccessKey: "test",
		SecretKey: "test",
		UseSSL:    &useSSL,
	}
}

func decodeResponse(t *testing.T, res *http.Response) api.ProcessResponse {
	t.Helper()
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("unexpected status %d: %s", res.StatusCode, body)
	}
	var out api.ProcessResponse
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatalf("decoding response: %v", err)
	}
	return out
}

// trailerValue reads a declared HTTP trailer from a recorded response.
func trailerValue(res *http.Response, name string) string {
	if v := res.Trailer.Get(name); v != "" {
		return v
	}
	return res.Header.Get(name)
}

func TestNonStreamingBase64Output(t *testing.T) {
	h := newHarness(t)
	source := []byte("source")
	req := api.ProcessRequest{
		Inputs: map[string]api.Input{
			"input.bin": {Base64: base64.StdEncoding.EncodeToString(source)},
		},
		Commands: [][]string{{
			"fake-require-content:input.bin:" + hex.EncodeToString(source),
			"fake-out:output.mp3:6f7574707574",
		}},
		Output: api.Output{Base64: true},
	}
	_, res := h.post(t, req)
	out := decodeResponse(t, res)

	result, ok := out.Results["output.mp3"]
	if !ok {
		t.Fatalf("missing output.mp3 in %v", out.Results)
	}
	decoded, err := base64.StdEncoding.DecodeString(result.Base64)
	if err != nil {
		t.Fatal(err)
	}
	if string(decoded) != "output" {
		t.Fatalf("unexpected output bytes %q", decoded)
	}
	h.assertJobDirsCleaned()
}

func TestNonStreamingS3AndBase64Combined(t *testing.T) {
	h := newHarness(t)
	req := api.ProcessRequest{
		S3Config: h.s3Config(),
		Inputs: map[string]api.Input{
			"source.bin": {S3: "s3://bucket/in/source.bin"},
		},
		Commands: [][]string{{
			"fake-require-content:source.bin:" + hex.EncodeToString([]byte("s3-source")),
			"fake-out:first.txt:6f6e65",
			"fake-out:second.txt:74776f",
		}},
		Output: api.Output{S3: "s3://bucket/out/", Base64: true},
	}
	h.s3.setObject("in/source.bin", []byte("s3-source"))

	_, res := h.post(t, req)
	out := decodeResponse(t, res)
	if len(out.Results) != 2 {
		t.Fatalf("expected 2 results, got %v", out.Results)
	}
	for name, want := range map[string]string{"first.txt": "one", "second.txt": "two"} {
		result, ok := out.Results[name]
		if !ok {
			t.Fatalf("missing result %s", name)
		}
		if got, _ := h.s3.object("out/" + name); string(got) != want {
			t.Fatalf("s3 object %s = %q, want %q", name, got, want)
		}
		if result.URL != "s3://bucket/out/"+name {
			t.Fatalf("unexpected url %q", result.URL)
		}
		decoded, err := base64.StdEncoding.DecodeString(result.Base64)
		if err != nil || string(decoded) != want {
			t.Fatalf("unexpected base64 %q (err %v)", decoded, err)
		}
	}
	if puts := h.s3.completedPuts(); len(puts) != 2 {
		t.Fatalf("expected 2 uploads, got %v", puts)
	}
	h.assertJobDirsCleaned()
}

func TestNonStreamingInlineServesOnlyFirstOutput(t *testing.T) {
	h := newHarness(t)
	req := api.ProcessRequest{
		Commands: [][]string{{"fake-out:a.bin:616161", "fake-out:b.bin:626262"}},
		Output:   api.Output{InlineContentType: "application/octet-stream"},
	}
	_, res := h.post(t, req)
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("unexpected status %d: %s", res.StatusCode, body)
	}
	if got := res.Header.Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("unexpected content type %q", got)
	}
	if string(body) != "aaa" {
		t.Fatalf("inline body = %q, want only the first output", body)
	}
	h.assertJobDirsCleaned()
}

func TestFfmpegFailureReturnsConsoleErrorAndCleansUp(t *testing.T) {
	h := newHarness(t)
	req := api.ProcessRequest{
		Commands: [][]string{{"fake-exit:3"}},
		Output:   api.Output{Base64: true},
	}
	_, res := h.post(t, req)
	defer res.Body.Close()
	if res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("unexpected status %d", res.StatusCode)
	}
	var payload struct {
		Error   string   `json:"error"`
		Console []string `json:"console"`
	}
	if err := json.NewDecoder(res.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload.Error == "" || len(payload.Console) == 0 {
		t.Fatalf("expected error and console output, got %+v", payload)
	}
	h.assertJobDirsCleaned()
}

func TestInputStreamFailureCancelsOtherFetchesAndSkipsFfmpeg(t *testing.T) {
	h := newHarness(t)

	release := make(chan struct{})
	var closeOnce sync.Once
	unblock := func() { closeOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	slowStarted := make(chan struct{}, 1)
	slowCanceled := make(chan struct{}, 1)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slowStarted <- struct{}{}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		deadline := time.After(8 * time.Second)
		for {
			select {
			case <-r.Context().Done():
				slowCanceled <- struct{}{}
				return
			case <-release:
				return
			case <-deadline:
				// Bound the test so a handler that fails to cancel the sibling
				// fails the assertion instead of hanging the suite.
				return
			case <-time.After(50 * time.Millisecond):
				w.Write([]byte("x"))
				w.(http.Flusher).Flush()
			}
		}
	}))
	t.Cleanup(slow.Close)

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-slowStarted:
		case <-time.After(5 * time.Second):
		}
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	t.Cleanup(failing.Close)

	req := api.ProcessRequest{
		Inputs: map[string]api.Input{
			"slow.bin":    {HTTP: slow.URL},
			"missing.bin": {HTTP: failing.URL},
		},
		Commands: [][]string{{"fake-marker:should-not-run", "fake-out:out.bin:78"}},
		Output:   api.Output{Base64: true},
	}
	_, res := h.post(t, req)
	defer res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("unexpected status %d", res.StatusCode)
	}

	select {
	case <-slowCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("slow input download was not canceled after the other input failed")
	}
	for _, event := range h.events() {
		if strings.Contains(event, "should-not-run") {
			t.Fatalf("ffmpeg ran despite input fetch failure: %v", h.events())
		}
	}
	h.assertJobDirsCleaned()
}

func TestStreamingSuccess(t *testing.T) {
	h := newHarness(t)
	req := api.ProcessRequest{
		Inputs: map[string]api.Input{
			"in.bin": {Base64: base64.StdEncoding.EncodeToString([]byte("abc"))},
		},
		Commands: [][]string{
			{"fake-require-input:in.bin", "fake-marker:prepared", "fake-out:prepared.bin:70"},
			{"fake-require-input:prepared.bin", "fake-stream:5:41", "-f", "mp3", "pipe:1"},
		},
		Output: api.Output{Stream: true, InlineContentType: "audio/mpeg"},
	}
	rec, res := h.post(t, req)
	want := strings.Repeat("A", 5)
	if got := rec.Body.String(); got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
	if got := trailerValue(res, statusTrailer); got != "ok" {
		t.Fatalf("status trailer = %q, want ok", got)
	}
	if got := trailerValue(res, bytesTrailer); got != strconv.Itoa(len(want)) {
		t.Fatalf("bytes trailer = %q, want %d", got, len(want))
	}
	if got := res.Header.Get("Content-Type"); got != "audio/mpeg" {
		t.Fatalf("content type = %q", got)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	h.assertJobDirsCleaned()
}

func TestStreamingFailureKeepsPrefixAndReportsError(t *testing.T) {
	h := newHarness(t)
	req := api.ProcessRequest{
		Commands: [][]string{{"fake-stream-fail:7:42:1", "-f", "mp3", "pipe:1"}},
		Output:   api.Output{Stream: true, InlineContentType: "audio/mpeg"},
	}
	rec, res := h.post(t, req)
	want := strings.Repeat("B", 7)
	if got := rec.Body.String(); got != want {
		t.Fatalf("body = %q, want the already-written prefix %q", got, want)
	}
	if got := trailerValue(res, statusTrailer); got != "error" {
		t.Fatalf("status trailer = %q, want error", got)
	}
	if got := trailerValue(res, bytesTrailer); got != strconv.Itoa(len(want)) {
		t.Fatalf("bytes trailer = %q, want exactly the %d written bytes", got, len(want))
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (late failure is surfaced via trailer)", res.StatusCode)
	}
	h.assertJobDirsCleaned()
}

func TestStreamingClientDisconnectStopsFfmpegAndAvoidsSuccessMark(t *testing.T) {
	h := newHarness(t)
	body, err := json.Marshal(api.ProcessRequest{
		Commands: [][]string{{"fake-slow-stream:1000:20:43", "-f", "mp3", "pipe:1"}},
		Output:   api.Output{Stream: true, InlineContentType: "audio/mpeg"},
	})
	if err != nil {
		t.Fatal(err)
	}

	sink := newFlakySink()
	rec := &streamRecorder{header: make(http.Header), w: sink}
	r := httptest.NewRequest(http.MethodPost, "/v1/process", bytes.NewReader(body)).WithContext(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		handleProcess(rec, r)
	}()

	select {
	case <-sink.firstByte:
	case <-time.After(10 * time.Second):
		t.Fatal("no streamed bytes observed")
	}
	hb := h.heartbeatFile()

	// Simulate the client's connection dropping: further writes fail, exactly
	// as net/http reports a closed connection.
	sink.breakConnection()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("handler did not return after the response write failed")
	}

	// The fake FFmpeg heartbeats every 50ms; once the handler returns, the
	// process must be gone and the heartbeat frozen.
	first := h.heartbeatCount(hb)
	time.Sleep(400 * time.Millisecond)
	if after := h.heartbeatCount(hb); after != first {
		t.Fatalf("fake ffmpeg kept running after client disconnect: %d -> %d", first, after)
	}

	if attempts := sink.rejectedAttempts(); attempts > 1 {
		t.Fatalf("%d write attempts were made after the client disconnected; expected at most 1", attempts)
	}
	if got := rec.header.Get(statusTrailer); got == "ok" {
		t.Fatalf("stream reported a false success trailer after the client disconnected")
	}
	h.assertJobDirsCleaned()
}

func TestConcurrentRequestsAreIsolatedAndCleanedUp(t *testing.T) {
	h := newHarness(t)

	// Each request writes an output whose name and bytes are unique to it, then
	// reads the output back to confirm no other request's job directory leaked
	// into its own.
	const requests = 6
	var wg sync.WaitGroup
	errs := make(chan error, requests)
	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("out-%d.bin", i)
			content := []byte(strings.Repeat("x", i+1))
			req := api.ProcessRequest{
				Inputs: map[string]api.Input{
					"input.bin": {Base64: base64.StdEncoding.EncodeToString(content)},
				},
				Commands: [][]string{{
					"fake-out:" + name + ":" + hex.EncodeToString(content),
					"fake-delay-ms:20",
				}},
				Output: api.Output{Base64: true},
			}
			body, err := json.Marshal(req)
			if err != nil {
				errs <- err
				return
			}
			rec := httptest.NewRecorder()
			h.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/process", bytes.NewReader(body)))
			res := rec.Result()
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK {
				data, _ := io.ReadAll(res.Body)
				errs <- fmt.Errorf("request %d: status %d: %s", i, res.StatusCode, data)
				return
			}
			var out api.ProcessResponse
			if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
				errs <- err
				return
			}
			if len(out.Results) != 1 {
				errs <- fmt.Errorf("request %d: expected 1 result, got %v", i, out.Results)
				return
			}
			result, ok := out.Results[name]
			if !ok {
				errs <- fmt.Errorf("request %d: unexpected results %v", i, out.Results)
				return
			}
			decoded, err := base64.StdEncoding.DecodeString(result.Base64)
			if err != nil || !bytes.Equal(decoded, content) {
				errs <- fmt.Errorf("request %d: output bytes %q, want %q (err %v)", i, decoded, content, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	h.assertJobDirsCleaned()
}

func TestClientDisconnectDuringUploadStopsTransferAndCleansUp(t *testing.T) {
	h := newHarness(t)
	h.s3.setDelay(30 * time.Second)
	t.Cleanup(h.s3.releasePuts)

	req := api.ProcessRequest{
		S3Config: h.s3Config(),
		Commands: [][]string{{"fake-out:big.bin:" + hex.EncodeToString([]byte(strings.Repeat("z", 4<<10)))}},
		Output:   api.Output{S3: "s3://bucket/out/"},
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequest(http.MethodPost, "/v1/process", bytes.NewReader(body)).WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handleProcess(rec, r)
	}()

	select {
	case <-h.s3.putStart:
	case <-time.After(10 * time.Second):
		t.Fatal("upload did not start")
	}
	cancel()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("handler did not return after cancellation during upload")
	}
	if puts := h.s3.completedPuts(); len(puts) != 0 {
		t.Fatalf("upload completed despite cancellation: %v", puts)
	}
	if _, ok := h.s3.object("out/big.bin"); ok {
		t.Fatalf("object was stored despite cancellation")
	}
	h.assertJobDirsCleaned()
}

// streamRecorder is a ResponseWriter over a flaky sink.
type streamRecorder struct {
	mu      sync.Mutex
	header  http.Header
	status  int
	w       io.Writer
	flushes int
}

func (s *streamRecorder) Header() http.Header { return s.header }

func (s *streamRecorder) WriteHeader(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status == 0 {
		s.status = code
	}
}

func (s *streamRecorder) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.w.Write(p)
}

func (s *streamRecorder) Flush() {
	s.mu.Lock()
	s.flushes++
	s.mu.Unlock()
}

// flakySink accepts bytes until breakConnection is called, after which every
// write fails and is counted.
type flakySink struct {
	mu        sync.Mutex
	firstByte chan struct{}
	firstOnce sync.Once
	broken    atomic.Bool
	rejected  int
}

func newFlakySink() *flakySink {
	return &flakySink{firstByte: make(chan struct{})}
}

func (c *flakySink) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.broken.Load() {
		c.rejected++
		return 0, io.ErrClosedPipe
	}
	c.firstOnce.Do(func() { close(c.firstByte) })
	return len(p), nil
}

func (c *flakySink) breakConnection() { c.broken.Store(true) }

func (c *flakySink) rejectedAttempts() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rejected
}

func (h *harness) heartbeatFile() string {
	h.t.Helper()
	matches, err := filepath.Glob(filepath.Join(h.markerDir, "hb-*"))
	if err != nil || len(matches) == 0 {
		h.t.Fatalf("fake ffmpeg heartbeat file not found: %v", err)
	}
	return matches[0]
}

func (h *harness) heartbeatCount(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return -1
	}
	return strings.Count(string(data), "\n")
}
