// Copyright ©2026 Evolution. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

//go:build windows

package safelock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// lockFile acquires an exclusive, non-blocking byte-range lock on the whole
// file via LockFileEx.
//
// The lock is owned by the OS and is released automatically when the last
// open handle to the file is closed, which also happens when the process is
// terminated or crashes. An interrupted run therefore can never leave a
// stale lock behind.
func lockFile(f *os.File) error {
	const (
		// Lock the maximum possible 64-bit range: 0xFFFFFFFFFFFFFFFF bytes.
		bytesLow  uint32 = 0xffffffff
		bytesHigh uint32 = 0xffffffff
	)

	var ol windows.Overlapped
	err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		bytesLow,
		bytesHigh,
		&ol,
	)
	if err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return ErrLocked
		}
		return err
	}
	return nil
}

func unlockFile(f *os.File) error {
	const (
		bytesLow  uint32 = 0xffffffff
		bytesHigh uint32 = 0xffffffff
	)
	var ol windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, bytesLow, bytesHigh, &ol)
}

func filepathDir(p string) string {
	return filepath.Dir(p)
}

func ownerInfo() string {
	return fmt.Sprintf("pid=%d", os.Getpid())
}
