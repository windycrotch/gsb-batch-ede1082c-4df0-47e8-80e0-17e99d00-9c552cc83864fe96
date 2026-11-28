// Copyright ©2026 Evolution. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

// Offline test fixtures: locally built fake ffmpeg/ffprobe executables and
// helpers around resumable batch runs.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"testing"
)

// exeSuffix returns the platform executable suffix ("" on Unix, ".exe" on
// Windows).
func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// buildFakeTool compiles one of the helper programs under
// testdata/fakehelpers into dir, named after the tool it impersonates.
//
// The helper sources carry a "helper" build tag so that they are never
// compiled as part of the normal package or test binary.
func buildFakeTool(t *testing.T, dir, tool string) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("unable to determine test source location")
	}
	repoRoot := filepath.Dir(thisFile)
	srcDir := filepath.Join(repoRoot, "testdata", "fakehelpers", tool)

	dst := path.Join(dir, tool+exeSuffix())
	cmd := exec.Command(goBinary(), "build", "-tags", "helper", "-o", dst, ".")
	cmd.Dir = srcDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building fake %s helper: %v\n%s", tool, err, out)
	}
	return dst
}

// goBinary returns the Go toolchain binary used to run the tests.
func goBinary() string {
	binary, err := exec.LookPath("go")
	if err != nil {
		// Fall back to GOROOT, LookPath should normally succeed.
		binary = filepath.Join(runtime.GOROOT(), "bin", "go"+exeSuffix())
	}
	return binary
}

// buildEaseBinary compiles the current ease CLI into a fresh temp directory
// and returns the path, so tests can launch it as a separate OS process.
func buildEaseBinary(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot determine test source location")
	}
	repoRoot := filepath.Dir(thisFile)
	dst := path.Join(t.TempDir(), "ease"+exeSuffix())
	if out, err := runGo(repoRoot, "build", "-o", dst, "."); err != nil {
		t.Fatalf("building ease binary: %v\n%s", err, out)
	}
	return dst
}

// fakeToolEnv describes how the fake tools should behave.
type fakeToolEnv struct {
	// FfmpegMode "fail" makes fake ffmpeg exit non-zero; "ok" succeeds.
	FfmpegMode string
	// FfprobeMode "fail" makes fake ffprobe exit non-zero; "ok" succeeds.
	FfprobeMode string
	// SkipVMAFResult makes fake ffmpeg succeed on VMAF calls but not write
	// the libvmaf JSON result file.
	SkipVMAFResult bool
}

// installFakeTools builds both fake helpers into a fresh directory and puts
// that directory first on PATH. It also exports the behaviour-controlling
// environment variables consumed by the helpers.
//
// The returned directory is also returned for direct inspection. The PATH
// change is automatically reverted by testing.T when the test ends.
func installFakeTools(t *testing.T, env fakeToolEnv) string {
	t.Helper()
	dir := t.TempDir()
	buildFakeTool(t, dir, "ffmpeg")
	buildFakeTool(t, dir, "ffprobe")

	origPath := os.Getenv("PATH")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+origPath)

	if env.FfmpegMode == "" {
		env.FfmpegMode = "ok"
	}
	if env.FfprobeMode == "" {
		env.FfprobeMode = "ok"
	}
	t.Setenv("EASE_FAKE_FFMPEG_MODE", env.FfmpegMode)
	t.Setenv("EASE_FAKE_FFPROBE_MODE", env.FfprobeMode)
	if env.SkipVMAFResult {
		t.Setenv("EASE_FAKE_FFMPEG_SKIP_RESULT", "1")
	} else {
		t.Setenv("EASE_FAKE_FFMPEG_SKIP_RESULT", "")
	}
	return dir
}

// fakeToolsConfig writes an ease application configuration that points at
// the fake ffmpeg/ffprobe found on PATH and returns its path.
func fakeToolsConfig(t *testing.T) string {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatalf("fake ffmpeg not found on PATH: %v", err)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatalf("fake ffprobe not found on PATH: %v", err)
	}
	payload := fmt.Sprintf(`{
  "ffmpeg_path": %q,
  "ffprobe_path": %q,
  "ffmpeg_vmaf_template": "-i {{.CompressedFile}} -i {{.SourceFile}} -lavfi libvmaf=log_path={{.ResultFile}}:log_fmt=json -f null -",
  "report_file_name": "report.csv"
}
`, ffmpeg, ffprobe)

	confPath := path.Join(t.TempDir(), "ease-conf.json")
	if err := os.WriteFile(confPath, []byte(payload), 0o600); err != nil {
		t.Fatalf("writing fake tools config: %v", err)
	}
	return confPath
}

// fixMultiEntryPlan writes a plan with two source x scheme entries using
// plain file copies (no real encoder required) and returns its path.
//
// failingScheme, when non-empty, names the scheme whose command is replaced
// by an invocation of the fake ffmpeg on PATH. With EASE_FAKE_FFMPEG_MODE=fail
// that binary exits non-zero, deterministically producing an encoding
// failure in a portable way (no shell-specific syntax).
func fixMultiEntryPlan(t *testing.T, failingScheme string) string {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatalf("fake ffmpeg not found on PATH: %v", err)
	}
	schemeCmd := func(name string) string {
		if name == failingScheme {
			// A plain invocation of the fake ffmpeg with no log_path; in
			// fail mode it exits non-zero before producing any artifact.
			return ffmpeg + " -i %INPUT% %OUTPUT%.mp4"
		}
		return "cp -v %INPUT% %OUTPUT%.mp4"
	}
	payload := fmt.Sprintf(`{
  "Inputs": [
    "testdata/video/testsrc01.mp4"
  ],
  "Schemes": [
    {"Name": "scheme_a", "CommandTpl": [%q]},
    {"Name": "scheme_b", "CommandTpl": [%q]}
  ]
}`, schemeCmd("scheme_a"), schemeCmd("scheme_b"))
	planPath := path.Join(t.TempDir(), "multi-plan.json")
	if err := os.WriteFile(planPath, []byte(payload), 0o644); err != nil {
		t.Fatalf("writing multi-entry plan: %v", err)
	}
	return planPath
}
