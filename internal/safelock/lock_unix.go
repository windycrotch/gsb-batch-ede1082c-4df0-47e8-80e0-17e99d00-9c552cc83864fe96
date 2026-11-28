// Copyright ©2026 Evolution. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

//go:build !windows

package safelock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// lockFile acquires an exclusive, non-blocking advisory lock (flock).
//
// flock locks are tied to the open file description and are released
// automatically by the kernel when the process exits, even on crashes or
// SIGKILL, so an interrupted run never leaves a stale lock behind.
func lockFile(f *os.File) error {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return ErrLocked
		}
		return err
	}
	return nil
}

func unlockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

func filepathDir(p string) string {
	return filepath.Dir(p)
}

func ownerInfo() string {
	return fmt.Sprintf("pid=%d", os.Getpid())
}
