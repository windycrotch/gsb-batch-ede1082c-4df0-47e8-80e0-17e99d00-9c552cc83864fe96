//go:build windows

package main

import (
	"os/exec"
)

// configureFFmpegProcess is a no-op on Windows; exec.CommandContext terminates
// the FFmpeg process when the job context is canceled.
func configureFFmpegProcess(cmd *exec.Cmd) {}
