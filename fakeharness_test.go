package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/AlyxPink/yt-dlp-restream/internal/fakebin"
)

// fakeBinPaths holds the compiled fake binary locations for a platform.
type fakeBinPaths struct {
	ytdlp  string
	ffmpeg string
}

var (
	buildFakesOnce sync.Once
	builtFakes     fakeBinPaths
	buildFakesErr  error
)

// buildFakes compiles both fake binaries once into a temp directory and
// returns their paths. Compiling real executables (rather than using shell
// scripts) makes the process-chain tests run on Windows as well as Unix.
func buildFakes(t *testing.T) fakeBinPaths {
	t.Helper()
	buildFakesOnce.Do(func() {
		dir, err := os.MkdirTemp("", "fakebin")
		if err != nil {
			buildFakesErr = err
			return
		}

		goBin, err := fakeGoTool()
		if err != nil {
			buildFakesErr = err
			return
		}

		ext := ""
		if runtime.GOOS == "windows" {
			ext = ".exe"
		}
		targets := []struct {
			src  string
			dest *string
			name string
		}{
			{"./internal/fakebin/cmd/fake-ytdlp", &builtFakes.ytdlp, "fake-ytdlp" + ext},
			{"./internal/fakebin/cmd/fake-ffmpeg", &builtFakes.ffmpeg, "fake-ffmpeg" + ext},
		}
		for _, target := range targets {
			out := filepath.Join(dir, target.name)
			cmd := exec.Command(goBin, "build", "-o", out, target.src)
			cmd.Dir = repoRoot()
			if out, err := cmd.CombinedOutput(); err != nil {
				buildFakesErr = &fakeBuildError{target: target.name, err: err, output: out}
				return
			}
			*target.dest = out
		}
	})

	if buildFakesErr != nil {
		t.Fatalf("failed to build fake binaries: %v", buildFakesErr)
	}
	return builtFakes
}

type fakeBuildError struct {
	target string
	err    error
	output []byte
}

func (e *fakeBuildError) Error() string {
	return "building " + e.target + ": " + e.err.Error() + ": " + string(e.output)
}

// fakeGoTool locates the go binary, preferring the toolchain that runs the
// tests (GOROOT/bin/go) and falling back to PATH.
func fakeGoTool() (string, error) {
	if goroot := os.Getenv("GOROOT"); goroot != "" {
		name := "go"
		if runtime.GOOS == "windows" {
			name = "go.exe"
		}
		candidate := filepath.Join(goroot, "bin", name)
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return exec.LookPath("go")
}

// repoRoot returns the working directory of the test process, which is the
// module root for `go test`.
func repoRoot() string {
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return wd
}

// fakeEnv builds the per-process environment for a fake pipeline. Each request
// gets its own environment so concurrent streams can be configured
// independently.
func fakeEnv(mode string, extra ...string) []string {
	env := append([]string(nil), os.Environ()...)
	env = append(env, fakebin.EnvMode+"="+mode)
	env = append(env, extra...)
	return env
}

// roleEnv builds separate environments for the two ends of a pipeline, allowing
// yt-dlp and ffmpeg to run different fake modes within one request.
func roleEnv(ytMode, ffMode string, shared ...string) (ytEnv, ffEnv []string) {
	base := append([]string(nil), os.Environ()...)
	base = append(base, shared...)

	ytEnv = append(append([]string(nil), base...), fakebin.EnvModeYtDlp+"="+ytMode)
	ffEnv = append(append([]string(nil), base...), fakebin.EnvModeFFmpeg+"="+ffMode)
	return ytEnv, ffEnv
}

// newFakeYtDlp builds a YtDlp that drives the compiled fake binaries with the
// given per-request environment.
func newFakeYtDlp(t *testing.T, env []string) *YtDlp {
	t.Helper()
	paths := buildFakes(t)
	return &YtDlp{
		Path:   paths.ytdlp,
		FFmpeg: paths.ffmpeg,
		Env:    env,
	}
}

// newFakeYtDlpRoles builds a YtDlp with independent environments for yt-dlp
// and ffmpeg.
func newFakeYtDlpRoles(t *testing.T, ytEnv, ffEnv []string) *YtDlp {
	t.Helper()
	paths := buildFakes(t)
	return &YtDlp{
		Path:   paths.ytdlp,
		FFmpeg: paths.ffmpeg,
		YtEnv:  ytEnv,
		FFEnv:  ffEnv,
	}
}

// assertReaped fails the test if either process of result is still alive after
// a bounded wait. Close() is expected to have terminated and reaped them
// already; this guards against leaked processes/handles.
func assertReaped(t *testing.T, result *StreamResult) {
	t.Helper()

	pids := map[string]int{}
	if cmd := result.YtDlpProcess(); cmd != nil && cmd.Process != nil {
		pids["yt-dlp"] = cmd.Process.Pid
	}
	if cmd := result.FFmpegProcess(); cmd != nil && cmd.Process != nil {
		pids["ffmpeg"] = cmd.Process.Pid
	}
	if len(pids) == 0 {
		return
	}

	deadline := deadlineAfter(5_000)
	for {
		alive := map[string]bool{}
		for name, pid := range pids {
			if processAlive(pid) {
				alive[name] = true
			}
		}
		if len(alive) == 0 {
			return
		}
		if deadlineReached(deadline) {
			t.Fatalf("processes not reaped after Close: still alive=%v", alive)
		}
		sleepBrief()
	}
}
