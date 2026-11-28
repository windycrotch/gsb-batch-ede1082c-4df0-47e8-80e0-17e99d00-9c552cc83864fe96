//go:build windows

package main

import (
	"errors"
	"strings"
	"syscall"
)

// isBenignKillError reports whether an error from Process.Kill merely means the
// process had already finished. On Windows, TerminateProcess against a
// terminating/terminated object commonly returns ERROR_ACCESS_DENIED (5) or
// ERROR_INVALID_PARAMETER (87).
func isBenignKillError(err error) bool {
	const (
		errorAccessDenied     syscall.Errno = 5
		errorInvalidParameter syscall.Errno = 87
	)
	var errno syscall.Errno
	if errors.As(err, &errno) {
		if errno == errorAccessDenied || errno == errorInvalidParameter {
			return true
		}
	}
	// Some Windows Go versions wrap the message rather than the errno.
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "access is denied") ||
		strings.Contains(msg, "the parameter is incorrect")
}
