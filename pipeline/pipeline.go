package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/OmGuptaIND/cloud"
	"github.com/OmGuptaIND/config"
	"github.com/OmGuptaIND/display"
	"github.com/OmGuptaIND/livestream"
	"github.com/OmGuptaIND/recorder"
	"github.com/OmGuptaIND/uploader"
	"github.com/google/uuid"
)

// randomSuffix returns a short unique string used to disambiguate pipeline IDs
// created within the same millisecond.
func randomSuffix() string {
	return uuid.NewString()[:8]
}

// Sentinel error returned when Stop is called on a pipeline whose teardown has
// already completed. Concurrent callers arriving while the teardown is still
// running instead wait for and receive the first caller's result.
var ErrPipelineAlreadyStopped = errors.New("pipeline has already been stopped")

type NewPipelineOptions struct {
	RecordUrl string
	StreamUrl string

	// Optional factory overrides used by tests. When left nil the package
	// defaults wiring the real display/recorder/uploader/livestream are used.
	DisplayFactory    DisplayFactory
	RecorderFactory   RecorderFactory
	UploaderFactory   UploaderFactory
	LivestreamFactory LivestreamFactory
}

// Component interfaces isolate the pipeline lifecycle from the concrete
// OS-level implementations so the start/stop/rollback state machine can be
// exercised deterministically in tests with fakes.

// DisplayComponent owns the virtual display, browser and audio sink.
type DisplayComponent interface {
	LaunchXvfb() error
	LaunchPulseSink() error
	LaunchChrome(url string) error
	Close()
}

// RecorderComponent owns the FFmpeg recording process.
type RecorderComponent interface {
	StartRecording() error
	Close() error
}

// UploaderComponent owns the cloud multipart upload session.
type UploaderComponent interface {
	Start() error
	Stop() (*cloud.CloudUploadPartCompleted, error)
	Abort() error
}

// LivestreamComponent owns the optional FFmpeg push-stream process.
type LivestreamComponent interface {
	StartStream() error
	Close() error
}

// Factory function types. The package-level defaults wrap the real
// implementations; tests may replace them per pipeline through the options.
type DisplayFactory func(p *Pipeline) (DisplayComponent, error)
type RecorderFactory func(p *Pipeline, d DisplayComponent) (RecorderComponent, error)
type UploaderFactory func(p *Pipeline, r RecorderComponent) (UploaderComponent, error)
type LivestreamFactory func(p *Pipeline, d DisplayComponent) (LivestreamComponent, error)

// Default factory implementations wiring the concrete packages.

func defaultDisplayFactory(p *Pipeline) (DisplayComponent, error) {
	return newDisplayAdapter(display.NewDisplay(display.DisplayOptions{
		ID:     p.ID,
		Wg:     p.Wg,
		Width:  config.DEFAULT_DISPLAY_OPTS.Width,
		Height: config.DEFAULT_DISPLAY_OPTS.Height,
		Depth:  config.DEFAULT_DISPLAY_OPTS.Depth,
	})), nil
}

func defaultRecorderFactory(p *Pipeline, d DisplayComponent) (RecorderComponent, error) {
	disp, ok := d.(*displayAdapter)
	if !ok {
		return nil, fmt.Errorf("default recorder factory requires a *display.Display")
	}

	r, err := recorder.NewRecorder(
		p.ctx,
		recorder.NewRecorderOptions{
			ID:             p.ID,
			Wg:             p.Wg,
			Display:        disp.Display,
			ShowFfmpegLogs: false,
		},
	)
	if err != nil {
		return nil, err
	}

	return &recorderAdapter{r: r}, nil
}

func defaultUploaderFactory(p *Pipeline, r RecorderComponent) (UploaderComponent, error) {
	rec, ok := r.(*recorderAdapter)
	if !ok {
		return nil, fmt.Errorf("default uploader factory requires a *recorder.Recorder")
	}

	u, err := uploader.NewUploader(p.ctx, rec.r.GetReader(), &rec.r.ID)
	if err != nil {
		return nil, err
	}

	return &uploaderAdapter{u: u}, nil
}

func defaultLivestreamFactory(p *Pipeline, d DisplayComponent) (LivestreamComponent, error) {
	disp, ok := d.(*displayAdapter)
	if !ok {
		return nil, fmt.Errorf("default livestream factory requires a *display.Display")
	}

	l := livestream.NewLivestream(
		p.ctx,
		livestream.NewLivestreamOptions{
			Wg:             p.Wg,
			ShowFfmpegLogs: false,
			StreamUrl:      p.StreamUrl,
			Display:        disp.Display,
		},
	)

	return &livestreamAdapter{l: l}, nil
}

// Adapters adapting the concrete types to the component interfaces.

type displayAdapter struct {
	*display.Display
}

func newDisplayAdapter(d *display.Display) *displayAdapter {
	return &displayAdapter{Display: d}
}

func (a *displayAdapter) LaunchChrome(url string) error {
	_, err := a.Display.LaunchChrome(url)
	return err
}

type recorderAdapter struct {
	r *recorder.Recorder
}

func (a *recorderAdapter) StartRecording() error { return a.r.StartRecording() }
func (a *recorderAdapter) Close() error          { return a.r.Close() }

type uploaderAdapter struct {
	u *uploader.Uploader
}

func (a *uploaderAdapter) Start() error                                   { return a.u.Start() }
func (a *uploaderAdapter) Stop() (*cloud.CloudUploadPartCompleted, error) { return a.u.Stop() }
func (a *uploaderAdapter) Abort() error                                   { return a.u.Abort() }

type livestreamAdapter struct {
	l *livestream.Livestream
}

func (a *livestreamAdapter) StartStream() error { return a.l.StartStream() }
func (a *livestreamAdapter) Close() error       { return a.l.Close() }

type Pipeline struct {
	ctx    context.Context
	cancel context.CancelFunc

	ID string

	Display    DisplayComponent
	Recorder   RecorderComponent
	Uploader   UploaderComponent
	Livestream LivestreamComponent

	Wg *sync.WaitGroup

	// stopMtx + stopState implement the single-flight stop state machine:
	//   running  -> stopping (only the first caller transitions)
	//   stopping -> stopped (callers block on stopDone for the same result)
	//   stopped  -> Stop returns ErrPipelineAlreadyStopped
	stopMtx   *sync.Mutex
	stopState stopState
	stopDone  chan struct{}
	stopResp  *cloud.CloudUploadPartCompleted
	stopErr   error

	// Factories, resolved lazily from the package defaults so tests can
	// override them on the options.
	displayFactory    DisplayFactory
	recorderFactory   RecorderFactory
	uploaderFactory   UploaderFactory
	livestreamFactory LivestreamFactory

	*NewPipelineOptions
}

type stopState int

const (
	stateRunning stopState = iota
	stateStopping
	stateStopped
)

// testOverridesKey lets tests inject component factories through the context
// without changing the production request path. Production contexts never
// carry this value, so the real factories are always used outside of tests.
type testOverridesKey struct{}

// TestFactoryOverrides groups factory overrides for end-to-end style tests.
type TestFactoryOverrides struct {
	Display    DisplayFactory
	Recorder   RecorderFactory
	Uploader   UploaderFactory
	Livestream LivestreamFactory
}

// ContextWithTestFactoryOverrides returns a context carrying the given factory
// overrides. Only tests should use this.
func ContextWithTestFactoryOverrides(ctx context.Context, overrides *TestFactoryOverrides) context.Context {
	return context.WithValue(ctx, testOverridesKey{}, overrides)
}

// resolveFactories applies context-carried test overrides on top of the
// options overrides and package defaults.
func (p *Pipeline) resolveFactories() {
	overrides, _ := p.ctx.Value(testOverridesKey{}).(*TestFactoryOverrides)
	if overrides == nil {
		return
	}

	if overrides.Display != nil {
		p.displayFactory = overrides.Display
	}

	if overrides.Recorder != nil {
		p.recorderFactory = overrides.Recorder
	}

	if overrides.Uploader != nil {
		p.uploaderFactory = overrides.Uploader
	}

	if overrides.Livestream != nil {
		p.livestreamFactory = overrides.Livestream
	}
}

// NewPipeline initializes a new Pipeline with the specified options.
func NewPipeline(ctx context.Context, opts *NewPipelineOptions) (*Pipeline, error) {
	ctx, cancel := context.WithCancel(ctx)

	// Millisecond timestamp plus a short random suffix keeps IDs unique even
	// when multiple pipelines start within the same millisecond.
	ID := fmt.Sprintf("pipeline_%d_%s", time.Now().UTC().UnixMilli(), randomSuffix())

	pipeline := &Pipeline{
		ID:                 ID,
		ctx:                ctx,
		cancel:             cancel,
		Wg:                 &sync.WaitGroup{},
		stopMtx:            &sync.Mutex{},
		stopState:          stateRunning,
		stopDone:           make(chan struct{}),
		NewPipelineOptions: opts,

		displayFactory:    defaultDisplayFactory,
		recorderFactory:   defaultRecorderFactory,
		uploaderFactory:   defaultUploaderFactory,
		livestreamFactory: defaultLivestreamFactory,
	}

	if opts.DisplayFactory != nil {
		pipeline.displayFactory = opts.DisplayFactory
	}

	if opts.RecorderFactory != nil {
		pipeline.recorderFactory = opts.RecorderFactory
	}

	if opts.UploaderFactory != nil {
		pipeline.uploaderFactory = opts.UploaderFactory
	}

	if opts.LivestreamFactory != nil {
		pipeline.livestreamFactory = opts.LivestreamFactory
	}

	pipeline.resolveFactories()

	return pipeline, nil
}

// Start runs the staged bring-up: display -> recorder -> cloud upload session
// -> optional livestream. Any failure triggers a rollback of exactly the
// resources that were created so far, in reverse order, and the error is
// returned so the caller never registers a half-built pipeline.
func (p *Pipeline) Start() (startErr error) {
	defer func() {
		if r := recover(); r != nil {
			log.Println("Recovered from panic during pipeline start", p.ID, r)
			p.rollbackAfterStartFailure()
			startErr = fmt.Errorf("panic while starting pipeline %s: %v", p.ID, r)
		}
	}()

	if err := p.setupDisplay(); err != nil {
		p.rollbackAfterStartFailure()
		return err
	}

	if err := p.setupRecording(); err != nil {
		p.rollbackAfterStartFailure()
		return err
	}

	if err := p.setupLivestream(); err != nil {
		p.rollbackAfterStartFailure()
		return err
	}

	return nil
}

// setupDisplay: sets up the virtual display, audio sink and browser.
func (p *Pipeline) setupDisplay() error {
	d, err := p.displayFactory(p)
	if err != nil {
		return fmt.Errorf("error Creating Display: %w", err)
	}

	// Register the display before launching anything so a failure part-way
	// through (e.g. Pulse or Chrome failing after Xvfb is up) is still
	// reachable by the rollback and no virtual display is leaked.
	p.Display = d

	if err := d.LaunchXvfb(); err != nil {
		return fmt.Errorf("error Launching XVFB: %w", err)
	}

	if err := d.LaunchPulseSink(); err != nil {
		return fmt.Errorf("error Launching Pulse Sink: %w", err)
	}

	if err := d.LaunchChrome(p.RecordUrl); err != nil {
		return fmt.Errorf("error Launching Chrome: %w", err)
	}

	return nil
}

// setupRecording: starts the recorder, opens the cloud multipart upload session
// and launches the background upload loop.
func (p *Pipeline) setupRecording() error {
	rec, err := p.recorderFactory(p, p.Display)
	if err != nil {
		return fmt.Errorf("error Creating Recorder: %w", err)
	}

	// Register before starting so a recorder that fails to launch its
	// process is still closed once during rollback.
	p.Recorder = rec

	if err := rec.StartRecording(); err != nil {
		return fmt.Errorf("error Starting Recording: %w", err)
	}

	// The multipart upload session is created inside the uploader factory.
	// If it fails there is no session to abort — only the recorder and the
	// display need rolling back.
	upl, err := p.uploaderFactory(p, rec)
	if err != nil {
		return fmt.Errorf("error Creating Uploader: %w", err)
	}

	p.Uploader = upl

	p.Wg.Add(1)

	go func() {
		defer p.Wg.Done()

		if err := upl.Start(); err != nil {
			log.Println("Error Starting Uploader", err)
		}
	}()

	return nil
}

// setupLivestream: sets up the optional push stream. A pipeline without a
// stream URL simply skips this stage.
func (p *Pipeline) setupLivestream() error {
	if p.StreamUrl == "" {
		return nil
	}

	l, err := p.livestreamFactory(p, p.Display)
	if err != nil {
		return fmt.Errorf("error Creating Livestream: %w", err)
	}

	p.Livestream = l

	if err := l.StartStream(); err != nil {
		return fmt.Errorf("error Starting Livestream: %w", err)
	}

	return nil
}

// rollbackAfterStartFailure releases, in the correct dependency order, every
// resource that the failed Start managed to create. Each level is guarded so a
// missing resource (the stage that failed) is skipped, and teardown errors are
// logged but do not prevent the remaining levels from running.
func (p *Pipeline) rollbackAfterStartFailure() {
	defer func() {
		if r := recover(); r != nil {
			log.Println("Recovered from panic during start-failure rollback", p.ID, r)
		}
	}()

	// Cancel first so the recorder/livestream context watchers wake up. The
	// component Close calls below are idempotent (sync.Once), so a watcher
	// racing an explicit Close simply shares the same shutdown.
	p.cancel()

	// The livestream can only exist if its stage started successfully.
	if p.Livestream != nil {
		if err := p.Livestream.Close(); err != nil {
			log.Printf("Rollback: failed to close livestream for %s: %v\n", p.ID, err)
		}
	}

	// Stop the recorder before touching the uploader. The recorder's stdout
	// feeds the uploader's read loop; closing the process ends that loop with
	// EOF, which is the precondition for the uploader's WaitGroup to drain.
	// Reversing this order would make Abort wait on a read that never ends.
	if p.Recorder != nil {
		if err := p.Recorder.Close(); err != nil {
			log.Printf("Rollback: failed to close recorder for %s: %v\n", p.ID, err)
		}
	}

	// The read loop has now ended and in-flight part uploads can settle, so
	// aborting the multipart session cannot deadlock. If the uploader stage
	// never ran, the session was never created and there is nothing to abort.
	if p.Uploader != nil {
		if err := p.Uploader.Abort(); err != nil {
			log.Printf("Rollback: failed to abort uploader for %s: %v\n", p.ID, err)
		}
	}

	if p.Display != nil {
		// Display.Close schedules Xvfb/Pulse teardown on the pipeline Wg.
		p.Display.Close()
	}

	// Wait for every background goroutine (upload loop, display teardown and
	// the recorder/livestream context-cancellation watchers) to finish so the
	// rollback returns only after all resources are actually reclaimed.
	p.Wg.Wait()

	// Mark the pipeline terminal: its resources are gone, so any later Stop
	// must be a no-op returning ErrPipelineAlreadyStopped rather than
	// re-running teardown against already-closed components.
	p.stopMtx.Lock()
	if p.stopState == stateRunning {
		p.stopState = stateStopped
		p.stopErr = errors.New("pipeline failed to start and was rolled back")
		close(p.stopDone)
	}
	p.stopMtx.Unlock()

	log.Println("Start-failure rollback completed for", p.ID)
}

// Stop performs the single-flight teardown of the pipeline.
//
// The first caller for an ID runs the teardown and records its result. Callers
// arriving while the teardown is in progress block until it finishes and then
// receive the exact same response/error. Any call after the teardown completed
// gets ErrPipelineAlreadyStopped without touching the resources again.
func (p *Pipeline) Stop() (*cloud.CloudUploadPartCompleted, error) {
	p.stopMtx.Lock()

	switch p.stopState {
	case stateStopped:
		p.stopMtx.Unlock()
		return nil, ErrPipelineAlreadyStopped
	case stateStopping:
		done := p.stopDone
		p.stopMtx.Unlock()

		log.Println("Pipeline stop already in progress, waiting for shared result", p.ID)
		<-done

		return p.stopResp, p.stopErr
	default:
		p.stopState = stateStopping
		p.stopMtx.Unlock()
	}

	resp, err := p.teardown()

	p.stopMtx.Lock()
	p.stopResp = resp
	p.stopErr = err
	p.stopState = stateStopped
	close(p.stopDone)
	p.stopMtx.Unlock()

	return resp, err
}

// teardown runs the actual one-time shutdown: cancel contexts, stop the
// recording and optional stream so the recording output ends, wait for the
// uploader to drain every part, then commit the merge. A merge or upload
// failure surfaces as an error — the recording URL is never fabricated.
func (p *Pipeline) teardown() (*cloud.CloudUploadPartCompleted, error) {
	log.Println("Stopping Pipeline...", p.ID)

	p.cancel()

	if p.Livestream != nil {
		if err := p.Livestream.Close(); err != nil {
			log.Printf("Error closing livestream for %s: %v\n", p.ID, err)
		}
	}

	if p.Recorder != nil {
		if err := p.Recorder.Close(); err != nil {
			log.Printf("Error closing recorder for %s: %v\n", p.ID, err)
		}
	}

	// The recorder process stopping closes its stdout, ending the uploader's
	// read loop. Stop waits for all part uploads before attempting the merge
	// and returns an explicit error (after aborting the session) on failure.
	resp, err := p.Uploader.Stop()
	if err != nil {
		return nil, fmt.Errorf("error Stopping Uploader: %w", err)
	}

	if resp == nil || resp.Recording_Url == nil {
		return nil, errors.New("uploader completed without a recording URL")
	}

	if p.Display != nil {
		p.Display.Close()
	}

	p.Wg.Wait()

	log.Println("Pipeline Stopped", p.ID)

	return resp, nil
}
