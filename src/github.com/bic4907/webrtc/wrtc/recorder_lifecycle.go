package wrtc

import (
	"sync"

	"github.com/pion/rtp"
)

// recorderLifecycle wraps a storage adapter with the session-level lifecycle
// guarantees every broadcaster recording needs:
//
//   - Start runs at most once, lazily on the first packet. A Start failure
//     marks the recorder failed and every later push is rejected; no packet
//     can ever reach an adapter that did not start.
//   - Close runs the adapter close at most once, no matter how many sources
//     (timeout, disconnect, duplicate session replacement) trigger it.
//   - After Close (or a failed Start), all pushes fail with ErrRecorderClosed
//     and are dropped before touching the adapter writer.
//
// The wrapper holds a single mutex for the whole lifecycle so Start, Close
// and concurrent pushes from the audio/video goroutines observe one coherent
// state. Recording writes go to a file via buffered I/O, so the coarse lock
// keeps reasoning simple without meaningful throughput loss.
type recorderLifecycle struct {
	mu sync.Mutex

	adapter Recorder

	started   bool
	startErr  error
	closed    bool
	closeOnce sync.Once
	closeErr  error
}

func newRecorderLifecycle(adapter Recorder) *recorderLifecycle {
	return &recorderLifecycle{adapter: adapter}
}

// Start eagerly opens the adapter. It is normally invoked lazily through
// ensureStarted on the first push, but tests may call it directly to verify
// startup-failure handling.
func (r *recorderLifecycle) Start() error {
	if !r.ensureStarted() {
		r.mu.Lock()
		err := r.startErr
		r.mu.Unlock()
		if err != nil {
			return err
		}
		return ErrRecorderClosed
	}
	return nil
}

// ensureStarted lazily starts the adapter exactly once. It returns false when
// the recorder is closed or failed to start.
func (r *recorderLifecycle) ensureStarted() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return false
	}
	if r.started {
		return r.startErr == nil
	}

	r.started = true
	if err := r.adapter.Start(); err != nil {
		r.startErr = err
		// A half-initialized adapter must not linger: close whatever may
		// have been opened and seal the recorder so no later packet lands.
		r.closed = true
		_ = r.adapter.Close()
		return false
	}
	return true
}

func (r *recorderLifecycle) PushOpus(packet *rtp.Packet) error {
	if !r.ensureStarted() {
		return ErrRecorderClosed
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRecorderClosed
	}
	return r.adapter.PushOpus(packet)
}

func (r *recorderLifecycle) PushVP8(packet *rtp.Packet) error {
	if !r.ensureStarted() {
		return ErrRecorderClosed
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRecorderClosed
	}
	return r.adapter.PushVP8(packet)
}

func (r *recorderLifecycle) Close() error {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		defer r.mu.Unlock()

		r.closed = true
		// Only an adapter that started successfully has storage to finalize.
		// A never-started or failed-start recorder has nothing to close.
		if r.started && r.startErr == nil {
			r.closeErr = r.adapter.Close()
		}
	})
	return r.closeErr
}

func (r *recorderLifecycle) Closed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}
