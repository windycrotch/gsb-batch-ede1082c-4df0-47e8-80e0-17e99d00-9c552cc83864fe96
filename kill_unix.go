//go:build !windows

package main

import (
	"errors"
	"syscall"
)

// isBenignKillError reports whether an error from Process.Kill merely means the
// process had already finished (or is a zombie being reaped), which is not a
// real cleanup failure.
func isBenignKillError(err error) bool {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno == syscall.ESRCH // no such process
	}
	return false
}
