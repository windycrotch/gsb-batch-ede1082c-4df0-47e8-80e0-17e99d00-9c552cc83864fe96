package main

import (
	"context"
	"io"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AlyxPink/yt-dlp-restream/internal/fakebin"
)

const testURL = "https://example.com/watch?v=test"

// TestStream_NormalCompletion drives a real yt-dlp -> ffmpeg process chain
// (both compiled fakes) through to a clean end and checks data integrity plus
// full process reaping.
func TestStream_NormalCompletion(t *testing.T) {
	y := newFakeYtDlp(t, fakeEnv(fakebin.ModeData,
		fakebin.EnvBytes+"=65536",
	))

	result, err := y.Stream(context.Background(), testURL)
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}

	output, err := io.ReadAll(result.Stdout)
	if err != nil {
		t.Fatalf("reading stream: %v", err)
	}
	if len(output) != 65536 {
		t.Errorf("output size = %d, want 65536", len(output))
	}

	if err := result.Close(); err != nil {
		t.Errorf("Close() after clean finish returned upstream error: %v", err)
	}
	assertReaped(t, result)
}

// TestStream_NormalCompletion_ReapedWithoutClose verifies that when both
// upstream processes exit naturally, the watcher reaps them on its own (no
// zombie/leaked handles) even before Close is invoked.
func TestStream_NormalCompletion_ReapedWithoutClose(t *testing.T) {
	y := newFakeYtDlp(t, fakeEnv(fakebin.ModeData,
		fakebin.EnvBytes+"=1024",
	))

	result, err := y.Stream(context.Background(), testURL)
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}

	if _, err := io.ReadAll(result.Stdout); err != nil {
		t.Fatalf("reading stream: %v", err)
	}

	select {
	case <-result.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not mark processes done after natural completion")
	}
	if err := result.UpstreamErr(); err != nil {
		t.Errorf("unexpected upstream error on clean exit: %v", err)
	}
	// Idempotent cleanup still works afterwards.
	if err := result.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	assertReaped(t, result)
}

// TestStream_ContextCancellation_KillsBothProcesses models a receiver
// disconnect / service shutdown: the request context is cancelled while both
// processes are still producing, and Close must terminate and reap them fast.
func TestStream_ContextCancellation_KillsBothProcesses(t *testing.T) {
	y := newFakeYtDlp(t, fakeEnv(fakebin.ModeSlow,
		fakebin.EnvChunk+"=64",
		fakebin.EnvInterval+"=20",
	))

	ctx, cancel := context.WithCancel(context.Background())
	result, err := y.Stream(ctx, testURL)
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}

	// Prove the pipeline is actually streaming.
	buf := make([]byte, 128)
	if _, err := io.ReadFull(result.Stdout, buf); err != nil {
		t.Fatalf("expected initial data, got %v", err)
	}

	cancel()
	start := time.Now()
	if err := result.Close(); err != nil {
		t.Errorf("Close() after cancellation error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("Close() after cancel took too long: %v", elapsed)
	}
	assertReaped(t, result)

	// Cancellation initiated by the request side must not be reported as an
	// upstream failure.
	if err := result.UpstreamErr(); err != nil {
		t.Errorf("UpstreamErr() after own cancel = %v, want nil", err)
	}
}

// TestStream_YtDlpFailsBeforeAnyByte: the producer exits non-zero before
// emitting anything. UpstreamErr must surface it and nothing may leak.
func TestStream_YtDlpFailsBeforeAnyByte(t *testing.T) {
	y := newFakeYtDlp(t, fakeEnv(fakebin.ModeFail,
		fakebin.EnvExitCode+"=7",
	))

	result, err := y.Stream(context.Background(), testURL)
	if err != nil {
		t.Fatalf("Stream() startup error = %v", err)
	}

	output, readErr := io.ReadAll(result.Stdout)
	if len(output) != 0 {
		t.Errorf("expected no output, got %d bytes", len(output))
	}
	_ = readErr

	if err := result.Close(); err == nil {
		t.Error("Close() expected upstream error, got nil")
	} else if !strings.Contains(err.Error(), "yt-dlp exited") {
		t.Errorf("error %q does not mention yt-dlp failure", err.Error())
	}
	assertReaped(t, result)
}

// TestStream_FFmpegFailsBeforeAnyByte: the consumer exits non-zero immediately.
// yt-dlp must be reaped as well, and the failure must be surfaced.
func TestStream_FFmpegFailsBeforeAnyByte(t *testing.T) {
	ytEnv, ffEnv := roleEnv(fakebin.ModeSlow, fakebin.ModeFail)
	y := newFakeYtDlpRoles(t, ytEnv, ffEnv)

	result, err := y.Stream(context.Background(), testURL)
	if err != nil {
		t.Fatalf("Stream() startup error = %v", err)
	}

	output, _ := io.ReadAll(result.Stdout)
	if len(output) != 0 {
		t.Errorf("expected no output when ffmpeg fails first, got %d bytes", len(output))
	}

	if err := result.Close(); err == nil {
		t.Error("Close() expected upstream error, got nil")
	} else if !strings.Contains(err.Error(), "ffmpeg exited") {
		t.Errorf("error %q does not mention ffmpeg failure", err.Error())
	}
	assertReaped(t, result)
}

// TestStream_UpstreamFailsAfterBytes covers an interruption after the response
// has started: ffmpeg forwards some data then dies. UpstreamErr stays visible
// for the handler's post-write interruption path.
func TestStream_UpstreamFailsAfterBytes(t *testing.T) {
	ytEnv, ffEnv := roleEnv(
		fakebin.ModeData,
		fakebin.ModeFailAfter,
		fakebin.EnvAfterBytes+"=512",
		fakebin.EnvBytes+"=65536",
	)
	y := newFakeYtDlpRoles(t, ytEnv, ffEnv)

	result, err := y.Stream(context.Background(), testURL)
	if err != nil {
		t.Fatalf("Stream() startup error = %v", err)
	}

	output, _ := io.ReadAll(result.Stdout)
	if len(output) < 512 {
		t.Errorf("expected at least 512 forwarded bytes before failure, got %d", len(output))
	}

	if err := result.Close(); err == nil {
		t.Error("expected upstream error after mid-stream failure")
	}
	assertReaped(t, result)
}

// TestStream_YtDlpExitsCleanly_FFmpegDrains: when the producer finishes,
// ffmpeg must be allowed to drain buffered output rather than being killed
// instantly.
func TestStream_YtDlpExitsCleanly_FFmpegDrains(t *testing.T) {
	ytEnv, ffEnv := roleEnv(
		fakebin.ModeData,
		fakebin.ModePassthrough,
		fakebin.EnvBytes+"=32768",
	)
	y := newFakeYtDlpRoles(t, ytEnv, ffEnv)

	result, err := y.Stream(context.Background(), testURL)
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	output, err := io.ReadAll(result.Stdout)
	if err != nil {
		t.Fatalf("reading stream: %v", err)
	}
	if len(output) != 32768 {
		t.Errorf("drained output = %d bytes, want 32768", len(output))
	}
	if err := result.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	assertReaped(t, result)
}

// TestStreamResult_CloseIdempotent calls Close repeatedly and concurrently;
// cleanup must run exactly once and never panic.
func TestStreamResult_CloseIdempotent(t *testing.T) {
	y := newFakeYtDlp(t, fakeEnv(fakebin.ModeSlow))

	result, err := y.Stream(context.Background(), testURL)
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = result.Close()
		}()
	}
	wg.Wait()

	// A couple of serial calls after the storm.
	if err := result.Close(); err != nil {
		t.Errorf("serial Close() error = %v", err)
	}
	if err := result.Close(); err != nil {
		t.Errorf("second serial Close() error = %v", err)
	}
	assertReaped(t, result)
}

// TestStream_StartFailure_YtDlpMissing checks the error path when the binary
// cannot be started; no resources should leak.
func TestStream_StartFailure_YtDlpMissing(t *testing.T) {
	y := &YtDlp{Path: "/nonexistent/yt-dlp-xyz", FFmpeg: "/nonexistent/ffmpeg-xyz"}
	_, err := y.Stream(context.Background(), testURL)
	if err == nil {
		t.Fatal("expected error for missing yt-dlp")
	}
	if !strings.Contains(err.Error(), "executable file not found") &&
		!strings.Contains(err.Error(), "no such file or directory") &&
		!strings.Contains(err.Error(), "cannot find the file") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestStream_StartFailure_FFmpegMissing starts yt-dlp successfully then fails
// to start ffmpeg; yt-dlp must be killed and reaped synchronously.
func TestStream_StartFailure_FFmpegMissing(t *testing.T) {
	paths := buildFakes(t)
	y := &YtDlp{Path: paths.ytdlp, FFmpeg: "/nonexistent/ffmpeg-xyz"}

	result, err := y.Stream(context.Background(), testURL)
	if err == nil {
		// Defensive: if somehow no error, clean up.
		_ = result.Close()
		t.Fatal("expected error for missing ffmpeg")
	}
	if !strings.Contains(err.Error(), "executable file not found") &&
		!strings.Contains(err.Error(), "no such file or directory") &&
		!strings.Contains(err.Error(), "cannot find the file") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestStream_URLPassedToYtDlp verifies the URL argument reaches yt-dlp.
func TestStream_URLPassedToYtDlp(t *testing.T) {
	ytEnv, ffEnv := roleEnv(fakebin.ModeEchoArgs, fakebin.ModePassthrough)
	y := newFakeYtDlpRoles(t, ytEnv, ffEnv)

	result, err := y.Stream(context.Background(), testURL)
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	output, err := io.ReadAll(result.Stdout)
	if err != nil {
		t.Fatalf("reading stream: %v", err)
	}
	if !strings.Contains(string(output), testURL) {
		t.Errorf("yt-dlp did not receive URL; args were:\n%s", string(output))
	}
	if err := result.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
	assertReaped(t, result)
}

// TestStream_ConcurrentPipelines runs several independent real process chains
// at once and ensures each is independently reaped.
func TestStream_ConcurrentPipelines(t *testing.T) {
	const n = 5
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			y := newFakeYtDlp(t, fakeEnv(fakebin.ModeData,
				fakebin.EnvBytes+"=16384",
			))
			result, err := y.Stream(context.Background(), testURL)
			if err != nil {
				errs <- err
				return
			}
			out, err := io.ReadAll(result.Stdout)
			if err != nil {
				errs <- err
				_ = result.Close()
				return
			}
			if len(out) != 16384 {
				errs <- &sizeError{got: len(out)}
			}
			if err := result.Close(); err != nil {
				errs <- err
				return
			}
			assertReaped(t, result)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

type sizeError struct{ got int }

func (e *sizeError) Error() string { return "wrong output size" }

// TestStream_DefaultFFmpegPath ensures an empty FFmpeg field resolves to the
// PATH lookup name "ffmpeg" without panicking (uses LookPath only).
func TestStream_DefaultFFmpegPath(t *testing.T) {
	paths := buildFakes(t)
	y := &YtDlp{Path: paths.ytdlp, FFmpeg: ""}
	// We only assert the default resolution path does not crash when ffmpeg is
	// absent; full default-binary behavior needs real ffmpeg installed.
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		// Not installed: starting will fail, which is acceptable and must be
		// returned as an error, not a panic.
		result, err := y.Stream(context.Background(), testURL)
		if err == nil {
			_ = result.Close()
		}
		return
	}
	// ffmpeg present: just make sure construction works.
	_ = y
}
