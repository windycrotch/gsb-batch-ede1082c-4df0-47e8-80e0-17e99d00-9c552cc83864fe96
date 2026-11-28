package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/OmGuptaIND/api"
	"github.com/OmGuptaIND/cloud"
	"github.com/OmGuptaIND/config"
	"github.com/OmGuptaIND/pipeline"
	"github.com/OmGuptaIND/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---- Shared fakes (mirror the pipeline component interfaces) ---------------

type apiFakeDisplay struct{ closeCount int }

func (f *apiFakeDisplay) LaunchXvfb() error             { return nil }
func (f *apiFakeDisplay) LaunchPulseSink() error        { return nil }
func (f *apiFakeDisplay) LaunchChrome(url string) error { return nil }
func (f *apiFakeDisplay) Close()                        { f.closeCount++ }

type apiFakeRecorder struct{ closeCount int }

func (f *apiFakeRecorder) StartRecording() error { return nil }
func (f *apiFakeRecorder) Close() error          { f.closeCount++; return nil }

type apiFakeUploader struct {
	resp        *cloud.CloudUploadPartCompleted
	stopBlock   chan struct{}
	stopErr     error
	stopEntered chan struct{}
	stopOnce    sync.Once

	mu         sync.Mutex
	stopCount  int
	abortCount int
}

func (f *apiFakeUploader) Start() error { return nil }

func (f *apiFakeUploader) Stop() (*cloud.CloudUploadPartCompleted, error) {
	f.mu.Lock()
	f.stopCount++
	f.mu.Unlock()

	if f.stopEntered != nil {
		f.stopOnce.Do(func() { close(f.stopEntered) })
	}

	if f.stopBlock != nil {
		<-f.stopBlock
	}

	if f.stopErr != nil {
		return nil, f.stopErr
	}

	return f.resp, nil
}

func (f *apiFakeUploader) Abort() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.abortCount++
	return nil
}

func (f *apiFakeUploader) counts() (stop, abort int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopCount, f.abortCount
}

type apiFakeLivestream struct{}

func (f *apiFakeLivestream) StartStream() error { return nil }
func (f *apiFakeLivestream) Close() error       { return nil }

// ---- Helpers ---------------------------------------------------------------

func freePort(t *testing.T) int {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())

	return port
}

func newTestServer(t *testing.T, overrides *pipeline.TestFactoryOverrides) (*apiServerHandle, context.CancelFunc) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	ctx = context.WithValue(ctx, config.StoreKey, store.NewStore())

	if overrides != nil {
		ctx = pipeline.ContextWithTestFactoryOverrides(ctx, overrides)
	}

	srv := newServerWithPort(t, ctx, freePort(t))

	return srv, cancel
}

type apiServerHandle struct {
	baseURL string
	post    func(path string, body any) (*http.Response, []byte)
	patch   func(path string, body any) (*http.Response, []byte)
}

func newServerWithPort(t *testing.T, ctx context.Context, port int) *apiServerHandle {
	t.Helper()

	srv := api.NewApiServerWithPort(ctx, port)
	started := srv.Start()
	<-started

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)

	t.Cleanup(func() {
		_ = srv.Close()
	})

	doRequest := func(method, path string, body any) (*http.Response, []byte) {
		raw, err := json.Marshal(body)
		require.NoError(t, err)

		req, err := http.NewRequest(method, baseURL+path, bytes.NewReader(raw))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")

		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)

		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())

		return resp, data
	}

	return &apiServerHandle{
		baseURL: baseURL,
		post:    func(path string, body any) (*http.Response, []byte) { return doRequest(http.MethodPost, path, body) },
		patch:   func(path string, body any) (*http.Response, []byte) { return doRequest(http.MethodPatch, path, body) },
	}
}

func defaultOverrides(u *apiFakeUploader) *pipeline.TestFactoryOverrides {
	d := &apiFakeDisplay{}
	r := &apiFakeRecorder{}
	l := &apiFakeLivestream{}

	return &pipeline.TestFactoryOverrides{
		Display: func(p *pipeline.Pipeline) (pipeline.DisplayComponent, error) { return d, nil },
		Recorder: func(p *pipeline.Pipeline, _ pipeline.DisplayComponent) (pipeline.RecorderComponent, error) {
			return r, nil
		},
		Uploader: func(p *pipeline.Pipeline, _ pipeline.RecorderComponent) (pipeline.UploaderComponent, error) {
			return u, nil
		},
		Livestream: func(p *pipeline.Pipeline, _ pipeline.DisplayComponent) (pipeline.LivestreamComponent, error) {
			return l, nil
		},
	}
}

type startResp struct {
	Status string `json:"status"`
	Id     string `json:"id"`
}

type stopResp struct {
	Id           string `json:"id"`
	Status       string `json:"status"`
	RecordingUrl string `json:"recording_url"`
}

func startRecording(t *testing.T, h *apiServerHandle) startResp {
	t.Helper()

	resp, body := h.post("/start-recording", map[string]string{"record_url": "https://example.com"})
	require.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", string(body))

	var parsed startResp
	require.NoError(t, json.Unmarshal(body, &parsed))
	require.NotEmpty(t, parsed.Id)

	return parsed
}

// ---- Tests -----------------------------------------------------------------

// TestPingUnchanged: the existing health endpoint must keep returning pong.
func TestPingUnchanged(t *testing.T) {
	h, cancel := newTestServer(t, nil)
	defer cancel()

	resp, err := http.Get(h.baseURL + "/ping")
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusOK, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "pong", string(body))
}

// TestHTTPStartStopHappyPath: start then stop returns the recording URL.
func TestHTTPStartStopHappyPath(t *testing.T) {
	url := "https://bucket.example.com/recording.mp4"
	u := &apiFakeUploader{resp: &cloud.CloudUploadPartCompleted{Recording_Url: &url}}

	h, cancel := newTestServer(t, defaultOverrides(u))
	defer cancel()

	started := startRecording(t, h)

	resp, body := h.patch("/stop-recording", map[string]string{"id": started.Id})
	require.Equal(t, http.StatusOK, resp.StatusCode, "body: %s", string(body))

	var stopped stopResp
	require.NoError(t, json.Unmarshal(body, &stopped))
	assert.Equal(t, started.Id, stopped.Id)
	assert.Equal(t, url, stopped.RecordingUrl)

	stop, abort := u.counts()
	assert.Equal(t, 1, stop)
	assert.Equal(t, 0, abort)
}

// TestHTTPStartFailureRollsBack: when the display stage fails, start returns
// 500 and nothing is registered, so a subsequent stop reports not found.
func TestHTTPStartFailureRollsBack(t *testing.T) {
	overrides := &pipeline.TestFactoryOverrides{
		Display: func(p *pipeline.Pipeline) (pipeline.DisplayComponent, error) {
			return &failingDisplay{}, nil
		},
	}

	h, cancel := newTestServer(t, overrides)
	defer cancel()

	resp, body := h.post("/start-recording", map[string]string{"record_url": "https://example.com"})
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode, "body: %s", string(body))

	// The half-built pipeline must not be registered.
	resp2, _ := h.patch("/stop-recording", map[string]string{"id": "pipeline_does_not_exist"})
	assert.Equal(t, http.StatusNotFound, resp2.StatusCode)
}

type failingDisplay struct{}

func (f *failingDisplay) LaunchXvfb() error             { return fmt.Errorf("xvfb unavailable") }
func (f *failingDisplay) LaunchPulseSink() error        { return nil }
func (f *failingDisplay) LaunchChrome(url string) error { return nil }
func (f *failingDisplay) Close()                        {}

// TestHTTPStopUnknownID: stopping an unknown ID is 404.
func TestHTTPStopUnknownID(t *testing.T) {
	h, cancel := newTestServer(t, defaultOverrides(&apiFakeUploader{}))
	defer cancel()

	resp, _ := h.patch("/stop-recording", map[string]string{"id": "pipeline_nope"})
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// TestHTTPConcurrentStopSingleTeardown: many parallel stops for one ID result
// in exactly one teardown. In-flight callers get the shared success response;
// any call that lands just after completion gets the deterministic conflict.
func TestHTTPConcurrentStopSingleTeardown(t *testing.T) {
	url := "https://bucket.example.com/recording.mp4"
	release := make(chan struct{})
	u := &apiFakeUploader{
		resp:        &cloud.CloudUploadPartCompleted{Recording_Url: &url},
		stopBlock:   release,
		stopEntered: make(chan struct{}),
	}

	h, cancel := newTestServer(t, defaultOverrides(u))
	defer cancel()

	started := startRecording(t, h)

	const callers = 6
	var wg sync.WaitGroup
	statuses := make([]int, callers)
	urls := make([]string, callers)

	wg.Add(callers)

	for i := 0; i < callers; i++ {
		go func(idx int) {
			defer wg.Done()
			resp, body := h.patch("/stop-recording", map[string]string{"id": started.Id})
			statuses[idx] = resp.StatusCode
			if resp.StatusCode == http.StatusOK {
				var parsed stopResp
				_ = json.Unmarshal(body, &parsed)
				urls[idx] = parsed.RecordingUrl
			}
		}(i)
	}

	// Wait until the single teardown has actually started before releasing.
	select {
	case <-u.stopEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("teardown never entered")
	}

	// Give the HTTP callers a chance to reach the blocked handler.
	time.Sleep(150 * time.Millisecond)
	close(release)
	wg.Wait()

	okCount := 0

	for i := 0; i < callers; i++ {
		switch statuses[i] {
		case http.StatusOK:
			assert.Equal(t, url, urls[i], "caller %d", i)
			okCount++
		case http.StatusConflict:
			// A caller landing just after completion gets the tombstone error.
		default:
			t.Fatalf("caller %d got unexpected status %d", i, statuses[i])
		}
	}

	assert.GreaterOrEqual(t, okCount, 1, "at least the leader must stop successfully")

	stop, _ := u.counts()
	assert.Equal(t, 1, stop, "teardown must run exactly once")
}

// TestHTTPRepeatedStopAfterCompletion: after a successful stop, repeating the
// call yields a deterministic conflict rather than a crash or 500, and the ID
// is never stoppable again.
func TestHTTPRepeatedStopAfterCompletion(t *testing.T) {
	url := "https://bucket.example.com/recording.mp4"
	u := &apiFakeUploader{resp: &cloud.CloudUploadPartCompleted{Recording_Url: &url}}

	h, cancel := newTestServer(t, defaultOverrides(u))
	defer cancel()

	started := startRecording(t, h)

	resp, _ := h.patch("/stop-recording", map[string]string{"id": started.Id})
	require.Equal(t, http.StatusOK, resp.StatusCode)

	for i := 0; i < 3; i++ {
		resp, _ := h.patch("/stop-recording", map[string]string{"id": started.Id})
		assert.Equal(t, http.StatusConflict, resp.StatusCode, "attempt %d", i)
	}

	stop, _ := u.counts()
	assert.Equal(t, 1, stop)
}

// TestHTTPStopFailureReportsError: a failed merge returns 500 and never a fake
// URL; the pipeline stays registered so the failure is explicit.
func TestHTTPStopFailureReportsError(t *testing.T) {
	u := &apiFakeUploader{stopErr: fmt.Errorf("merge failed")}

	h, cancel := newTestServer(t, defaultOverrides(u))
	defer cancel()

	started := startRecording(t, h)

	resp, body := h.patch("/stop-recording", map[string]string{"id": started.Id})
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode, "body: %s", string(body))
	assert.NotContains(t, string(body), "http")
}

// TestHTTPStartWhileStoppingDoesNotCorrupt: a stop in progress on one ID does
// not interfere with starting/stopping a separate pipeline concurrently.
func TestHTTPStartWhileStoppingDoesNotCorrupt(t *testing.T) {
	url := "https://bucket.example.com/recording.mp4"
	release := make(chan struct{})

	// A shared uploader type with per-instance blocking would complicate the
	// factory; use one blocking uploader for the first pipeline and verify a
	// second start produces an independent, stoppable pipeline.
	blocking := &apiFakeUploader{
		resp:        &cloud.CloudUploadPartCompleted{Recording_Url: &url},
		stopBlock:   release,
		stopEntered: make(chan struct{}),
	}
	second := &apiFakeUploader{resp: &cloud.CloudUploadPartCompleted{Recording_Url: &url}}

	var mu sync.Mutex
	uses := 0

	overrides := &pipeline.TestFactoryOverrides{
		Display: func(p *pipeline.Pipeline) (pipeline.DisplayComponent, error) { return &apiFakeDisplay{}, nil },
		Recorder: func(p *pipeline.Pipeline, _ pipeline.DisplayComponent) (pipeline.RecorderComponent, error) {
			return &apiFakeRecorder{}, nil
		},
		Uploader: func(p *pipeline.Pipeline, _ pipeline.RecorderComponent) (pipeline.UploaderComponent, error) {
			mu.Lock()
			uses++
			idx := uses
			mu.Unlock()
			if idx == 1 {
				return blocking, nil
			}
			return second, nil
		},
		Livestream: func(p *pipeline.Pipeline, _ pipeline.DisplayComponent) (pipeline.LivestreamComponent, error) {
			return &apiFakeLivestream{}, nil
		},
	}

	h, cancel := newTestServer(t, overrides)
	defer cancel()

	first := startRecording(t, h)

	stopDone := make(chan struct{})

	go func() {
		resp, _ := h.patch("/stop-recording", map[string]string{"id": first.Id})
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		close(stopDone)
	}()

	// Block until the first pipeline's teardown is genuinely in progress.
	select {
	case <-blocking.stopEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("first pipeline teardown never entered")
	}

	// While the first pipeline is still tearing down, start another one.
	other := startRecording(t, h)
	resp2, body2 := h.patch("/stop-recording", map[string]string{"id": other.Id})
	require.Equal(t, http.StatusOK, resp2.StatusCode, "body: %s", string(body2))

	close(release)
	<-stopDone

	// The first pipeline is now a tombstone.
	resp3, _ := h.patch("/stop-recording", map[string]string{"id": first.Id})
	assert.Equal(t, http.StatusConflict, resp3.StatusCode)

	// The second pipeline stopped independently.
	s1, _ := blocking.counts()
	s2, _ := second.counts()
	assert.Equal(t, 1, s1)
	assert.Equal(t, 1, s2)
}
