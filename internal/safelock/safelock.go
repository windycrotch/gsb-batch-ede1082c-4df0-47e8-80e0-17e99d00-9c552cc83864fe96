// Copyright ©2026 Evolution. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

// Package safelock provides an advisory, cross-process exclusive file lock.
//
// The lock is used to make sure that only a single "ease run" process can work
// on a given output directory (batch) at any point in time. The lock is
// released automatically by the operating system if the owning process dies,
// which makes it safe against crashes and hard interruptions.
package safelock

import (
	"errors"
	"fmt"
	"os"
)

// ErrLocked is returned when the lock is already held by another process.
var ErrLocked = errors.New("batch is locked by another ease run process")

// FileLock represents an acquired exclusive lock on a file.
//
// A FileLock must not be copied after creation. The zero value is not usable.
type FileLock struct {
	path string
	file *os.File
}

// Acquire attempts to acquire an exclusive, non-blocking lock on the given
// file. The file (and its parent directory) is created when missing.
//
// ErrLocked is returned if another process already holds the lock. The
// returned lock must be released with Unlock, otherwise it stays held until
// the process exits, at which point the OS releases it automatically.
func Acquire(lockPath string) (*FileLock, error) {
	if err := os.MkdirAll(filepathDir(lockPath), os.FileMode(0o775)); err != nil {
		return nil, fmt.Errorf("safelock: creating lock directory: %w", err)
	}

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, os.FileMode(0o644))
	if err != nil {
		return nil, fmt.Errorf("safelock: opening lock file: %w", err)
	}

	if err := lockFile(f); err != nil {
		// Locking failed: close our handle but do not remove the file, it may
		// belong to the process that currently holds the lock.
		_ = f.Close()
		if errors.Is(err, ErrLocked) {
			return nil, err
		}
		return nil, fmt.Errorf("safelock: acquiring lock: %w", err)
	}

	// Record who owns the lock purely for diagnostics. Truncation is safe here
	// as this process holds the exclusive lock.
	if err := f.Truncate(0); err != nil {
		_ = unlockFile(f)
		_ = f.Close()
		return nil, fmt.Errorf("safelock: truncating lock file: %w", err)
	}
	if _, err := f.WriteString(ownerInfo()); err != nil {
		_ = unlockFile(f)
		_ = f.Close()
		return nil, fmt.Errorf("safelock: writing lock owner info: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = unlockFile(f)
		_ = f.Close()
		return nil, fmt.Errorf("safelock: syncing lock file: %w", err)
	}

	return &FileLock{path: lockPath, file: f}, nil
}

// Unlock releases the lock, closes the underlying file handle and removes the
// lock file. It is safe to call once; subsequent calls return an error.
func (l *FileLock) Unlock() error {
	if l == nil || l.file == nil {
		return errors.New("safelock: unlock called on a released lock")
	}

	unlockErr := unlockFile(l.file)
	closeErr := l.file.Close()
	// Removing the lock file is best-effort: even if removal fails, the OS
	// level lock has already been released by closing the handle.
	removeErr := os.Remove(l.path)
	l.file = nil

	switch {
	case unlockErr != nil:
		return fmt.Errorf("safelock: releasing lock: %w", unlockErr)
	case closeErr != nil:
		return fmt.Errorf("safelock: closing lock file: %w", closeErr)
	case removeErr != nil && !os.IsNotExist(removeErr):
		return fmt.Errorf("safelock: removing lock file: %w", removeErr)
	default:
		return nil
	}
}

// Path returns the path of the lock file.
func (l *FileLock) Path() string {
	return l.path
}
