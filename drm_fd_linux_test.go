//go:build linux

package drm

import (
	"os"
	"sync"
	"syscall"
	"testing"
)

// stillOpen returns the descriptors the harness recorded that were never
// closed. A closed descriptor makes the fcntl probe fail with EBADF. This is
// Linux-only because it relies on SYS_FCNTL/F_GETFD and /proc/self/fd.
func (h *enumHarness) stillOpen() []*os.File {
	h.openedMu.Lock()
	defer h.openedMu.Unlock()
	var leaked []*os.File
	for f := range h.opened {
		if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL,
			f.Fd(), uintptr(syscall.F_GETFD), 0); errno == 0 {
			leaked = append(leaked, f)
		}
	}
	return leaked
}

func openFDCount(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("cannot read /proc/self/fd: %v", err)
	}
	return len(entries)
}

func TestListDevicesClosesEveryDescriptor(t *testing.T) {
	h := newEnumHarness(t)
	h.addCard(0, Version{Name: "i915"})
	h.addFailingCard(1) // its fd must be closed despite GetVersion failing
	h.addCard(2, Version{Name: "amdgpu"})
	h.addNode("renderD128")

	before := openFDCount(t)
	ListDevices()
	ListDevices()
	after := openFDCount(t)

	if leaked := h.stillOpen(); len(leaked) != 0 {
		t.Errorf("%d descriptor(s) opened by ListDevices were never closed", len(leaked))
	}
	if got := h.openEvents(); got != 3*2 {
		t.Errorf("expected %d open events, got %d", 3*2, got)
	}
	if after != before {
		t.Errorf("process fd count changed %d -> %d after enumeration (leak)", before, after)
	}
}

func TestAvailableClosesDescriptorOnFailure(t *testing.T) {
	h := newEnumHarness(t)
	h.addFailingCard(0)

	if _, err := Available(); err == nil {
		t.Fatal("expected Available to fail for broken card")
	}
	if leaked := h.stillOpen(); len(leaked) != 0 {
		t.Errorf("Available leaked %d descriptor(s) on GetVersion failure", len(leaked))
	}
}

func TestEnumerationFDRecovery(t *testing.T) {
	h := newEnumHarness(t)
	for i := 0; i < 4; i++ {
		h.addCard(i, Version{Name: "card", Major: int32(i)})
	}
	h.addFailingCard(5)

	baseline := openFDCount(t)
	for repeat := 0; repeat < 50; repeat++ {
		ListDevices()
	}
	if got := openFDCount(t); got != baseline {
		t.Fatalf("fd count did not recover: baseline=%d after 50 enumerations=%d",
			baseline, got)
	}
	if leaked := h.stillOpen(); len(leaked) != 0 {
		t.Errorf("%d descriptors still open after repeated enumeration", len(leaked))
	}
}

// TestConcurrentEnumeration runs ListDevices and Available simultaneously from
// many goroutines against the same set of cards. Each call owns its own
// descriptors, so no handle may be overwritten or closed by another goroutine.
func TestConcurrentEnumeration(t *testing.T) {
	h := newEnumHarness(t)
	h.addCard(0, Version{Name: "i915", Major: 1, Minor: 2, Patch: 3})
	h.addFailingCard(1)
	h.addCard(2, Version{Name: "amdgpu", Major: 4})
	h.addNode("renderD128")

	var wg sync.WaitGroup
	errCh := make(chan error, 200)
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				devs := ListDevices()
				// Cards 0 and 2 always succeed; card 1 always fails.
				if len(devs) != 2 {
					errCh <- &countError{got: len(devs), want: 2}
					return
				}
				for _, d := range devs {
					if d.Name == "broken" {
						errCh <- &unexpectedCardError{name: d.Name}
						return
					}
				}
				if seed%2 == 0 {
					v, err := Available()
					if err != nil {
						errCh <- err
						return
					}
					if v.Name != "i915" {
						errCh <- &unexpectedCardError{name: v.Name}
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if leaked := h.stillOpen(); len(leaked) != 0 {
		t.Errorf("concurrent enumeration leaked %d descriptor(s)", len(leaked))
	}
}

type countError struct{ got, want int }

func (e *countError) Error() string {
	return "device count mismatch"
}

type unexpectedCardError struct{ name string }

func (e *unexpectedCardError) Error() string {
	return "unexpected card in result: " + e.name
}
