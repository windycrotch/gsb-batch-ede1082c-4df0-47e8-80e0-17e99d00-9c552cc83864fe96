package noisesuppressionstream_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/xaionaro-go/audio/pkg/audio"
	"github.com/xaionaro-go/audio/pkg/noisesuppression"
	"github.com/xaionaro-go/audio/pkg/noisesuppressionstream"
)

// fakeSuppressor is a deterministic NoiseSuppression implementation used in
// tests. It transforms every input byte x into x+1, which makes the expected
// output derivable byte-by-byte and lets the tests verify that no frame is
// reordered or dropped.
type fakeSuppressor struct {
	frameSize uint
	channels  audio.Channel
	encoding  audio.Encoding

	locker       sync.Mutex
	callCount    int
	lastInputLen int
	failEvery    int // when > 0, every failEvery-th call fails
	failErr      error
	blockCh      chan struct{} // when non-nil, each call blocks until it is closed
	enteredCh    chan struct{} // when non-nil, closed once a call enters the block
	enteredOnce  sync.Once
	calls        []int // input length of every processed call
}

var _ noisesuppression.NoiseSuppression = (*fakeSuppressor)(nil)

func newFakeSuppressor(frameSize uint) *fakeSuppressor {
	return &fakeSuppressor{
		frameSize: frameSize,
		channels:  1,
		encoding: audio.EncodingPCM{
			PCMFormat:  audio.PCMFormatS16LE,
			SampleRate: 48000,
		},
		failErr: errors.New("fake suppressor failure"),
	}
}

func (f *fakeSuppressor) Close() error { return nil }

func (f *fakeSuppressor) Encoding(context.Context) (audio.Encoding, error) {
	return f.encoding, nil
}

func (f *fakeSuppressor) Channels(context.Context) (audio.Channel, error) {
	return f.channels, nil
}

func (f *fakeSuppressor) ChunkSize() uint { return f.frameSize }

func (f *fakeSuppressor) SuppressNoise(ctx context.Context, input, output []byte) (float64, error) {
	if f.blockCh != nil {
		if f.enteredCh != nil {
			f.enteredOnce.Do(func() { close(f.enteredCh) })
		}
		select {
		case <-f.blockCh:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}

	f.locker.Lock()
	f.callCount++
	f.calls = append(f.calls, len(input))
	f.lastInputLen = len(input)
	failNow := f.failEvery > 0 && f.callCount%f.failEvery == 0
	err := f.failErr
	f.locker.Unlock()

	if failNow {
		return 0, err
	}
	if len(input) != len(output) {
		return 0, fmt.Errorf("fake: input/output length mismatch %d != %d", len(input), len(output))
	}
	for i := range input {
		output[i] = input[i] + 1
	}
	return 1, nil
}

func (f *fakeSuppressor) callsSnapshot() []int {
	f.locker.Lock()
	defer f.locker.Unlock()
	out := make([]int, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *fakeSuppressor) stats() (calls int, lastInputLen int) {
	f.locker.Lock()
	defer f.locker.Unlock()
	return f.callCount, f.lastInputLen
}

func (f *fakeSuppressor) callCountSnapshot() int {
	calls, _ := f.stats()
	return calls
}

// scriptedReader returns scripted chunks and optionally blocks on a gate or
// the context, giving tests full control over upstream timing and errors.
type scriptedReader struct {
	chunks [][]byte
	gate   chan struct{} // when non-nil, every Read blocks on it first
	err    error         // returned together with the final chunk (or alone)
	pos    int
	reads  int
	locker sync.Mutex
}

func (r *scriptedReader) Read(p []byte) (int, error) {
	if r.gate != nil {
		<-r.gate
	}
	r.locker.Lock()
	defer r.locker.Unlock()
	r.reads++
	if r.pos >= len(r.chunks) {
		if r.err != nil {
			return 0, r.err
		}
		return 0, io.EOF
	}
	n := copy(p, r.chunks[r.pos])
	r.pos++
	var err error
	if r.pos == len(r.chunks) {
		err = r.err // io.EOF or a synthetic error after the last chunk
		if err == nil {
			err = io.EOF
		}
	}
	return n, err
}

func (r *scriptedReader) readCount() int {
	r.locker.Lock()
	defer r.locker.Unlock()
	return r.reads
}

// expect reads the whole stream and asserts on its terminal reason.
func drain(t *testing.T, r io.Reader, bufSize int) ([]byte, error) {
	t.Helper()
	var got []byte
	buf := make([]byte, bufSize)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			got = append(got, buf[:n]...)
		}
		if err != nil {
			return got, err
		}
		if n == 0 {
			t.Fatalf("Read returned (0, nil): the stream would block forever")
		}
	}
}

func transformed(in []byte) []byte {
	out := make([]byte, len(in))
	for i, b := range in {
		out[i] = b + 1
	}
	return out
}

func makeInput(n int) []byte {
	in := make([]byte, n)
	for i := range in {
		in[i] = byte(i%251 + 1) // avoid zero bytes so padding is observable
	}
	return in
}

// TestNormalEOFExactFrames: an input that is an exact multiple of the frame
// size must be delivered fully, transformed, followed by io.EOF.
func TestNormalEOFExactFrames(t *testing.T) {
	const frameSize = 16
	input := makeInput(7 * frameSize)
	supp := newFakeSuppressor(frameSize)

	stream, err := noisesuppressionstream.NewNoiseSuppressionStream(
		context.Background(), bytes.NewReader(input), supp, frameSize*2, frameSize*2,
	)
	if err != nil {
		t.Fatalf("constructor error: %v", err)
	}

	// Read with a deliberately odd buffer size to exercise pending handling.
	got, reason := drain(t, stream, 7)
	if !errors.Is(reason, io.EOF) {
		t.Fatalf("expected io.EOF, got: %v", reason)
	}
	if !bytes.Equal(got, transformed(input)) {
		t.Fatalf("output mismatch: got %d bytes, want %d", len(got), len(input))
	}

	calls := supp.callsSnapshot()
	if len(calls) != 7 {
		t.Fatalf("expected 7 suppressor calls, got %d: %v", len(calls), calls)
	}
	for _, c := range calls {
		if c != frameSize {
			t.Fatalf("every call must receive exactly one frame of %d bytes, got %d", frameSize, c)
		}
	}

	// The terminal reason must be stable across repeated reads.
	for i := 0; i < 3; i++ {
		n, err := stream.Read(make([]byte, frameSize))
		if n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("repeated read %d: got (%d, %v), want (0, io.EOF)", i, n, err)
		}
	}
}

// TestNormalEOFShortTail: an input whose length is not a multiple of the frame
// size must have its tail zero-padded, processed and truncated back to the
// real length — neither silently dropped nor read out of bounds.
func TestNormalEOFShortTail(t *testing.T) {
	const frameSize = 16
	const tail = 5
	input := makeInput(3*frameSize + tail)
	supp := newFakeSuppressor(frameSize)

	stream, err := noisesuppressionstream.NewNoiseSuppressionStream(
		context.Background(), bytes.NewReader(input), supp, frameSize, frameSize,
	)
	if err != nil {
		t.Fatalf("constructor error: %v", err)
	}

	got, reason := drain(t, stream, frameSize+3)
	if !errors.Is(reason, io.EOF) {
		t.Fatalf("expected io.EOF, got: %v", reason)
	}
	if len(got) != len(input) {
		t.Fatalf("expected %d output bytes (no tail drop), got %d", len(input), len(got))
	}
	// Full frames must be the exact transform of the input; the tail bytes
	// are the transform of the zero-padded frame, truncated to the tail size.
	wantHead := transformed(input[:3*frameSize])
	if !bytes.Equal(got[:3*frameSize], wantHead) {
		t.Fatalf("full-frame output mismatch")
	}

	// Re-run the tail handling with the same rule to derive the expected
	// tail output: input tail followed by zero padding, then +1, truncated.
	padded := make([]byte, frameSize)
	copy(padded, input[3*frameSize:])
	wantTail := transformed(padded)[:tail]
	if !bytes.Equal(got[3*frameSize:], wantTail) {
		t.Fatalf("tail output mismatch: got %v, want %v", got[3*frameSize:], wantTail)
	}

	calls := supp.callsSnapshot()
	wantCalls := []int{frameSize, frameSize, frameSize, frameSize}
	if fmt.Sprint(calls) != fmt.Sprint(wantCalls) {
		t.Fatalf("expected 4 full-frame suppressor calls (last one padded), got %v", calls)
	}
}

// TestUpstreamError: an upstream error must reach the downstream verbatim
// (wrapped), never as a hang or as io.EOF.
func TestUpstreamError(t *testing.T) {
	const frameSize = 8
	upstreamErr := errors.New("upstream exploded")
	input := makeInput(2*frameSize + 3)
	reader := &scriptedReader{
		chunks: [][]byte{input[:frameSize+2], input[frameSize+2:]},
		err:    upstreamErr,
	}
	supp := newFakeSuppressor(frameSize)

	stream, err := noisesuppressionstream.NewNoiseSuppressionStream(
		context.Background(), reader, supp, frameSize, frameSize,
	)
	if err != nil {
		t.Fatalf("constructor error: %v", err)
	}

	got, reason := drain(t, stream, 5)
	if !errors.Is(reason, upstreamErr) {
		t.Fatalf("expected the upstream error, got: %v", reason)
	}
	if !bytes.Equal(got, transformed(input)) {
		t.Fatalf("data produced before the error must be delivered fully: got %d bytes, want %d", len(got), len(input))
	}

	// Repeated reads keep returning the same error — never io.EOF afterwards.
	for i := 0; i < 3; i++ {
		n, err := stream.Read(make([]byte, frameSize))
		if n != 0 || !errors.Is(err, upstreamErr) {
			t.Fatalf("repeated read %d: got (%d, %v), want (0, upstream error)", i, n, err)
		}
	}
}

// TestSuppressorError: a denoiser failure terminates the stream with that
// error, and the reason is stable on repeated reads.
func TestSuppressorError(t *testing.T) {
	const frameSize = 8
	input := makeInput(5 * frameSize)
	supp := newFakeSuppressor(frameSize)
	supp.failEvery = 2 // second frame fails

	stream, err := noisesuppressionstream.NewNoiseSuppressionStream(
		context.Background(), bytes.NewReader(input), supp, frameSize*3, frameSize*3,
	)
	if err != nil {
		t.Fatalf("constructor error: %v", err)
	}

	got, reason := drain(t, stream, frameSize)
	if !errors.Is(reason, supp.failErr) {
		t.Fatalf("expected the suppressor error, got: %v", reason)
	}
	// Exactly one frame was processed before the failing call.
	if len(got) != frameSize {
		t.Fatalf("expected %d bytes before the failure, got %d", frameSize, len(got))
	}
	if !bytes.Equal(got, transformed(input[:frameSize])) {
		t.Fatalf("the frame produced before the failure is corrupted")
	}
	for i := 0; i < 2; i++ {
		n, err := stream.Read(make([]byte, frameSize))
		if n != 0 || !errors.Is(err, supp.failErr) {
			t.Fatalf("repeated read %d: got (%d, %v), want the suppressor error", i, n, err)
		}
	}
}

// TestSlowConsumerBackpressure: a consumer that reads slower than production
// must not lose frames, and the backpressure must reach the upstream reader
// (its Read calls stop while the consumer is stalled).
func TestSlowConsumerBackpressure(t *testing.T) {
	const frameSize = 16
	// One slot each: the smallest possible buffering, maximum backpressure.
	supp := newFakeSuppressor(frameSize)
	gate := make(chan struct{})
	reader := &scriptedReader{gate: gate}

	// Produce many more frames than the whole pipeline can buffer.
	const totalFrames = 40
	chunks := make([][]byte, totalFrames)
	for i := range chunks {
		chunks[i] = make([]byte, frameSize)
		base := byte(i*7 + 1)
		for j := range chunks[i] {
			chunks[i][j] = base
		}
	}
	reader.chunks = chunks

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := noisesuppressionstream.NewNoiseSuppressionStream(ctx, reader, supp, frameSize, frameSize)
	if err != nil {
		t.Fatalf("constructor error: %v", err)
	}
	close(gate)

	// Phase 1: let the pipeline fill, then observe that the stalled consumer
	// (nobody is reading) freezes both the suppressor and the upstream reader.
	time.Sleep(50 * time.Millisecond)
	readsBefore := reader.readCount()
	suppBefore, _ := supp.stats()
	// While nobody drains the output queue, the number of upstream reads and
	// suppressor calls must stop growing: the pressure is real.
	time.Sleep(80 * time.Millisecond)
	readsAfter := reader.readCount()
	suppAfter, _ := supp.stats()
	if readsAfter != readsBefore {
		t.Fatalf("upstream kept reading under a stalled consumer: %d -> %d reads", readsBefore, readsAfter)
	}
	if suppAfter != suppBefore {
		t.Fatalf("suppressor kept processing under a stalled consumer: %d -> %d calls", suppBefore, suppAfter)
	}

	// Phase 2: drain with tiny 1-byte buffers. Nothing may be lost.
	got, reason := drain(t, stream, 1)
	if !errors.Is(reason, io.EOF) {
		t.Fatalf("expected io.EOF, got: %v", reason)
	}
	if len(got) != totalFrames*frameSize {
		t.Fatalf("frame loss under backpressure: got %d bytes, want %d", len(got), totalFrames*frameSize)
	}
	// Verify per-frame ordering/contents against the transform rule.
	for f := 0; f < totalFrames; f++ {
		frame := got[f*frameSize : (f+1)*frameSize]
		want := chunks[f][0] + 1
		for _, b := range frame {
			if b != want {
				t.Fatalf("frame %d corrupted or reordered: got byte %d, want %d", f, b, want)
			}
		}
	}
}

// TestContextCancellationBlocksOutput: cancelling while the stream is blocked
// on a full output queue must unblock it promptly; already queued data is
// delivered first, then the context error, and the reason never changes.
func TestContextCancellationBlocksOutput(t *testing.T) {
	const frameSize = 8
	supp := newFakeSuppressor(frameSize)
	reader := &scriptedReader{
		chunks: [][]byte{makeInput(4 * frameSize)},
	}

	ctx, cancel := context.WithCancel(context.Background())
	stream, err := noisesuppressionstream.NewNoiseSuppressionStream(ctx, reader, supp, frameSize*4, frameSize)
	if err != nil {
		t.Fatalf("constructor error: %v", err)
	}

	// Wait until at least one frame is buffered, then cancel without draining.
	deadline := time.Now().Add(2 * time.Second)
	for supp.callCountSnapshot() == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if supp.callCountSnapshot() == 0 {
		t.Fatalf("the processing loop never produced a frame")
	}
	cancel()

	got, reason := drain(t, stream, 3)
	if !errors.Is(reason, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", reason)
	}
	if len(got) == 0 {
		t.Fatalf("frames already produced before cancellation must still be delivered")
	}
	if len(got)%frameSize != 0 {
		t.Fatalf("delivered data must consist of whole frames, got %d bytes", len(got))
	}
	if !bytes.Equal(got, transformed(makeInput(len(got)))) {
		t.Fatalf("delivered frames are corrupted")
	}
	for i := 0; i < 3; i++ {
		n, err := stream.Read(make([]byte, frameSize))
		if n != 0 || !errors.Is(err, context.Canceled) {
			t.Fatalf("repeated read %d after cancel: got (%d, %v), want (0, context.Canceled)", i, n, err)
		}
	}
}

// TestContextCancellationIdle: cancelling while the stream is waiting for more
// upstream data must unblock a blocked Read quickly.
func TestContextCancellationIdle(t *testing.T) {
	const frameSize = 8
	supp := newFakeSuppressor(frameSize)
	gate := make(chan struct{}) // never closed: the upstream Read blocks forever
	reader := &scriptedReader{gate: gate}

	ctx, cancel := context.WithCancel(context.Background())
	stream, err := noisesuppressionstream.NewNoiseSuppressionStream(ctx, reader, supp, frameSize, frameSize)
	if err != nil {
		t.Fatalf("constructor error: %v", err)
	}

	readDone := make(chan error, 1)
	go func() {
		_, err := stream.Read(make([]byte, frameSize))
		readDone <- err
	}()

	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case err := <-readDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from blocked Read, got: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("blocked Read did not unblock after cancellation")
	}

	// The same reason on every subsequent read — no EOF/error oscillation.
	for i := 0; i < 3; i++ {
		n, err := stream.Read(make([]byte, frameSize))
		if n != 0 || !errors.Is(err, context.Canceled) {
			t.Fatalf("repeated read %d: got (%d, %v), want (0, context.Canceled)", i, n, err)
		}
	}
}

// TestCancellationDoesNotLosePendingTail: cancelling after the upstream ended
// but while a partial tail is still buffered must not corrupt the stream; the
// final reason is consistent.
func TestCancellationRaceWithEOF(t *testing.T) {
	const frameSize = 12
	// Repeat the race many times: the output bytes and the terminal reason
	// must be stable across runs.
	for iter := 0; iter < 20; iter++ {
		input := makeInput(2*frameSize + 4)
		supp := newFakeSuppressor(frameSize)
		ctx, cancel := context.WithCancel(context.Background())

		stream, err := noisesuppressionstream.NewNoiseSuppressionStream(
			ctx, bytes.NewReader(input), supp, frameSize*2, frameSize,
		)
		if err != nil {
			t.Fatalf("constructor error: %v", err)
		}
		// Cancel immediately and race it against the natural EOF path.
		cancel()

		got, reason := drain(t, stream, 5)
		switch {
		case errors.Is(reason, io.EOF):
			// If the stream finished naturally, every byte must be present.
			if len(got) != len(input) || !bytes.Equal(got, transformed(input)) {
				t.Fatalf("iteration %d: EOF path lost data: %d/%d bytes", iter, len(got), len(input))
			}
		case errors.Is(reason, context.Canceled):
			// If cancellation won, the delivered prefix must be a prefix of
			// the fully transformed output and frame-aligned.
			want := transformed(input)
			if len(got) > len(want) || !bytes.Equal(got, want[:len(got)]) {
				t.Fatalf("iteration %d: cancelled path delivered corrupted bytes", iter)
			}
			if len(got)%frameSize != 0 {
				t.Fatalf("iteration %d: delivered %d bytes, not frame-aligned", iter, len(got))
			}
		default:
			t.Fatalf("iteration %d: unexpected reason: %v", iter, reason)
		}

		// Whatever the reason, it must stay identical on repeated reads.
		for i := 0; i < 2; i++ {
			n, err := stream.Read(make([]byte, frameSize))
			if n != 0 || !errors.Is(err, reason) {
				t.Fatalf("iteration %d repeated read %d: got (%d, %v), want the same reason %v", iter, i, n, err, reason)
			}
		}
	}
}

// TestTinyReadBuffersNoSpin: downstream buffers smaller than one frame must be
// filled correctly across many reads without any data loss; a no-data period
// must block rather than busy-loop. All reads are issued by a single goroutine,
// as required by the io.Reader contract.
func TestTinyReadBuffersNoSpin(t *testing.T) {
	const frameSize = 20
	input := makeInput(6*frameSize + 7)
	supp := newFakeSuppressor(frameSize)
	gate := make(chan struct{})
	reader := &scriptedReader{
		chunks: [][]byte{input[:3*frameSize+1], input[3*frameSize+1:]},
		gate:   gate,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := noisesuppressionstream.NewNoiseSuppressionStream(ctx, reader, supp, frameSize, frameSize)
	if err != nil {
		t.Fatalf("constructor error: %v", err)
	}

	// A single reader goroutine owns every Read. Its first read must block
	// while the upstream gate is closed (no spinning, no premature EOF).
	type readResult struct {
		n      int
		b      byte
		err    error
		rest   []byte
		reason error
	}
	resultCh := make(chan readResult, 1)
	go func() {
		first := make([]byte, 1)
		n, err := stream.Read(first)
		if err != nil {
			resultCh <- readResult{err: err}
			return
		}
		rest, reason := drain(t, stream, 1)
		resultCh <- readResult{n: n, b: first[0], rest: rest, reason: reason}
	}()

	select {
	case res := <-resultCh:
		t.Fatalf("Read returned while the upstream was blocked: %+v", res)
	case <-time.After(40 * time.Millisecond):
	}
	close(gate)

	var res readResult
	select {
	case res = <-resultCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("the reader did not finish after the upstream was unblocked")
	}
	if res.err != nil {
		t.Fatalf("first read failed: %v", res.err)
	}
	if !errors.Is(res.reason, io.EOF) {
		t.Fatalf("expected io.EOF, got: %v", res.reason)
	}
	got := append([]byte{res.b}, res.rest...)
	if len(got) != len(input) {
		t.Fatalf("data loss with 1-byte buffers: got %d, want %d", len(got), len(input))
	}
	// The tail handling makes the last `tail` bytes differ from a plain
	// transform; check the full-frame prefix strictly and lengths overall.
	if !bytes.Equal(got[:6*frameSize], transformed(input[:6*frameSize])) {
		t.Fatalf("full-frame prefix corrupted with 1-byte reads")
	}
}

// TestZeroLengthRead: a zero-length buffer must return (0, nil) and never
// consume data or terminate the stream.
func TestZeroLengthRead(t *testing.T) {
	const frameSize = 8
	input := makeInput(frameSize)
	supp := newFakeSuppressor(frameSize)
	stream, err := noisesuppressionstream.NewNoiseSuppressionStream(
		context.Background(), bytes.NewReader(input), supp, frameSize, frameSize,
	)
	if err != nil {
		t.Fatalf("constructor error: %v", err)
	}
	n, err := stream.Read(nil)
	if n != 0 || err != nil {
		t.Fatalf("Read(nil) = (%d, %v), want (0, nil)", n, err)
	}
	got, reason := drain(t, stream, frameSize)
	if !errors.Is(reason, io.EOF) || !bytes.Equal(got, transformed(input)) {
		t.Fatalf("stream state corrupted by a zero-length read: %d bytes, reason %v", len(got), reason)
	}
}

// TestGoroutinesExit: after termination no background goroutines of this
// package may remain (apart from an upstream reader blocked inside its own
// Read, which is the caller's responsibility to unblock).
func TestGoroutinesExit(t *testing.T) {
	const frameSize = 8
	supp := newFakeSuppressor(frameSize)

	before := runtime.NumGoroutine()
	stream, err := noisesuppressionstream.NewNoiseSuppressionStream(
		context.Background(), bytes.NewReader(makeInput(3*frameSize+2)), supp, frameSize, frameSize,
	)
	if err != nil {
		t.Fatalf("constructor error: %v", err)
	}
	if _, err := drain(t, stream, frameSize); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF, got: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if runtime.NumGoroutine() > before {
		t.Fatalf("%d goroutine(s) leaked after stream termination", runtime.NumGoroutine()-before)
	}
}

// TestIdleCancelLifecycleNoLeak: after cancelling an idle stream whose upstream
// Read is blocked, the internal processing/watcher goroutines must exit at once
// (only the uninterruptible upstream Read may linger). Once the upstream is
// released, every goroutine must be gone and the terminal reason stay stable.
func TestIdleCancelLifecycleNoLeak(t *testing.T) {
	const frameSize = 8
	supp := newFakeSuppressor(frameSize)
	gate := make(chan struct{})
	reader := &scriptedReader{gate: gate}

	ctx, cancel := context.WithCancel(context.Background())
	before := runtime.NumGoroutine()
	stream, err := noisesuppressionstream.NewNoiseSuppressionStream(ctx, reader, supp, frameSize, frameSize)
	if err != nil {
		t.Fatalf("constructor error: %v", err)
	}

	readDone := make(chan error, 1)
	go func() {
		_, e := stream.Read(make([]byte, frameSize))
		readDone <- e
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case err := <-readDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("blocked Read did not unblock after cancellation")
	}

	// Release the upstream so its blocked Read returns; all stream goroutines
	// must then terminate.
	close(gate)
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if runtime.NumGoroutine() > before {
		t.Fatalf("%d goroutine(s) leaked after the upstream unblocked", runtime.NumGoroutine()-before)
	}

	// The reason remains stable for the lifetime of the stream.
	for i := 0; i < 3; i++ {
		n, err := stream.Read(make([]byte, frameSize))
		if n != 0 || !errors.Is(err, context.Canceled) {
			t.Fatalf("repeated read %d: got (%d, %v), want context.Canceled", i, n, err)
		}
	}
}

// TestDeterministicAcrossRuns: the full pipeline over frame-aligned input must
// produce byte-identical output on repeated independent runs.
func TestDeterministicAcrossRuns(t *testing.T) {
	const frameSize = 13
	input := makeInput(10*frameSize + 3)

	var first []byte
	for run := 0; run < 5; run++ {
		supp := newFakeSuppressor(frameSize)
		stream, err := noisesuppressionstream.NewNoiseSuppressionStream(
			context.Background(), bytes.NewReader(append([]byte(nil), input...)), supp, frameSize*3, frameSize*2,
		)
		if err != nil {
			t.Fatalf("constructor error: %v", err)
		}
		got, reason := drain(t, stream, 6)
		if !errors.Is(reason, io.EOF) {
			t.Fatalf("run %d: expected io.EOF, got %v", run, reason)
		}
		if first == nil {
			first = got
			continue
		}
		if !bytes.Equal(got, first) {
			t.Fatalf("run %d output differs from the first run", run)
		}
	}
}

// TestCancellationWhileSuppressorBlocked: when a denoiser call is in flight
// and honors its context, cancelling the stream must unblock it and surface
// context.Canceled to the downstream without hanging.
func TestCancellationWhileSuppressorBlocked(t *testing.T) {
	const frameSize = 8
	supp := newFakeSuppressor(frameSize)
	supp.blockCh = make(chan struct{}) // every SuppressNoise call blocks here
	supp.enteredCh = make(chan struct{})
	reader := &scriptedReader{
		chunks: [][]byte{makeInput(3 * frameSize)},
	}

	ctx, cancel := context.WithCancel(context.Background())
	stream, err := noisesuppressionstream.NewNoiseSuppressionStream(ctx, reader, supp, frameSize*2, frameSize)
	if err != nil {
		t.Fatalf("constructor error: %v", err)
	}

	// Wait until the processing loop is actually stuck inside the call.
	select {
	case <-supp.enteredCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("the suppressor was never invoked")
	}

	readDone := make(chan error, 1)
	go func() {
		_, err := stream.Read(make([]byte, frameSize))
		readDone <- err
	}()

	cancel()
	select {
	case err := <-readDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Read did not unblock when the suppressor call was cancelled")
	}

	// Repeated reads keep returning the same reason.
	for i := 0; i < 2; i++ {
		n, err := stream.Read(make([]byte, frameSize))
		if n != 0 || !errors.Is(err, context.Canceled) {
			t.Fatalf("repeated read %d: got (%d, %v), want context.Canceled", i, n, err)
		}
	}
}

// TestShortTailSuppressCallShape: the padded tail must be presented to the
// suppressor as a full, in-bounds frame, and only the real tail length must be
// emitted — verified across several tail lengths and byte buffer sizes.
func TestShortTailSuppressCallShape(t *testing.T) {
	const frameSize = 10
	for _, tail := range []int{1, 3, 7, frameSize - 1} {
		for _, bufSize := range []int{1, 3, frameSize, frameSize + 5} {
			input := makeInput(2*frameSize + tail)
			supp := newFakeSuppressor(frameSize)
			stream, err := noisesuppressionstream.NewNoiseSuppressionStream(
				context.Background(), bytes.NewReader(input), supp, frameSize*2, frameSize,
			)
			if err != nil {
				t.Fatalf("constructor error: %v", err)
			}
			got, reason := drain(t, stream, bufSize)
			if !errors.Is(reason, io.EOF) {
				t.Fatalf("tail=%d buf=%d: expected io.EOF, got %v", tail, bufSize, reason)
			}
			if len(got) != len(input) {
				t.Fatalf("tail=%d buf=%d: length %d != %d", tail, bufSize, len(got), len(input))
			}
			// Every suppressor call must have received exactly one full frame;
			// the final call is the zero-padded tail frame.
			calls := supp.callsSnapshot()
			if len(calls) != 3 {
				t.Fatalf("tail=%d: expected 3 full-frame calls, got %v", tail, calls)
			}
			for _, c := range calls {
				if c != frameSize {
					t.Fatalf("tail=%d: suppressor got a non-frame length %d", tail, c)
				}
			}
		}
	}
}

// TestReadAfterEOFNeverReturnsData: once EOF has been returned, no later Read
// can return bytes even if (due to scheduling) a chunk is still pending.
func TestReadAfterEOFNeverReturnsData(t *testing.T) {
	const frameSize = 8
	input := makeInput(2 * frameSize)
	supp := newFakeSuppressor(frameSize)
	stream, err := noisesuppressionstream.NewNoiseSuppressionStream(
		context.Background(), bytes.NewReader(input), supp, frameSize, frameSize,
	)
	if err != nil {
		t.Fatalf("constructor error: %v", err)
	}
	got, reason := drain(t, stream, frameSize)
	if !errors.Is(reason, io.EOF) || !bytes.Equal(got, transformed(input)) {
		t.Fatalf("unexpected initial drain: %d bytes, reason %v", len(got), reason)
	}
	for i := 0; i < 5; i++ {
		n, err := stream.Read(make([]byte, frameSize))
		if n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("post-EOF read %d returned (%d, %v)", i, n, err)
		}
	}
}
