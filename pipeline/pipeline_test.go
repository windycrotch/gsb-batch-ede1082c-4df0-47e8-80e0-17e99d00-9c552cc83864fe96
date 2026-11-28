package pipeline

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/OmGuptaIND/cloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---- Fakes -----------------------------------------------------------------

type fakeDisplay struct {
	xvfbErr     error
	pulseErr    error
	chromeErr   error
	closeCount  int
	closeMtx    sync.Mutex
	closeBlock  chan struct{}
	recordedUrl string
}

func (f *fakeDisplay) LaunchXvfb() error      { return f.xvfbErr }
func (f *fakeDisplay) LaunchPulseSink() error { return f.pulseErr }
func (f *fakeDisplay) LaunchChrome(url string) error {
	f.recordedUrl = url
	return f.chromeErr
}

func (f *fakeDisplay) Close() {
	f.closeMtx.Lock()
	f.closeCount++
	f.closeMtx.Unlock()

	if f.closeBlock != nil {
		<-f.closeBlock
	}
}

func (f *fakeDisplay) closes() int {
	f.closeMtx.Lock()
	defer f.closeMtx.Unlock()
	return f.closeCount
}

type fakeRecorder struct {
	startErr   error
	closeCount int
	closeMtx   sync.Mutex
}

func (f *fakeRecorder) StartRecording() error { return f.startErr }

func (f *fakeRecorder) Close() error {
	f.closeMtx.Lock()
	defer f.closeMtx.Unlock()
	f.closeCount++
	return nil
}

func (f *fakeRecorder) closes() int {
	f.closeMtx.Lock()
	defer f.closeMtx.Unlock()
	return f.closeCount
}

type fakeUploader struct {
	startErr     error
	stopErr      error
	abortErr     error
	resp         *cloud.CloudUploadPartCompleted
	stopBlock    chan struct{}
	startedBlock chan struct{}

	stopEntered chan struct{}
	stopOnce    sync.Once

	mtx        sync.Mutex
	startCount int
	stopCount  int
	abortCount int
}

func (f *fakeUploader) Start() error {
	f.mtx.Lock()
	f.startCount++
	f.mtx.Unlock()

	if f.startedBlock != nil {
		close(f.startedBlock)
	}

	return f.startErr
}

func (f *fakeUploader) Stop() (*cloud.CloudUploadPartCompleted, error) {
	f.mtx.Lock()
	f.stopCount++
	f.mtx.Unlock()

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

func (f *fakeUploader) Abort() error {
	f.mtx.Lock()
	f.abortCount++
	f.mtx.Unlock()
	return f.abortErr
}

func (f *fakeUploader) counts() (start, stop, abort int) {
	f.mtx.Lock()
	defer f.mtx.Unlock()
	return f.startCount, f.stopCount, f.abortCount
}

type fakeLivestream struct {
	startErr   error
	closeCount int
	closeMtx   sync.Mutex
}

func (f *fakeLivestream) StartStream() error { return f.startErr }

func (f *fakeLivestream) Close() error {
	f.closeMtx.Lock()
	defer f.closeMtx.Unlock()
	f.closeCount++
	return nil
}

func (f *fakeLivestream) closes() int {
	f.closeMtx.Lock()
	defer f.closeMtx.Unlock()
	return f.closeCount
}

var testURL = "https://example.com/room"

func testOptions() *NewPipelineOptions {
	return &NewPipelineOptions{RecordUrl: testURL}
}

// withFakes wires fresh fake components into the pipeline options.
func withFakes(t *testing.T, opts *NewPipelineOptions, d *fakeDisplay, r *fakeRecorder, u *fakeUploader, l *fakeLivestream) {
	t.Helper()

	opts.DisplayFactory = func(p *Pipeline) (DisplayComponent, error) { return d, nil }
	opts.RecorderFactory = func(p *Pipeline, _ DisplayComponent) (RecorderComponent, error) { return r, nil }
	opts.UploaderFactory = func(p *Pipeline, _ RecorderComponent) (UploaderComponent, error) { return u, nil }
	opts.LivestreamFactory = func(p *Pipeline, _ DisplayComponent) (LivestreamComponent, error) { return l, nil }
}

func newTestPipeline(t *testing.T, opts *NewPipelineOptions) *Pipeline {
	t.Helper()
	p, err := NewPipeline(context.Background(), opts)
	require.NoError(t, err)
	return p
}

func recordingURL() *string {
	url := "https://bucket.example.com/recording_pipeline.mp4"
	return &url
}

// ---- Tests -----------------------------------------------------------------

// TestStartStopHappyPath: a fully successful start followed by a stop returns
// the cloud recording URL and every component is closed exactly once.
func TestStartStopHappyPath(t *testing.T) {
	d, r, u, l := &fakeDisplay{}, &fakeRecorder{}, &fakeUploader{
		resp: &cloud.CloudUploadPartCompleted{Recording_Url: recordingURL()},
	}, &fakeLivestream{}

	opts := testOptions()
	withFakes(t, opts, d, r, u, l)
	p := newTestPipeline(t, opts)

	require.NoError(t, p.Start())
	assert.Equal(t, testURL, d.recordedUrl)

	resp, err := p.Stop()
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, *recordingURL(), *resp.Recording_Url)

	assert.Equal(t, 1, d.closes())
	assert.Equal(t, 1, r.closes())
	_, stop, abort := u.counts()
	assert.Equal(t, 1, stop)
	assert.Equal(t, 0, abort)
}

// TestStartFailureAtDisplayRollsBack: failure during the display stage must
// not touch any recorder/uploader (none exist yet) and must return the error.
func TestStartFailureAtDisplayRollsBack(t *testing.T) {
	launchErr := errors.New("xvfb crashed")
	d, r, u, l := &fakeDisplay{xvfbErr: launchErr}, &fakeRecorder{}, &fakeUploader{}, &fakeLivestream{}

	opts := testOptions()
	withFakes(t, opts, d, r, u, l)
	p := newTestPipeline(t, opts)

	err := p.Start()
	require.ErrorIs(t, err, launchErr)

	assert.Equal(t, 0, r.closes())
	_, _, abort := u.counts()
	assert.Equal(t, 0, abort)
}

// TestStartFailureAfterDisplayClosesDisplay: a failure at the recorder stage
// must still release the already-created display.
func TestStartFailureAfterDisplayClosesDisplay(t *testing.T) {
	recErr := errors.New("ffmpeg missing")
	d, r, u, l := &fakeDisplay{}, &fakeRecorder{startErr: recErr}, &fakeUploader{}, &fakeLivestream{}

	opts := testOptions()
	withFakes(t, opts, d, r, u, l)
	p := newTestPipeline(t, opts)

	err := p.Start()
	require.ErrorIs(t, err, recErr)

	assert.Equal(t, 1, d.closes())
	_, _, abort := u.counts()
	assert.Equal(t, 0, abort)
}

// TestPartialDisplayFailureStillClosesDisplay: when the display stage fails
// after Xvfb/Pulse have started (here Chrome fails), the display object was
// already registered and its Close must still run so no virtual display leaks.
func TestPartialDisplayFailureStillClosesDisplay(t *testing.T) {
	chromeErr := errors.New("chrome crashed")
	d, r, u, l := &fakeDisplay{chromeErr: chromeErr}, &fakeRecorder{}, &fakeUploader{}, &fakeLivestream{}

	opts := testOptions()
	withFakes(t, opts, d, r, u, l)
	p := newTestPipeline(t, opts)

	err := p.Start()
	require.ErrorIs(t, err, chromeErr)

	assert.Equal(t, 1, d.closes(), "the partially-created display must be closed")
	assert.Equal(t, 0, r.closes(), "no recorder existed yet")
	_, _, abort := u.counts()
	assert.Equal(t, 0, abort, "no upload session existed yet")
}

// TestStartFailureAtUploaderAbortsNothingButClosesRecorder: the uploader
// factory failing means no multipart session exists, so abort must not be
// called while the recorder and display are still rolled back.
func TestStartFailureAtUploaderRollsBackRecorderAndDisplay(t *testing.T) {
	factoryErr := errors.New("CreateMultipartUpload denied")
	d, r, l := &fakeDisplay{}, &fakeRecorder{}, &fakeLivestream{}

	opts := testOptions()
	withFakes(t, opts, d, r, &fakeUploader{}, l)
	opts.UploaderFactory = func(p *Pipeline, _ RecorderComponent) (UploaderComponent, error) {
		return nil, factoryErr
	}
	p := newTestPipeline(t, opts)

	err := p.Start()
	require.ErrorIs(t, err, factoryErr)

	assert.Equal(t, 1, r.closes())
	assert.Equal(t, 1, d.closes())
}

// TestStartFailureAtUploaderComponentAbortsSession: when the uploader exists
// (session created) but the later livestream stage fails, the session must be
// aborted and the recorder/display released.
func TestStartFailureAtLivestreamAbortsUploadSession(t *testing.T) {
	streamErr := errors.New("rtmp refused")
	d, r, u, l := &fakeDisplay{}, &fakeRecorder{}, &fakeUploader{}, &fakeLivestream{startErr: streamErr}

	opts := testOptions()
	opts.StreamUrl = "rtmp://example.com/live/key"
	withFakes(t, opts, d, r, u, l)
	p := newTestPipeline(t, opts)

	err := p.Start()
	require.ErrorIs(t, err, streamErr)

	assert.Equal(t, 1, d.closes())
	assert.Equal(t, 1, r.closes())
	_, stop, abort := u.counts()
	assert.Equal(t, 1, abort)
	assert.Equal(t, 0, stop)
}

// TestStopUploaderErrorReportedAndNoURL: when the merge fails the pipeline must
// surface the error rather than returning a fabricated recording URL.
func TestStopUploaderErrorReportedAndNoURL(t *testing.T) {
	mergeErr := errors.New("CompleteMultipartUpload failed")
	d, r, u, l := &fakeDisplay{}, &fakeRecorder{}, &fakeUploader{stopErr: mergeErr}, &fakeLivestream{}

	opts := testOptions()
	withFakes(t, opts, d, r, u, l)
	p := newTestPipeline(t, opts)

	require.NoError(t, p.Start())

	resp, err := p.Stop()
	require.ErrorIs(t, err, mergeErr)
	assert.Nil(t, resp)
}

// waitForStopState polls the pipeline's internal state until it reaches want
// or the deadline elapses. Tests live in the pipeline package so the state is
// directly observable.
func waitForStopState(t *testing.T, p *Pipeline, want stopState) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)

	for time.Now().Before(deadline) {
		p.stopMtx.Lock()
		got := p.stopState
		p.stopMtx.Unlock()

		if got == want {
			return
		}

		time.Sleep(time.Millisecond)
	}

	t.Fatalf("timed out waiting for stop state %d", want)
}

// launchConcurrentStops starts n Stop callers. The entered channel receives one
// token per goroutine immediately before it calls Stop, so a test can know all
// callers have actually invoked Stop before unblocking the teardown.
func launchConcurrentStops(p *Pipeline, n int) (results []*cloud.CloudUploadPartCompleted, errs []error, entered chan struct{}, done chan struct{}) {
	results = make([]*cloud.CloudUploadPartCompleted, n)
	errs = make([]error, n)
	entered = make(chan struct{}, n)
	done = make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(n)

	for i := 0; i < n; i++ {
		go func(idx int) {
			defer wg.Done()
			entered <- struct{}{}
			results[idx], errs[idx] = p.Stop()
		}(i)
	}

	go func() {
		wg.Wait()
		close(done)
	}()

	return results, errs, entered, done
}

func drainEntered(t *testing.T, entered chan struct{}, n int) {
	t.Helper()

	for i := 0; i < n; i++ {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of %d stop callers entered", i, n)
		}
	}
}

// TestConcurrentStopSingleTeardown: many concurrent Stop calls must result in
// exactly one teardown. Every caller either receives the shared success result
// (if it waited while teardown ran) or the already-stopped sentinel (if it
// landed just after completion); none may crash or trigger a second teardown.
func TestConcurrentStopSingleTeardown(t *testing.T) {
	release := make(chan struct{})
	d, r, l := &fakeDisplay{}, &fakeRecorder{}, &fakeLivestream{}
	u := &fakeUploader{
		resp:        &cloud.CloudUploadPartCompleted{Recording_Url: recordingURL()},
		stopBlock:   release,
		stopEntered: make(chan struct{}),
	}

	opts := testOptions()
	withFakes(t, opts, d, r, u, l)
	p := newTestPipeline(t, opts)
	require.NoError(t, p.Start())

	const callers = 8
	results, errs, entered, done := launchConcurrentStops(p, callers)

	// The leader has entered the (blocked) teardown...
	select {
	case <-u.stopEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("teardown leader never entered uploader.Stop")
	}

	// ...and every caller has invoked Stop before we release the teardown.
	drainEntered(t, entered, callers)
	waitForStopState(t, p, stateStopping)
	close(release)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent stop callers did not all return")
	}

	successes := 0

	for i := 0; i < callers; i++ {
		if errors.Is(errs[i], ErrPipelineAlreadyStopped) {
			assert.Nil(t, results[i])
			continue
		}

		require.NoError(t, errs[i], "caller %d", i)
		require.NotNil(t, results[i], "caller %d", i)
		assert.Equal(t, *recordingURL(), *results[i].Recording_Url)
		successes++
	}

	assert.GreaterOrEqual(t, successes, 1, "the leader must succeed")

	_, stop, abort := u.counts()
	assert.Equal(t, 1, stop)
	assert.Equal(t, 0, abort)
	assert.Equal(t, 1, d.closes())
	assert.Equal(t, 1, r.closes())
}

// TestWaitingCallerGetsSharedResult is the strict two-party case: while the
// leader is blocked in teardown, a waiter parks and then receives the leader's
// exact success result.
func TestWaitingCallerGetsSharedResult(t *testing.T) {
	release := make(chan struct{})
	d, r, l := &fakeDisplay{}, &fakeRecorder{}, &fakeLivestream{}
	u := &fakeUploader{
		resp:        &cloud.CloudUploadPartCompleted{Recording_Url: recordingURL()},
		stopBlock:   release,
		stopEntered: make(chan struct{}),
	}

	opts := testOptions()
	withFakes(t, opts, d, r, u, l)
	p := newTestPipeline(t, opts)
	require.NoError(t, p.Start())

	leaderDone := make(chan struct{})

	go func() {
		_, _ = p.Stop()
		close(leaderDone)
	}()

	<-u.stopEntered
	waitForStopState(t, p, stateStopping)

	waiterReturned := make(chan struct{})
	var waiterResp *cloud.CloudUploadPartCompleted
	var waiterErr error

	go func() {
		waiterResp, waiterErr = p.Stop()
		close(waiterReturned)
	}()

	// The waiter must still be parked while the teardown is blocked.
	select {
	case <-waiterReturned:
		t.Fatal("waiter returned before the teardown leader finished")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)

	select {
	case <-waiterReturned:
	case <-time.After(5 * time.Second):
		t.Fatal("waiting stop caller never returned")
	}

	require.NoError(t, waiterErr)
	require.NotNil(t, waiterResp)
	assert.Equal(t, *recordingURL(), *waiterResp.Recording_Url)

	select {
	case <-leaderDone:
	case <-time.After(5 * time.Second):
		t.Fatal("leader never returned")
	}

	_, stop, _ := u.counts()
	assert.Equal(t, 1, stop)
}

// TestConcurrentStopSharedError: when the single teardown fails, every waiting
// caller receives the same error.
func TestConcurrentStopSharedError(t *testing.T) {
	mergeErr := errors.New("merge boom")
	release := make(chan struct{})
	d, r, l := &fakeDisplay{}, &fakeRecorder{}, &fakeLivestream{}
	u := &fakeUploader{
		stopErr:     mergeErr,
		stopBlock:   release,
		stopEntered: make(chan struct{}),
	}

	opts := testOptions()
	withFakes(t, opts, d, r, u, l)
	p := newTestPipeline(t, opts)
	require.NoError(t, p.Start())

	const callers = 4
	_, errs, entered, done := launchConcurrentStops(p, callers)

	<-u.stopEntered
	drainEntered(t, entered, callers)
	waitForStopState(t, p, stateStopping)
	close(release)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent stop callers did not all return")
	}

	for i := 0; i < callers; i++ {
		require.Error(t, errs[i], "caller %d", i)
		assert.True(t, errors.Is(errs[i], mergeErr) || errors.Is(errs[i], ErrPipelineAlreadyStopped),
			"caller %d got unexpected error: %v", i, errs[i])
	}

	_, stop, _ := u.counts()
	assert.Equal(t, 1, stop)
}

// TestRepeatedStopAfterCompletion: once the teardown has completed, further
// Stop calls return ErrPipelineAlreadyStopped and never re-run teardown.
func TestRepeatedStopAfterCompletion(t *testing.T) {
	d, r, l := &fakeDisplay{}, &fakeRecorder{}, &fakeLivestream{}
	u := &fakeUploader{resp: &cloud.CloudUploadPartCompleted{Recording_Url: recordingURL()}}

	opts := testOptions()
	withFakes(t, opts, d, r, u, l)
	p := newTestPipeline(t, opts)
	require.NoError(t, p.Start())

	_, err := p.Stop()
	require.NoError(t, err)

	for i := 0; i < 3; i++ {
		resp, err := p.Stop()
		require.ErrorIs(t, err, ErrPipelineAlreadyStopped)
		assert.Nil(t, resp)
	}

	_, stop, abort := u.counts()
	assert.Equal(t, 1, stop)
	assert.Equal(t, 0, abort)
	assert.Equal(t, 1, d.closes())
	assert.Equal(t, 1, r.closes())
}

// TestStopDuringStartCannotCorrupt: a start that fails returns without ever
// registering a running pipeline; a subsequent fresh Start on a new pipeline
// works independently, proving failed attempts leave no reusable half-state.
func TestFailedStartLeavesNoRunningState(t *testing.T) {
	streamErr := errors.New("stream stage boom")
	d, r, u, l := &fakeDisplay{}, &fakeRecorder{}, &fakeUploader{}, &fakeLivestream{startErr: streamErr}

	opts := testOptions()
	opts.StreamUrl = "rtmp://example.com/live/key"
	withFakes(t, opts, d, r, u, l)
	p := newTestPipeline(t, opts)

	require.Error(t, p.Start())

	// The pipeline never reached the running state, so Stop reports it as
	// already stopped without invoking the uploader again.
	resp, err := p.Stop()
	require.ErrorIs(t, err, ErrPipelineAlreadyStopped)
	assert.Nil(t, resp)

	_, stop, abort := u.counts()
	assert.Equal(t, 0, stop)
	assert.Equal(t, 1, abort)
}

// orderingRecorder/orderingUploader cooperate to assert rollback ordering:
// the uploader's Abort blocks until the recorder has been closed, mirroring the
// real dependency where the uploader's read loop only drains after the
// recorder process (its data source) has stopped.
type orderingRecorder struct {
	closed chan struct{}
}

func (f *orderingRecorder) StartRecording() error { return nil }
func (f *orderingRecorder) Close() error {
	close(f.closed)
	return nil
}

type orderingUploader struct {
	recorderClosed <-chan struct{}
	abortReturned  chan struct{}

	mu         sync.Mutex
	abortCount int
}

func (f *orderingUploader) Start() error { return nil }

func (f *orderingUploader) Stop() (*cloud.CloudUploadPartCompleted, error) {
	return &cloud.CloudUploadPartCompleted{Recording_Url: recordingURL()}, nil
}

func (f *orderingUploader) Abort() error {
	// Must not return before the recorder is closed; otherwise the real
	// uploader would wait forever on a read that never reaches EOF.
	<-f.recorderClosed

	f.mu.Lock()
	f.abortCount++
	f.mu.Unlock()
	close(f.abortReturned)

	return nil
}

// TestRollbackOrderingRecorderBeforeUploaderAbort: on a start failure after
// both recorder and uploader exist, the recorder must be closed before the
// uploader session is aborted, preventing a rollback deadlock.
func TestRollbackOrderingRecorderBeforeUploaderAbort(t *testing.T) {
	streamErr := errors.New("stream stage boom")
	rec := &orderingRecorder{closed: make(chan struct{})}
	upl := &orderingUploader{
		recorderClosed: rec.closed,
		abortReturned:  make(chan struct{}),
	}

	opts := testOptions()
	opts.StreamUrl = "rtmp://example.com/live/key"
	opts.DisplayFactory = func(p *Pipeline) (DisplayComponent, error) { return &fakeDisplay{}, nil }
	opts.RecorderFactory = func(p *Pipeline, _ DisplayComponent) (RecorderComponent, error) { return rec, nil }
	opts.UploaderFactory = func(p *Pipeline, _ RecorderComponent) (UploaderComponent, error) { return upl, nil }
	opts.LivestreamFactory = func(p *Pipeline, _ DisplayComponent) (LivestreamComponent, error) {
		return &fakeLivestream{startErr: streamErr}, nil
	}

	p := newTestPipeline(t, opts)

	// Start must return (not deadlock) and the abort must have completed.
	done := make(chan error, 1)

	go func() { done <- p.Start() }()

	select {
	case err := <-done:
		require.ErrorIs(t, err, streamErr)
	case <-time.After(5 * time.Second):
		t.Fatal("Start rollback deadlocked: recorder was not closed before uploader abort")
	}

	select {
	case <-upl.abortReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("uploader Abort did not run during rollback")
	}
}

// TestContextFactoryOverrides: factories can also be injected through the
// context (the path HTTP-level tests use).
func TestContextFactoryOverrides(t *testing.T) {
	d, r, l := &fakeDisplay{}, &fakeRecorder{}, &fakeLivestream{}
	u := &fakeUploader{resp: &cloud.CloudUploadPartCompleted{Recording_Url: recordingURL()}}

	ctx := ContextWithTestFactoryOverrides(context.Background(), &TestFactoryOverrides{
		Display:  func(p *Pipeline) (DisplayComponent, error) { return d, nil },
		Recorder: func(p *Pipeline, _ DisplayComponent) (RecorderComponent, error) { return r, nil },
		Uploader: func(p *Pipeline, _ RecorderComponent) (UploaderComponent, error) { return u, nil },
		Livestream: func(p *Pipeline, _ DisplayComponent) (LivestreamComponent, error) {
			return l, nil
		},
	})

	p, err := NewPipeline(ctx, testOptions())
	require.NoError(t, err)
	require.NoError(t, p.Start())

	resp, err := p.Stop()
	require.NoError(t, err)
	assert.Equal(t, *recordingURL(), *resp.Recording_Url)
}
