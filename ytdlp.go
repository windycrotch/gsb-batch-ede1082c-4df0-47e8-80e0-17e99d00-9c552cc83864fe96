package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

const (
	// drainTimeout bounds how long one side waits for the other to finish
	// naturally after a clean exit, before forcibly terminating it.
	drainTimeout = 5 * time.Second
	// reapTimeout is a belt-and-braces upper bound for Close() to wait on the
	// watcher goroutine. Process kills themselves are near-instant.
	reapTimeout = 10 * time.Second
	// maxStderrCapture limits how much stderr is retained per process for
	// diagnostic error messages.
	maxStderrCapture = 4096
)

// YtDlp wraps yt-dlp binary execution.
type YtDlp struct {
	Path   string
	FFmpeg string
	// Env is passed to both child processes when the role-specific
	// YtEnv / FFEnv slices are nil. nil means inherit the current environment.
	Env   []string
	YtEnv []string
	FFEnv []string
}

// StreamResult holds the streaming output and process management for a single
// on-demand playback. Its lifecycle is bound to the two child processes: once
// Close returns, both have been terminated and reaped. Close is safe to call
// repeatedly and concurrently; only the first call performs cleanup.
type StreamResult struct {
	Stdout io.ReadCloser

	ytdlpCmd  *exec.Cmd
	ffmpegCmd *exec.Cmd

	// ctx is the per-request child context; parentCtx is the context the
	// caller passed in. The parent state distinguishes a request-side
	// cancellation from a process failing on its own.
	ctx       context.Context
	parentCtx context.Context
	cancel    context.CancelFunc

	ytdlpStderr  *cappedBuffer
	ffmpegStderr *cappedBuffer

	// ytdlpFail / ffmpegFail hold a non-zero exit error only when the process
	// produced it on its own (before any teardown we initiated). They are
	// captured inside the reaper at Wait time, so later cancellation cannot
	// rewrite the verdict.
	ytdlpFail  error
	ffmpegFail error

	// closing is closed by Close to signal explicit request teardown. Reapers
	// abort their grace windows on it, but it does not change how a natural
	// non-zero exit is classified.
	closing chan struct{}
	// forceKilled is closed when teardown explicitly kills the chain. A process
	// still alive at that moment exits because of us, not as an upstream failure.
	forceKilled chan struct{}

	// done is closed once both processes have been waited on (reaped).
	done chan struct{}
	// closeOnce makes the public Close() cleanup run at most once.
	closeOnce sync.Once
	// killOnce serializes kill requests from Close() or the watcher.
	killOnce sync.Once

	ytdlpErr  error
	ffmpegErr error
}

// Stream starts yt-dlp piped to ffmpeg and returns a reader for the MP3 stream.
// The returned StreamResult owns both processes; the caller must call Close()
// when done (it is safe and idempotent to do so multiple times).
func (y *YtDlp) Stream(ctx context.Context, url string) (*StreamResult, error) {
	childCtx, cancel := context.WithCancel(ctx)

	ytdlpCmd := exec.CommandContext(childCtx, y.Path,
		"-f", "bestaudio[ext=m4a]/bestaudio",
		"--no-part",
		"--no-playlist",
		"--quiet",
		"--no-warnings",
		"-o", "-",
		url,
	)

	ffmpegPath := y.FFmpeg
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	ffmpegCmd := exec.CommandContext(childCtx, ffmpegPath,
		"-i", "pipe:0",
		"-f", "mp3",
		"-acodec", "libmp3lame",
		"-ab", "128k",
		"-ar", "44100",
		"-ac", "2",
		"-",
	)

	if len(y.YtEnv) > 0 {
		ytdlpCmd.Env = y.YtEnv
	} else {
		ytdlpCmd.Env = y.Env
	}
	if len(y.FFEnv) > 0 {
		ffmpegCmd.Env = y.FFEnv
	} else {
		ffmpegCmd.Env = y.Env
	}

	ytdlpStderr := &cappedBuffer{max: maxStderrCapture}
	ffmpegStderr := &cappedBuffer{max: maxStderrCapture}
	ytdlpCmd.Stderr = ytdlpStderr
	ffmpegCmd.Stderr = ffmpegStderr

	// Wire yt-dlp's stdout directly to ffmpeg's stdin. Letting os/exec own the
	// pipe handle (rather than pumping through StdinPipe ourselves) gives
	// correct EOF propagation on every platform and avoids truncating data under
	// concurrent load.
	ytdlpStdout, err := ytdlpCmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	ffmpegCmd.Stdin = ytdlpStdout

	ffmpegStdout, err := ffmpegCmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}

	if err := ytdlpCmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	if err := ffmpegCmd.Start(); err != nil {
		// yt-dlp is already running; make sure it does not leak.
		_ = killProcess(ytdlpCmd)
		_ = ytdlpCmd.Wait()
		cancel()
		return nil, err
	}
	// Both children have inherited the pipe. Close the parent's copy of the
	// read end so ffmpeg is its sole holder: when yt-dlp (the sole writer)
	// exits, ffmpeg then observes stdin EOF promptly on every platform — on
	// Windows a lingering parent handle otherwise delays EOF and makes the
	// drain timeout fire on every clean run.
	if closer, ok := ytdlpStdout.(io.Closer); ok {
		_ = closer.Close()
	}

	result := &StreamResult{
		ytdlpCmd:     ytdlpCmd,
		ffmpegCmd:    ffmpegCmd,
		ctx:          childCtx,
		parentCtx:    ctx,
		cancel:       cancel,
		ytdlpStderr:  ytdlpStderr,
		ffmpegStderr: ffmpegStderr,
		closing:      make(chan struct{}),
		forceKilled:  make(chan struct{}),
		done:         make(chan struct{}),
	}
	// Reading reaches EOF only once both processes are reaped, so a caller
	// draining Stdout never observes a transient state where a process has
	// exited but its failure has not yet been classified.
	result.Stdout = &eofAfterReaped{pipe: ffmpegStdout, result: result}

	go result.watch()

	return result, nil
}

// eofAfterReaped wraps ffmpeg's stdout pipe so that, after the underlying pipe
// is drained, Read waits until the watcher has reaped and classified both
// processes before returning io.EOF.
type eofAfterReaped struct {
	pipe    io.ReadCloser
	result  *StreamResult
	drained bool
}

func (e *eofAfterReaped) Read(p []byte) (int, error) {
	n, err := e.pipe.Read(p)
	if err == io.EOF && !e.drained {
		e.drained = true
		e.result.Wait()
	}
	return n, err
}

func (e *eofAfterReaped) Close() error { return e.pipe.Close() }

// watch is the single owner of cmd.Wait() for both processes. It reaps every
// process no matter which side exits first and signals completion on done.
func (s *StreamResult) watch() {
	defer close(s.done)

	// Each channel is closed by its reaper goroutine once that process's Wait
	// has returned. Using channels (rather than reading ProcessState across
	// goroutines) avoids a data race with os/exec writing ProcessState.
	ytdlpReaped := make(chan struct{})
	ffmpegReaped := make(chan struct{})

	var waitWG sync.WaitGroup
	waitWG.Add(2)

	go func() {
		defer waitWG.Done()

		err := s.ytdlpCmd.Wait()
		s.ytdlpErr = err
		s.ytdlpFail = s.classifyExit(err, "yt-dlp", s.ytdlpStderr)
		// Signal reaping immediately (not via defer): the peer's grace wait
		// depends on this, and a deferred close after that wait would deadlock.
		close(ytdlpReaped)

		if s.teardownRequested() || err != nil {
			// Cancellation or a producer failure: stop the chain at once.
			s.killPeer()
			return
		}
		// Clean producer exit: let ffmpeg drain the rest and end on its own.
		s.waitForPeerOrTimeout(ffmpegReaped)
	}()

	go func() {
		defer waitWG.Done()

		err := s.ffmpegCmd.Wait()
		s.ffmpegErr = err
		s.ffmpegFail = s.classifyExit(err, "ffmpeg", s.ffmpegStderr)
		close(ffmpegReaped)

		if s.teardownRequested() || err != nil {
			// Cancellation or a consumer failure: nobody reads the pipe anymore.
			s.killPeer()
			return
		}
		// Clean consumer exit: give the producer room to finish naturally
		// rather than turning a healthy run into a non-zero exit.
		s.waitForPeerOrTimeout(ytdlpReaped)
	}()

	waitWG.Wait()
}

// teardownRequested reports whether Close or the request context has asked for
// the chain to stop.
func (s *StreamResult) teardownRequested() bool {
	select {
	case <-s.closing:
		return true
	default:
	}
	return s.ctx.Err() != nil
}

// classifyExit decides whether a Wait error is a genuine upstream failure. It
// must run immediately after Wait while the context state still reflects why
// the process ended: a request cancellation or an explicit force-kill means the
// non-zero status was induced by us and is not reported.
func (s *StreamResult) classifyExit(waitErr error, name string, stderr *cappedBuffer) error {
	if waitErr == nil {
		return nil
	}
	if s.parentCtx != nil && s.parentCtx.Err() != nil {
		return nil
	}
	if s.ctx != nil && s.ctx.Err() != nil {
		return nil
	}
	select {
	case <-s.forceKilled:
		return nil
	default:
	}
	if errors.Is(waitErr, context.Canceled) || errors.Is(waitErr, context.DeadlineExceeded) {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return fmt.Errorf("%s exited: %w%s", name, waitErr, stderrSuffix(stderr))
	}
	return nil
}

// waitForPeerOrTimeout blocks until the peer process's reaper signals
// completion, teardown is requested, or the drain timeout elapses — after which
// the peer is force-killed (its reaper then still runs to completion).
func (s *StreamResult) waitForPeerOrTimeout(peerReaped <-chan struct{}) {
	select {
	case <-peerReaped:
	case <-s.closing:
		s.killPeer()
	case <-s.ctx.Done():
		s.killPeer()
	case <-time.After(drainTimeout):
		s.killPeer()
	}
}

// killPeer forcibly terminates whichever processes are still alive. The
// sync.Once means the watcher and Close() can race without double-killing. It
// does not cancel the per-request context, so a genuinely non-zero upstream
// exit stays distinguishable from request teardown.
func (s *StreamResult) killPeer() {
	s.killOnce.Do(func() {
		_ = killProcess(s.ytdlpCmd)
		_ = killProcess(s.ffmpegCmd)
	})
}

// Close terminates and reaps both processes. It is safe to call concurrently
// and any number of times: cleanup runs exactly once and never panics. The
// returned error describes an upstream process failure that occurred on its own;
// non-zero exits induced by teardown are excluded.
func (s *StreamResult) Close() error {
	s.closeOnce.Do(func() {
		if s.closing != nil {
			close(s.closing)
		}
		if s.forceKilled != nil {
			close(s.forceKilled)
		}
		s.killPeer()

		if s.done == nil {
			if s.cancel != nil {
				s.cancel()
			}
			return
		}
		// Block until both processes are reaped and classified, with a safety
		// bound so shutdown can never wait forever.
		select {
		case <-s.done:
		case <-time.After(reapTimeout):
		}
		if s.cancel != nil {
			s.cancel()
		}
	})
	return s.UpstreamErr()
}

// Done returns a channel closed once both processes have been reaped.
func (s *StreamResult) Done() <-chan struct{} { return s.done }

// Wait blocks until both processes have been reaped.
func (s *StreamResult) Wait() {
	if s.done == nil {
		return
	}
	<-s.done
}

// YtDlpProcess returns the running yt-dlp process handle, or nil.
func (s *StreamResult) YtDlpProcess() *exec.Cmd { return s.ytdlpCmd }

// FFmpegProcess returns the running ffmpeg process handle, or nil.
func (s *StreamResult) FFmpegProcess() *exec.Cmd { return s.ffmpegCmd }

// UpstreamErr returns the combined non-zero exit status of the upstream
// processes when they failed on their own. Non-zero exits caused by request
// cancellation or chain teardown are excluded (the verdict was captured at Wait
// time in classifyExit).
func (s *StreamResult) UpstreamErr() error {
	return errors.Join(s.ytdlpFail, s.ffmpegFail)
}

func stderrSuffix(buf *cappedBuffer) string {
	if buf == nil || buf.Len() == 0 {
		return ""
	}
	return ": " + buf.String()
}

// killProcess terminates a command's process if it has been started. A process
// that already exited yields a benign error (Unix: ESRCH; Windows: "access
// denied"/already-finished); those are ignored because reaping, not the kill
// itself, guarantees cleanup.
func killProcess(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	if err := cmd.Process.Kill(); err != nil {
		if errors.Is(err, os.ErrProcessDone) || isBenignKillError(err) {
			return nil
		}
		return err
	}
	return nil
}

// cappedBuffer is a thread-safe buffer that retains only the first max bytes
// written to it, suitable for capturing bounded diagnostic stderr output.
type cappedBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.max > 0 && len(c.buf) < c.max {
		room := c.max - len(c.buf)
		if room > len(p) {
			room = len(p)
		}
		c.buf = append(c.buf, p[:room]...)
	}
	return len(p), nil
}

func (c *cappedBuffer) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.buf)
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(bytes.TrimSpace(c.buf))
}
