package player

import (
	"sync"

	"github.com/dhulihan/grump/library"
)

// MockAudioPlayer is a deterministic AudioPlayer for tests. It records every
// controller it hands out so tests can assert that exactly one is alive (not
// stopped) at a time.
type MockAudioPlayer struct {
	mu          sync.Mutex
	played      []string
	controllers []*MockAudioController
	failWith    error
	playState   func(track library.Track) PlayState
}

// NewMockAudioPlayer --
func NewMockAudioPlayer() *MockAudioPlayer {
	return &MockAudioPlayer{}
}

// Play a track and return a controller that lets you perform changes to a running track.
func (bmp *MockAudioPlayer) Play(track library.Track, repeat bool) (AudioController, error) {
	bmp.mu.Lock()
	defer bmp.mu.Unlock()

	if bmp.failWith != nil {
		return nil, bmp.failWith
	}

	c := &MockAudioController{path: track.Path, playing: true}
	if bmp.playState != nil {
		c.state = bmp.playState(track)
	}
	bmp.played = append(bmp.played, track.Path)
	bmp.controllers = append(bmp.controllers, c)
	return c, nil
}

// FailWith makes every subsequent Play call return err.
func (bmp *MockAudioPlayer) FailWith(err error) {
	bmp.mu.Lock()
	defer bmp.mu.Unlock()
	bmp.failWith = err
}

// SetPlayState installs a callback that produces the state each new controller
// reports from PlayState.
func (bmp *MockAudioPlayer) SetPlayState(fn func(track library.Track) PlayState) {
	bmp.mu.Lock()
	defer bmp.mu.Unlock()
	bmp.playState = fn
}

// PlayedPaths returns the paths passed to Play, in call order.
func (bmp *MockAudioPlayer) PlayedPaths() []string {
	bmp.mu.Lock()
	defer bmp.mu.Unlock()
	return append([]string(nil), bmp.played...)
}

// Controllers returns every controller handed out, in call order.
func (bmp *MockAudioPlayer) Controllers() []*MockAudioController {
	bmp.mu.Lock()
	defer bmp.mu.Unlock()
	return append([]*MockAudioController(nil), bmp.controllers...)
}

// LiveControllers returns the controllers that have not been stopped.
func (bmp *MockAudioPlayer) LiveControllers() []*MockAudioController {
	var live []*MockAudioController
	for _, c := range bmp.Controllers() {
		if !c.Stopped() {
			live = append(live, c)
		}
	}
	return live
}

// LastController returns the most recently created controller, or nil.
func (bmp *MockAudioPlayer) LastController() *MockAudioController {
	bmp.mu.Lock()
	defer bmp.mu.Unlock()
	if len(bmp.controllers) == 0 {
		return nil
	}
	return bmp.controllers[len(bmp.controllers)-1]
}

type MockAudioController struct {
	mu        sync.Mutex
	path      string
	playing   bool
	paused    bool
	stopped   bool
	stopCount int
	seekCount int
	state     PlayState
	stateErr  error
}

func (p *MockAudioController) Paused() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.paused
}

func (p *MockAudioController) PauseToggle() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.paused = !p.paused
	return p.paused
}

func (p *MockAudioController) PlayState() (PlayState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stateErr != nil {
		return PlayState{}, p.stateErr
	}
	if p.stopped {
		return PlayState{Finished: true}, nil
	}
	return p.state, nil
}

func (p *MockAudioController) SeekForward() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seekCount++
	return nil
}

func (p *MockAudioController) SeekBackward() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seekCount++
	return nil
}

func (p *MockAudioController) SpeedUp()    {}
func (p *MockAudioController) SpeedDown()  {}
func (p *MockAudioController) VolumeUp()   {}
func (p *MockAudioController) VolumeDown() {}

func (p *MockAudioController) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	p.stopCount++
}

// Stopped reports whether Stop has been called.
func (p *MockAudioController) Stopped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopped
}

// StopCount returns how many times Stop was called.
func (p *MockAudioController) StopCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopCount
}

// Path returns the path this controller was created for.
func (p *MockAudioController) Path() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.path
}

// SetFinished makes PlayState report the track as finished.
func (p *MockAudioController) SetFinished(finished bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state.Finished = finished
}
