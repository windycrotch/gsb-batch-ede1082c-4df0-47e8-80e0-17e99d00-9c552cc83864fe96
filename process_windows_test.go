//go:build windows

package main

import (
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32            = syscall.NewLazyDLL("kernel32.dll")
	procOpenProcess     = kernel32.NewProc("OpenProcess")
	procGetExitCodeProc = kernel32.NewProc("GetExitCodeProcess")
	procCloseHandle     = kernel32.NewProc("CloseHandle")
)

const (
	processQueryLimitedInformation = 0x1000
	stillActiveExitCode            = 259
)

// processAlive reports whether a process with the given PID is still running.
// It opens a limited-information handle and checks the exit code. Once the
// process has been killed and its handle/object cleaned up, OpenProcess fails
// with "invalid parameter"; a reaped-but-cached object reports an exit code
// other than STILL_ACTIVE (259).
func processAlive(pid int) bool {
	h, _, _ := procOpenProcess.Call(processQueryLimitedInformation, 0, uintptr(pid))
	if h == 0 {
		return false
	}
	defer procCloseHandle.Call(h)

	var code uint32
	if r, _, _ := procGetExitCodeProc.Call(h, uintptr(unsafe.Pointer(&code))); r == 0 {
		return false
	}
	return code == stillActiveExitCode
}

// deadlineAfter returns the instant the given number of milliseconds from now.
func deadlineAfter(ms int) time.Time { return time.Now().Add(time.Duration(ms) * time.Millisecond) }

func deadlineReached(d time.Time) bool { return time.Now().After(d) }

func sleepBrief() { time.Sleep(5 * time.Millisecond) }
