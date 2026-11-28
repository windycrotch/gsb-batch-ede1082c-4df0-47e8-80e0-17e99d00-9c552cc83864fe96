// Copyright ©2026 Evolution. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

//go:build helper

// Fake ffmpeg executable used by the resumable-batch tests.
//
// It is built into a temporary directory and put first on PATH so that the
// ease run under test invokes it instead of a real ffmpeg. Its behaviour is
// controlled through environment variables:
//
//   - EASE_FAKE_FFMPEG_MODE=fail (default "ok"): every invocation exits
//     non-zero, deterministically producing encoding failures and VMAF
//     support/measurement failures;
//   - EASE_FAKE_FFMPEG_SKIP_RESULT=1: a VMAF invocation succeeds (exit 0)
//     but never writes the libvmaf JSON result file, deterministically
//     reproducing a missing metric file;
//   - EASE_FAKE_FFMPEG_CALLS: path of a file to which every invocation
//     appends one line, letting tests assert which entries were (re)run.
package main

import (
	"fmt"
	"os"
	"strings"
)

func main() {
	appendCallLog()

	if os.Getenv("EASE_FAKE_FFMPEG_MODE") == "fail" {
		fmt.Fprintln(os.Stderr, "fake ffmpeg: forced failure")
		os.Exit(1)
	}

	// VMAF invocations carry the libvmaf filter and usually a log_path
	// argument. The bare VMAF support probe (libvmaf without log_path) just
	// needs to exit successfully.
	args := strings.Join(os.Args[1:], " ")
	isVMAF := strings.Contains(args, "libvmaf")
	if !isVMAF {
		// Any non-VMAF invocation simply succeeds.
		return
	}

	if os.Getenv("EASE_FAKE_FFMPEG_SKIP_RESULT") == "1" {
		// Exit successfully but leave the result file unwritten.
		fmt.Fprintln(os.Stderr, "fake ffmpeg: skipping VMAF result file")
		return
	}

	if !strings.Contains(args, "log_path") {
		// Support probe style invocation: nothing to write.
		return
	}

	if err := writeVMAFResult(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "fake ffmpeg: %v\n", err)
		os.Exit(1)
	}
}

// writeVMAFResult extracts the log_path from the arguments and writes a
// minimal, valid libvmaf JSON document with a couple of frames.
func writeVMAFResult(args []string) error {
	resultFile := ""
	for _, a := range args {
		// The filter typically arrives as a single argument such as
		// "libvmaf=log_path=/tmp/r.json:log_fmt=json", but also tolerate a
		// standalone "log_path=file" token.
		if idx := strings.Index(a, "log_path="); idx >= 0 {
			tail := a[idx+len("log_path="):]
			// The option is terminated by the next ":" filter separator, if
			// any.
			if colon := strings.Index(tail, ":"); colon >= 0 {
				tail = tail[:colon]
			}
			resultFile = tail
			break
		}
		// Support "log_path file" style splitting as well.
		if a == "log_path" {
			for i, candidate := range args {
				if candidate == a && i+1 < len(args) {
					resultFile = args[i+1]
					break
				}
			}
			if resultFile != "" {
				break
			}
		}
	}
	if resultFile == "" {
		return fmt.Errorf("could not find log_path in arguments: %v", args)
	}

	const doc = `{
  "version": "fake",
  "frames": [
    {"frameNum": 0, "metrics": {"vmaf": 90.0, "psnr": 50.0, "ms_ssim": 0.99}},
    {"frameNum": 1, "metrics": {"vmaf": 92.0, "psnr": 52.0, "ms_ssim": 0.991}}
  ],
  "pooled_metrics": {}
}
`
	return os.WriteFile(resultFile, []byte(doc), 0o644)
}

func appendCallLog() {
	logPath := os.Getenv("EASE_FAKE_FFMPEG_CALLS")
	if logPath == "" {
		return
	}
	line := strings.Join(os.Args[1:], " ") + "\n"
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake ffmpeg: cannot open call log: %v\n", err)
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line)
}
