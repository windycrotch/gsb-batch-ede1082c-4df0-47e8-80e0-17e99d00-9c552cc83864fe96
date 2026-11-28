//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// configureFFmpegProcess places the FFmpeg process in its own process group so
// that cancellation terminates FFmpeg and any children it spawned.
func configureFFmpegProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
