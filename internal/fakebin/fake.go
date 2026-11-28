// Package fake implements deterministic, self-contained stand-ins for the
// external yt-dlp and ffmpeg binaries. They are real, compiled Go programs so
// the process lifecycle tests run on every platform (including Windows) and
// never need a shell, the real tools, or network access.
//
// The same program is built twice under two names. Its role is derived from
// the executable base name:
//
//   - a binary whose name contains "ytdlp" (or "yt-dlp") behaves as yt-dlp
//   - a binary whose name contains "ffmpeg" behaves as ffmpeg
//
// Behavior is selected through environment variables, which lets every test
// configure an independent pipeline even when several run concurrently.
package fakebin

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Environment variables understood by the fakes.
const (
	// EnvMode selects the behavior. See the mode constants below.
	EnvMode = "FAKE_MODE"
	// EnvModeYtDlp / EnvModeFFmpeg select the behavior for one role only, so a
	// single shared environment can configure the two ends of a pipeline
	// differently. They take precedence over EnvMode for their role.
	EnvModeYtDlp  = "FAKE_MODE_YTDLP"
	EnvModeFFmpeg = "FAKE_MODE_FFMPEG"
	// EnvBytes is the number of bytes emitted by the "data" mode.
	EnvBytes = "FAKE_BYTES"
	// EnvChunk is the bytes per write in streaming modes.
	EnvChunk = "FAKE_CHUNK"
	// EnvInterval is the delay between chunks in streaming modes.
	EnvInterval = "FAKE_INTERVAL_MS"
	// EnvExitCode is the non-zero exit code used by the "fail" mode.
	EnvExitCode = "FAKE_EXIT_CODE"
	// EnvAfterBytes is the number of bytes produced before "failafter" fails.
	EnvAfterBytes = "FAKE_AFTER_BYTES"
)

// Supported modes.
const (
	// ModeData emits EnvBytes deterministic bytes then exits 0.
	ModeData = "data"
	// ModeSlow emits data forever in small chunks, simulating a long stream.
	ModeSlow = "slow"
	// ModeFail emits nothing and exits with EnvExitCode (default 1).
	ModeFail = "fail"
	// ModeFailAfter emits EnvAfterBytes then exits with EnvExitCode.
	ModeFailAfter = "failafter"
	// ModePassthrough copies stdin to stdout (ffmpeg default behavior).
	ModePassthrough = "passthrough"
	// ModeSleep produces nothing and sleeps until killed.
	ModeSleep = "sleep"
	// ModeEchoArgs writes the command-line arguments to stdout, one per line.
	ModeEchoArgs = "echoargs"
)

// Role identifies which external tool a built binary impersonates.
type Role int

const (
	RoleUnknown Role = iota
	RoleYtDlp
	RoleFFmpeg
)

// DetectRole derives the role from the executable file name.
func DetectRole() Role {
	name := strings.ToLower(filepath.Base(os.Args[0]))
	// Strip the platform executable suffix (".exe") so matching is by the
	// binary's logical name regardless of OS.
	name = strings.TrimSuffix(name, ".exe")
	switch {
	case strings.Contains(name, "ffmpeg") || name == "ff":
		return RoleFFmpeg
	case strings.Contains(name, "ytdlp"), strings.Contains(name, "yt-dlp"), name == "fy":
		return RoleYtDlp
	default:
		return RoleUnknown
	}
}

// Mode returns the configured mode. Precedence, per role:
//  1. the role-specific variable (FAKE_MODE_YTDLP / FAKE_MODE_FFMPEG), which
//     lets one shared environment configure the two pipeline ends differently;
//  2. the generic FAKE_MODE, but only when it is meaningful for that role —
//     ffmpeg never becomes a data producer, yt-dlp never becomes a pure
//     passthrough consumer;
//  3. the role's natural default (yt-dlp: data, ffmpeg: passthrough).
func Mode(role Role) string {
	generic := os.Getenv(EnvMode)
	switch role {
	case RoleFFmpeg:
		if m := os.Getenv(EnvModeFFmpeg); m != "" {
			return m
		}
		if generic == ModePassthrough {
			return ModePassthrough
		}
		return ModePassthrough
	case RoleYtDlp:
		if m := os.Getenv(EnvModeYtDlp); m != "" {
			return m
		}
		if generic != "" && generic != ModePassthrough {
			return generic
		}
		return ModeData
	default:
		if generic != "" {
			return generic
		}
		return ModeData
	}
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return time.Duration(n) * time.Millisecond
		}
	}
	return def
}

func exitCode() int {
	if c := envInt(EnvExitCode, 1); c > 0 {
		return c
	}
	return 1
}

// Run executes the configured behavior and returns the process exit code.
func Run(role Role) int {
	switch Mode(role) {
	case ModeFail:
		fmt.Fprintf(os.Stderr, "fake %s: simulated upstream failure\n", roleName(role))
		return exitCode()

	case ModeFailAfter:
		n := envInt(EnvAfterBytes, 128)
		if _, err := writeFill(os.Stdout, n); err != nil {
			// Broken pipe: the consumer disappeared. Mirror what a real tool
			// does and exit non-zero.
			fmt.Fprintf(os.Stderr, "fake %s: write failed: %v\n", roleName(role), err)
			return exitCode()
		}
		fmt.Fprintf(os.Stderr, "fake %s: failing after %d bytes\n", roleName(role), n)
		return exitCode()

	case ModeSleep:
		// Block until the parent kills us.
		select {}

	case ModeEchoArgs:
		for _, a := range os.Args[1:] {
			fmt.Println(a)
		}
		return 0

	case ModeSlow:
		return runSlow()

	case ModeData:
		n := envInt(EnvBytes, 4096)
		if _, err := writeFill(os.Stdout, n); err != nil {
			fmt.Fprintf(os.Stderr, "fake %s: write failed: %v\n", roleName(role), err)
			return exitCode()
		}
		return 0

	case ModePassthrough:
		fallthrough
	default:
		// ffmpeg-style: convert (here, copy) stdin to stdout.
		if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
			fmt.Fprintf(os.Stderr, "fake %s: passthrough failed: %v\n", roleName(role), err)
			return exitCode()
		}
		return 0
	}
}

func runSlow() int {
	chunk := envInt(EnvChunk, 64)
	if chunk <= 0 {
		chunk = 64
	}
	interval := envDuration(EnvInterval, 10*time.Millisecond)
	buf := make([]byte, chunk)
	for i := range buf {
		buf[i] = byte(i % 256)
	}
	for {
		if _, err := os.Stdout.Write(buf); err != nil {
			return exitCode()
		}
		time.Sleep(interval)
	}
}

// writeFill writes n deterministic bytes to w. It honors short writes by
// advancing the offset and retrying, but never spins inside a single blocking
// pipe Write.
func writeFill(w io.Writer, n int) (int, error) {
	const chunk = 4096
	buf := make([]byte, chunk)
	for i := range buf {
		buf[i] = byte(i % 256)
	}
	written := 0
	for written < n {
		take := n - written
		if take > chunk {
			take = chunk
		}
		k, err := w.Write(buf[:take])
		written += k
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

func roleName(role Role) string {
	switch role {
	case RoleYtDlp:
		return "yt-dlp"
	case RoleFFmpeg:
		return "ffmpeg"
	default:
		return "unknown"
	}
}
