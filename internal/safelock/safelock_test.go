// Copyright ©2026 Evolution. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

package safelock

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestAcquireReleaseWithinProcess(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "nested", "batch.lock")

	first, err := Acquire(lockPath)
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("lock file should exist: %v", err)
	}

	if _, err := Acquire(lockPath); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Acquire: want ErrLocked, got = %v", err)
	}

	if err := first.Unlock(); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("lock file should be removed, stat err = %v", err)
	}

	// The lock must be reusable after release.
	second, err := Acquire(lockPath)
	if err != nil {
		t.Fatalf("re-Acquire after release: %v", err)
	}
	if err := second.Unlock(); err != nil {
		t.Fatalf("second Unlock: %v", err)
	}
}

// TestAcquireAcrossProcesses verifies mutual exclusion against a separate
// OS process. The helper acquires the lock and holds it for a short time.
func TestAcquireAcrossProcesses(t *testing.T) {
	if os.Getenv("SAFELOCK_HELPER") == "1" {
		helperLockAndWait()
		return
	}

	lockPath := filepath.Join(t.TempDir(), "batch.lock")
	cmd := exec.Command(os.Args[0], "-test.run=TestAcquireAcrossProcesses")
	cmd.Env = append(os.Environ(),
		"SAFELOCK_HELPER=1",
		"SAFELOCK_LOCK_PATH="+lockPath,
		"SAFELOCK_HOLD_MS=1500",
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting helper process: %v", err)
	}

	// Wait until the helper has had time to acquire the lock.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(lockPath); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	_, err := Acquire(lockPath)
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("Acquire while helper holds lock: want ErrLocked, got = %v", err)
	}

	// Once the helper exits and releases, acquisition must succeed.
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper process: %v", err)
	}
	fl, err := Acquire(lockPath)
	if err != nil {
		t.Fatalf("Acquire after helper exit: %v", err)
	}
	if err := fl.Unlock(); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
}

// TestStaleUnlockedLockFileReusable verifies that a lock file left behind by
// a process that no longer holds an OS lock does not block a fresh acquire.
func TestStaleUnlockedLockFileReusable(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "batch.lock")
	if err := os.WriteFile(lockPath, []byte("pid=dead\n"), 0o644); err != nil {
		t.Fatalf("writing stale lock file: %v", err)
	}
	fl, err := Acquire(lockPath)
	if err != nil {
		t.Fatalf("Acquire over stale unlocked file: %v", err)
	}
	if got := fl.Path(); got != lockPath {
		t.Fatalf("Path: got = %q, want = %q", got, lockPath)
	}
	if err := fl.Unlock(); err != nil {
		t.Fatalf("Unlock: %v", err)
	}

	// A second Unlock must report an error rather than panic.
	if err := fl.Unlock(); err == nil {
		t.Fatal("double Unlock should return an error")
	}
}

func helperLockAndWait() {
	lockPath := os.Getenv("SAFELOCK_LOCK_PATH")
	hold := 1500 * time.Millisecond
	fl, err := Acquire(lockPath)
	if err != nil {
		os.Exit(2)
	}
	time.Sleep(hold)
	if err := fl.Unlock(); err != nil {
		os.Exit(3)
	}
	os.Exit(0)
}
