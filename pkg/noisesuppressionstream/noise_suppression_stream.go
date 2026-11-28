// Package noisesuppressionstream adapts a frame-oriented NoiseSuppression
// processor to a streaming io.Reader interface.
//
// The stream runs two background goroutines:
//
//   - a reader loop that pulls bytes from the upstream io.Reader into a
//     bounded, frame-agnostic input queue;
//   - a processing loop that accumulates exactly one denoiser frame at a
//     time, suppresses the noise on it and enqueues the processed frame into
//     a bounded output queue that Read drains.
//
// Both queues are bounded, so a slow consumer applies real backpressure: the
// processing loop blocks on the output queue, which in turn blocks the reader
// loop on the input queue, which makes the upstream Read calls stop. No frame
// is ever dropped and no loop ever spins waiting for space.
package noisesuppressionstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/xaionaro-go/audio/pkg/noisesuppression"
	"github.com/xaionaro-go/observability"
)

// NoiseSuppressionStream is an io.Reader that emits the noise-suppressed PCM
// stream produced from an upstream io.Reader.
//
// The stream terminates exactly once, and the termination reason is stable:
// after the first terminal Read (returning io.EOF, the upstream error or the
// context error), every subsequent Read returns the very same reason.
type NoiseSuppressionStream struct {
	noisesuppression.NoiseSuppression

	frameSize int

	// inputCh delivers raw bytes read from the upstream reader to the
	// processing loop. It is closed by the reader loop when the upstream is
	// exhausted or failed.
	inputCh chan []byte
	// outputCh delivers processed bytes (whole frames, plus at most one
	// shortened tail frame) to Read. It is closed exactly once, after the
	// processing loop has terminated.
	outputCh chan []byte

	// readCtx is cancelled when the caller cancels the context passed to the
	// constructor (or when the stream terminates). It unblocks every internal
	// channel wait.
	readCtx    context.Context
	cancelFunc context.CancelFunc

	terminateOnce sync.Once
	// reasonLocker guards terminalReason and upstreamError. The lock is only
	// ever held for trivial pointer reads/writes, never while blocking, so it
	// cannot deadlock.
	reasonLocker sync.RWMutex
	// terminalReason is the single, immutable reason why the stream ended.
	// It is published together with the closure of doneCh and never changes
	// afterwards.
	terminalReason error
	// upstreamError is a failure reported by the upstream reader, recorded
	// before inputCh is closed. The processing loop drains the queue first
	// and then promotes it to the terminal reason.
	upstreamError error
	// doneCh is closed together with the publication of terminalReason.
	doneCh chan struct{}

	// pending holds bytes already dequeued from outputCh but not yet consumed
	// by Read. It is only touched by Read, which the io.Reader contract does
	// not require to be safe for concurrent use.
	pending []byte
	// reasonSurfaced flips to true once Read has returned the terminal reason.
	// From that point on every Read repeats the same reason instead of
	// returning more data, guaranteeing a stable, non-oscillating ending. Only
	// touched by Read, so it needs no synchronization.
	reasonSurfaced bool
}

var _ io.Reader = (*NoiseSuppressionStream)(nil)

// NewNoiseSuppressionStream wraps input with the given noise suppressor.
//
// inputBufferSize and outputBufferSize bound the amount of PCM bytes that may
// be buffered before the upstream reader (respectively the downstream
// consumer) experiences backpressure. Values smaller than one denoiser frame
// are rounded up to one frame.
func NewNoiseSuppressionStream(
	ctx context.Context,
	input io.Reader,
	noiseSuppression noisesuppression.NoiseSuppression,
	inputBufferSize uint,
	outputBufferSize uint,
) (*NoiseSuppressionStream, error) {
	encoding, err := noiseSuppression.Encoding(context.Background())
	if err != nil {
		return nil, fmt.Errorf("unable to get the encoding of the noise suppression: %w", err)
	}
	channels, err := noiseSuppression.Channels(context.Background())
	if err != nil {
		return nil, fmt.Errorf("unable to get the amount of channels of the noise suppression: %w", err)
	}
	if encoding.BytesPerSample() == 0 {
		return nil, fmt.Errorf("the noise suppression reported an invalid encoding: %v", encoding)
	}
	if channels == 0 {
		return nil, fmt.Errorf("the noise suppression reported an invalid channel count: %d", channels)
	}

	frameSize := int(noiseSuppression.ChunkSize())
	if frameSize <= 0 {
		return nil, fmt.Errorf("the noise suppression reported an invalid frame size: %d", frameSize)
	}

	readCtx, cancelFunc := context.WithCancel(ctx)
	s := &NoiseSuppressionStream{
		NoiseSuppression: noiseSuppression,
		frameSize:        frameSize,
		inputCh:          make(chan []byte, bufferChunks(inputBufferSize, frameSize)),
		outputCh:         make(chan []byte, bufferChunks(outputBufferSize, frameSize)),
		readCtx:          readCtx,
		cancelFunc:       cancelFunc,
		doneCh:           make(chan struct{}),
	}

	observability.Go(readCtx, func(_ context.Context) {
		s.readerLoop(readCtx, input)
	})
	observability.Go(readCtx, func(ctx context.Context) {
		s.processingLoop(ctx)
	})
	observability.Go(readCtx, func(ctx context.Context) {
		// Publish cancellation immediately, even if the reader loop is stuck
		// inside an upstream Read that cannot be interrupted and therefore
		// cannot close inputCh. terminate() is first-wins, so a natural EOF
		// or an upstream/suppressor error that was recorded first is
		// preserved; Read still drains outputCh before honoring doneCh.
		<-readCtx.Done()
		s.terminate(readCtx.Err())
	})
	return s, nil
}

// bufferChunks converts a byte-sized buffer limit into the number of
// frame-sized channel slots needed to hold at least that many bytes, with a
// minimum of one slot so that progress is always possible.
func bufferChunks(bufferSize uint, frameSize int) int {
	if int64(bufferSize) <= int64(frameSize) {
		return 1
	}
	return (int(bufferSize) + frameSize - 1) / frameSize
}

// terminate records the single terminal reason of the stream and releases all
// waiters. It is safe to call concurrently and repeatedly; only the first call
// has an effect, so the termination reason can never oscillate between EOF and
// an error.
func (s *NoiseSuppressionStream) terminate(reason error) {
	if reason == nil {
		reason = io.EOF
	}
	s.terminateOnce.Do(func() {
		s.reasonLocker.Lock()
		s.terminalReason = reason
		s.reasonLocker.Unlock()
		close(s.doneCh)
		// Note: the internal context is deliberately NOT cancelled here for
		// natural/upstream termination. Cancelling it would make the
		// processing loop stop draining the already-queued input and output
		// (truncating buffered audio). Only an explicit caller cancellation
		// cancels readCtx; terminate() only publishes the reason and wakes up
		// blocked Read calls via doneCh.
	})
}

// waitForTerminalReason blocks until the termination reason is published and
// then returns it. All Read-side accesses go through here, which makes the
// publication visible (the mutex provides the happens-before edge) even when
// the output queue was closed an instant before the reason was recorded.
func (s *NoiseSuppressionStream) waitForTerminalReason() error {
	<-s.doneCh
	s.reasonLocker.RLock()
	defer s.reasonLocker.RUnlock()
	return s.terminalReason
}

// readerLoop pumps bytes from the upstream reader into the bounded input
// queue. A full queue blocks here, which means backpressure propagates all the
// way back to the upstream Read calls. On exit it closes the input queue and,
// when the upstream failed, stores the upstream error. It never publishes the
// terminal reason itself: the processing loop owns termination so that it can
// drain every queued byte first and only then report the reason.
func (s *NoiseSuppressionStream) readerLoop(ctx context.Context, input io.Reader) {
	var upstreamErr error
	defer func() {
		close(s.inputCh)
		if upstreamErr != nil {
			// Published before inputCh is observed closed, so the processing
			// loop always sees the error after it has drained the queue.
			s.storeUpstreamError(upstreamErr)
		}
	}()

	// One read buffer reused across iterations: every enqueued chunk is an
	// independent copy, fully consumed before the next Read overwrites it.
	readBuf := make([]byte, 64*1024)
	for {
		// Do not start another upstream Read after cancellation: otherwise a
		// blocking upstream reader could keep this goroutine alive forever.
		if err := ctx.Err(); err != nil {
			upstreamErr = ctx.Err()
			return
		}

		n, err := input.Read(readBuf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, readBuf[:n])
			select {
			case s.inputCh <- chunk:
			case <-ctx.Done():
				upstreamErr = ctx.Err()
				return
			}
		}
		if err != nil {
			// io.EOF is the normal end of the upstream and must not become the
			// terminal reason yet: the processor still has queued frames to
			// emit. Any other error is stored for the processor to surface
			// verbatim after draining.
			if !errors.Is(err, io.EOF) {
				upstreamErr = err
			}
			return
		}
		if n < 0 {
			// Defensive: io.Reader forbids negative counts, but never trust
			// an arbitrary implementation.
			upstreamErr = fmt.Errorf("the upstream reader returned a negative byte count: %d", n)
			return
		}
	}
}

// storeUpstreamError records an upstream failure without terminating the
// stream. The processing loop consults it once the input queue is fully
// drained.
func (s *NoiseSuppressionStream) storeUpstreamError(err error) {
	s.reasonLocker.Lock()
	defer s.reasonLocker.Unlock()
	if s.upstreamError == nil {
		s.upstreamError = err
	}
}

func (s *NoiseSuppressionStream) getUpstreamError() error {
	s.reasonLocker.RLock()
	defer s.reasonLocker.RUnlock()
	return s.upstreamError
}

// processingLoop turns the unstructured byte stream from inputCh into
// frame-sized suppressor calls. It guarantees that:
//
//   - every full frame is processed exactly once and delivered in order;
//   - a partial trailing frame is zero-padded to a full frame, processed, and
//     only the bytes corresponding to real input are emitted (the tail is
//     neither silently dropped nor does the suppressor see an out-of-bounds
//     or undersized slice);
//   - all data produced before the terminal reason is reachable by Read
//     before that reason is returned.
func (s *NoiseSuppressionStream) processingLoop(ctx context.Context) {
	frameSize := s.frameSize
	frame := make([]byte, frameSize)
	out := make([]byte, frameSize)
	held := 0

	// terminalReason is the reason this loop is about to return. The deferred
	// shutdown publishes exactly this value (io.EOF when everything completed
	// naturally), so the result cannot depend on subtle ordering between
	// terminate() calls and context cancellation.
	var terminalReason error

	// deliver enqueues one processed chunk into the bounded output queue.
	// When the queue is full it blocks until the consumer frees a slot — this
	// is the backpressure edge that ultimately stops the upstream reads. A
	// blocked delivery is still interrupted promptly by caller cancellation.
	deliver := func(chunk []byte) bool {
		select {
		case s.outputCh <- chunk:
			return true
		case <-ctx.Done():
			return false
		}
	}

	// processFrame suppresses exactly one full frame held in frame. It
	// returns the suppressor error verbatim, or ctx.Err() when delivery was
	// aborted by cancellation.
	processFrame := func() error {
		if _, err := s.NoiseSuppression.SuppressNoise(ctx, frame, out); err != nil {
			return fmt.Errorf("unable to noise-suppress a frame: %w", err)
		}
		processed := make([]byte, frameSize)
		copy(processed, out)
		if !deliver(processed) {
			return ctx.Err()
		}
		return nil
	}

	// waitForInput returns the next queued chunk. open=false means the input
	// queue was closed (the upstream ended); cancelled=true means the caller
	// cancelled while the queue was open and empty. On a cancellation wake-up
	// any chunk that is already buffered is preferred, so data that reached
	// the queue is processed rather than skipped. A closed-and-empty queue is
	// reported as open=false even when the context is also done, which keeps
	// the natural drain/termination ordering intact.
	waitForInput := func() (chunk []byte, open bool, cancelled bool) {
		select {
		case c, ok := <-s.inputCh:
			return c, ok, false
		case <-ctx.Done():
			select {
			case c, ok := <-s.inputCh:
				return c, ok, false
			default:
				return nil, false, true
			}
		}
	}

	defer func() {
		// Close the output queue first: a closed channel still yields every
		// buffered chunk, so Read can fully drain it. Then publish the reason
		// via doneCh. Read never returns the terminal reason until it has
		// observed the closed queue, hence the reason is always published
		// (and visible through waitForTerminalReason) before it is used.
		close(s.outputCh)
		// A nil reason means natural completion; terminate() turns it into
		// io.EOF. Upstream/suppressor errors and caller cancellation were
		// assigned to terminalReason on their respective paths.
		s.terminate(terminalReason)
		// Release the cancellation watcher (and any goroutine still blocked
		// on a readCtx select) on every shutdown path, including natural EOF.
		s.cancelFunc()
	}()

	for {
		chunk, open, cancelled := waitForInput()
		if cancelled {
			// The caller cancelled and no input remains buffered. Stop at
			// once; whole frames already delivered stay in outputCh.
			terminalReason = ctx.Err()
			return
		}
		if !open {
			break
		}
		for len(chunk) > 0 {
			m := copy(frame[held:], chunk)
			held += m
			chunk = chunk[m:]
			if held < frameSize {
				continue
			}
			if err := processFrame(); err != nil {
				terminalReason = err
				return
			}
			held = 0
		}
	}

	// The input queue is closed and fully drained. Resolve the terminal
	// reason in order of precedence:
	//   1. caller cancellation (the only thing that cancels readCtx);
	//   2. a failure of the suppressor, already assigned to terminalReason;
	//   3. an upstream error recorded by the reader loop;
	//   4. io.EOF for a clean natural completion.
	cancelled := ctx.Err() != nil
	upstreamErr := s.getUpstreamError()

	// A partial tail frame is real, already-received data and must never be
	// silently dropped. Process it even when an upstream error is pending
	// (the error is then reported after the tail); only caller cancellation
	// or a suppressor failure short-circuit it.
	if !cancelled && terminalReason == nil && held > 0 {
		// Zero the padding area explicitly: frame[:held] holds the real tail
		// samples, frame[held:] must not contain stale bytes from an earlier
		// frame.
		for i := held; i < frameSize; i++ {
			frame[i] = 0
		}
		if _, err := s.NoiseSuppression.SuppressNoise(ctx, frame, out); err != nil {
			terminalReason = fmt.Errorf("unable to noise-suppress the tail frame: %w", err)
		} else {
			// Emit only the bytes backed by real input bytes.
			tail := make([]byte, held)
			copy(tail, out[:held])
			if !deliver(tail) {
				cancelled = true
			}
		}
	}

	if terminalReason == nil {
		switch {
		case cancelled:
			terminalReason = ctx.Err()
		case upstreamErr != nil:
			terminalReason = upstreamErr
		}
		// A nil reason means natural completion; the deferred terminate()
		// turns it into io.EOF.
	}
}

// Read implements io.Reader. It returns processed PCM bytes as long as any are
// available, and blocks otherwise until either more bytes are produced or the
// stream terminates. Once terminated, Read first flushes every buffered output
// chunk and then repeatedly returns the same immutable terminal reason.
func (s *NoiseSuppressionStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		// Standard io.Reader convention: never return a meaningful result
		// into a zero-length buffer.
		return 0, nil
	}

	// Once the terminal reason has been returned once, keep returning it:
	// this is what makes the ending deterministic across repeated reads
	// (never data, then EOF, then an error).
	if s.reasonSurfaced {
		return 0, s.waitForTerminalReason()
	}

	if len(s.pending) > 0 {
		n := copy(p, s.pending)
		s.pending = s.pending[n:]
		return n, nil
	}

	for {
		select {
		case chunk, ok := <-s.outputCh:
			if !ok {
				// The queue is closed and fully drained by us: the reason was
				// published right after the close. Block until it is visible,
				// which also serializes against a concurrent terminate().
				return s.surfaceReason()
			}
			return s.deliverTo(chunk, p), nil
		case <-s.doneCh:
			// Termination was requested. Prefer any chunk that is already
			// queued, so buffered data is never skipped. Otherwise return the
			// terminal reason: doneCh being closed is the definitive
			// termination signal even when the processor is still unwinding
			// (e.g. stuck in an uninterruptible upstream Read), so we must
			// not re-block here.
			select {
			case chunk, ok := <-s.outputCh:
				if !ok {
					return s.surfaceReason()
				}
				return s.deliverTo(chunk, p), nil
			default:
				return s.surfaceReason()
			}
		}
	}
}

// surfaceReason returns the terminal reason and records that it has been
// surfaced so all subsequent Read calls repeat it.
func (s *NoiseSuppressionStream) surfaceReason() (int, error) {
	s.reasonSurfaced = true
	return 0, s.waitForTerminalReason()
}

// deliverTo copies a processed chunk into p, retaining the remainder in
// pending for the next Read when p is smaller than the chunk.
func (s *NoiseSuppressionStream) deliverTo(chunk, p []byte) int {
	n := copy(p, chunk)
	if n < len(chunk) {
		s.pending = chunk[n:]
	}
	return n
}
