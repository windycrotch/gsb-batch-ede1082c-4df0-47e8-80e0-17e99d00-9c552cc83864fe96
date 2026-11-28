//go:build !windows

package main

import (
	"syscall"
	"time"
)

// processAlive reports whether a process with the given PID still exists.
// Signal 0 performs no actual signal delivery; it only performs permission and
// existence checks. A process that has been waited on (reaped) no longer
// exists, so this returns false after proper cleanup.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, syscall.Signal(0))
	if err == nil {
		return true
	}
	// ESRCH means the process (or a zombie it became) is gone. EPERM means it
	// exists but belongs to another user — treat that as alive.
	return err == syscall.EPERM
}

// deadlineAfter returns the instant the given number of milliseconds from now.
func deadlineAfter(ms int) time.Time { return time.Now().Add(time.Duration(ms) * time.Millisecond) }

func deadlineReached(d time.Time) bool { return time.Now().After(d) }

func sleepBrief() { time.Sleep(5 * time.Millisecond) }
