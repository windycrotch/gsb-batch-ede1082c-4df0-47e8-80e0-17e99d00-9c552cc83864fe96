// Copyright ©2026 Evolution. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

//go:build helper

// Fake ffprobe executable used by the resumable-batch tests.
//
// It is built into a temporary directory and put first on PATH so that the
// ease run under test invokes it instead of a real ffprobe. It always
// reports a small, fixed set of frames in a JSON shape understood by both
// tools.FfprobeExtractMetadata and analysis.GetFrameStats, so frame counts
// always match and plots can be generated without any real video data.
//
// Environment variables:
//
//   - EASE_FAKE_FFPROBE_MODE=fail (default "ok"): every invocation exits
//     non-zero, deterministically producing metadata/metric failures;
//   - EASE_FAKE_FFPROBE_CALLS: path of a file to which every invocation
//     appends the probed file path, letting tests assert probe activity.
package main

import (
	"fmt"
	"os"
	"strings"
)

func main() {
	appendCallLog()

	if os.Getenv("EASE_FAKE_FFPROBE_MODE") == "fail" {
		fmt.Fprintln(os.Stderr, "fake ffprobe: forced failure")
		os.Exit(1)
	}

	// A single document satisfies every consumer:
	//   - streams[0] carries r_frame_rate, duration, bit_rate and
	//     nb_read_frames for FfprobeExtractMetadata;
	//   - packets[] carries the per-frame data parsed by GetFrameStats.
	const doc = `{
  "streams": [
    {
      "codec_name": "h264",
      "r_frame_rate": "24/1",
      "duration": "2.0",
      "width": 64,
      "height": 64,
      "bit_rate": "100000",
      "nb_read_frames": "2"
    }
  ],
  "format": {
    "duration": "2.0",
    "bit_rate": "100000"
  },
  "packets": [
    {"flags": "K_", "pts_time": "0.0", "duration_time": "0.041666", "size": "1000"},
    {"flags": "__", "pts_time": "0.041666", "duration_time": "0.041666", "size": "1250"}
  ]
}
`
	fmt.Print(doc)
}

func appendCallLog() {
	logPath := os.Getenv("EASE_FAKE_FFPROBE_CALLS")
	if logPath == "" {
		return
	}
	// The probed file is the last positional argument.
	target := ""
	for _, a := range os.Args[1:] {
		if !strings.HasPrefix(a, "-") {
			target = a
		}
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake ffprobe: cannot open call log: %v\n", err)
		return
	}
	defer f.Close()
	_, _ = f.WriteString(target + "\n")
}
