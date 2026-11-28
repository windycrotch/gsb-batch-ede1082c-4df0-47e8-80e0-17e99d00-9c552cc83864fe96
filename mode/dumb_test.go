package mode

import (
	"errors"
	"os"
	"sync"
	"syscall"
	"testing"
	"unsafe"
)

// fakeDRM is an in-memory stand-in for the DRM dumb-buffer/framebuffer
// ioctls. It records every call and lets a test force a specific ioctl to
// fail. Because the production code reaches ioctls through the package-level
// doIoctl seam, installing a fake exercises the real CreateFB/AddFB/MapDumb/
// RmFB/DestroyDumb code paths without a GPU.
type fakeDRM struct {
	mu sync.Mutex

	created   map[uint32]bool // live dumb buffer handles
	framebufs map[uint32]bool // live framebuffer ids
	nextBO    uint32
	nextFB    uint32

	calls  []uint32         // ioctl codes, in order
	failOn map[uint32]error // codes that must return an injected error
}

func newFakeDRM() *fakeDRM {
	return &fakeDRM{
		created:   map[uint32]bool{},
		framebufs: map[uint32]bool{},
		failOn:    map[uint32]error{},
	}
}

func (f *fakeDRM) fail(code uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failOn[code] = errors.New("injected ioctl failure")
}

func (f *fakeDRM) liveBOs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.created)
}

func (f *fakeDRM) liveFBs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.framebufs)
}

func (f *fakeDRM) callCount(code uint32) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == code {
			n++
		}
	}
	return n
}

// do mirrors the signature of the doIoctl seam and interprets the same request
// structs the production code passes.
func (f *fakeDRM) do(fd uintptr, cmd uint32, ptr unsafe.Pointer) error {
	f.mu.Lock()
	code := cmd
	f.calls = append(f.calls, code)
	if err, ok := f.failOn[code]; ok {
		f.mu.Unlock()
		return err
	}
	f.mu.Unlock()

	switch code {
	case IOCTLModeCreateDumb:
		req := (*sysCreateDumb)(ptr)
		f.mu.Lock()
		f.nextBO++
		h := f.nextBO
		f.created[h] = true
		f.mu.Unlock()
		req.handle = h
		req.pitch = req.width * (req.bpp / 8)
		req.size = uint64(req.pitch) * uint64(req.height)
		return nil

	case IOCTLModeAddFB:
		req := (*sysFBCmd)(ptr)
		f.mu.Lock()
		if !f.created[req.handle] {
			f.mu.Unlock()
			return syscall.ENOENT
		}
		f.nextFB++
		id := f.nextFB
		f.framebufs[id] = true
		f.mu.Unlock()
		req.fbID = id
		return nil

	case IOCTLModeMapDumb:
		req := (*sysMapDumb)(ptr)
		f.mu.Lock()
		ok := f.created[req.handle]
		f.mu.Unlock()
		if !ok {
			return syscall.ENOENT
		}
		req.offset = 4096
		return nil

	case IOCTLModeRmFB:
		req := (*sysRmFB)(ptr)
		f.mu.Lock()
		if !f.framebufs[req.handle] {
			f.mu.Unlock()
			return syscall.ENOENT
		}
		delete(f.framebufs, req.handle)
		f.mu.Unlock()
		return nil

	case IOCTLModeDestroyDumb:
		req := (*sysDestroyDumb)(ptr)
		f.mu.Lock()
		if !f.created[req.handle] {
			f.mu.Unlock()
			return syscall.ENOENT
		}
		delete(f.created, req.handle)
		f.mu.Unlock()
		return nil
	}

	return syscall.ENOTTY
}

// install replaces the package ioctl seam for the duration of the test.
func (f *fakeDRM) install(t *testing.T) {
	t.Helper()
	orig := doIoctl
	doIoctl = f.do
	t.Cleanup(func() { doIoctl = orig })
}

// newFD returns a real, open file descriptor (backed by a discarded temp file)
// so file.Fd() works. The fake ignores its value.
func newFD(t *testing.T) *os.File {
	t.Helper()
	file, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open scratch fd: %v", err)
	}
	t.Cleanup(func() { file.Close() })
	return file
}

// TestNewDumbFramebufferLifecycle drives a complete create-map-destroy cycle
// and asserts every kernel resource is released exactly once.
func TestNewDumbFramebufferLifecycle(t *testing.T) {
	fake := newFakeDRM()
	fake.install(t)
	file := newFD(t)

	dfb, err := NewDumbFramebuffer(file, 1024, 768, 24, 32)
	if err != nil {
		t.Fatalf("NewDumbFramebuffer: %v", err)
	}
	if dfb.ID == 0 || !dfb.Mapped || dfb.Offset == 0 {
		t.Fatalf("incomplete framebuffer: %+v", dfb)
	}
	if fake.liveBOs() != 1 || fake.liveFBs() != 1 {
		t.Fatalf("expected one live dumb buffer and one fb, got bo=%d fb=%d",
			fake.liveBOs(), fake.liveFBs())
	}

	if err := dfb.Destroy(); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if fake.liveBOs() != 0 || fake.liveFBs() != 0 {
		t.Fatalf("resources not released: bo=%d fb=%d", fake.liveBOs(), fake.liveFBs())
	}
	if got := fake.callCount(IOCTLModeDestroyDumb); got != 1 {
		t.Errorf("DestroyDumb called %d times, want 1", got)
	}
	if got := fake.callCount(IOCTLModeRmFB); got != 1 {
		t.Errorf("RmFB called %d times, want 1", got)
	}

	// Destroy must be idempotent.
	if err := dfb.Destroy(); err != nil {
		t.Errorf("second Destroy returned error: %v", err)
	}
	if got := fake.callCount(IOCTLModeDestroyDumb); got != 1 {
		t.Errorf("DestroyDumb called %d times after re-Destroy, want 1", got)
	}
}

// TestAddFBFailureDestroysDumbBuffer ensures a dumb buffer is not leaked when
// AddFB fails after CreateFB succeeded.
func TestAddFBFailureDestroysDumbBuffer(t *testing.T) {
	fake := newFakeDRM()
	fake.install(t)
	fake.fail(IOCTLModeAddFB)
	file := newFD(t)

	_, err := NewDumbFramebuffer(file, 640, 480, 24, 32)
	if err == nil {
		t.Fatal("expected AddFB failure to propagate")
	}
	if fake.liveBOs() != 0 {
		t.Errorf("dumb buffer leaked after AddFB failure: %d live", fake.liveBOs())
	}
	if fake.callCount(IOCTLModeDestroyDumb) != 1 {
		t.Errorf("DestroyDumb should run once on AddFB failure, got %d",
			fake.callCount(IOCTLModeDestroyDumb))
	}
	// No framebuffer was ever created, so RmFB must not be attempted.
	if fake.callCount(IOCTLModeRmFB) != 0 {
		t.Errorf("RmFB should not run on AddFB failure, got %d",
			fake.callCount(IOCTLModeRmFB))
	}
}

// TestMapDumbFailureReleasesEverything ensures that when MapDumb fails both the
// framebuffer and the dumb buffer are torn down, with no swallowed error.
func TestMapDumbFailureReleasesEverything(t *testing.T) {
	fake := newFakeDRM()
	fake.install(t)
	fake.fail(IOCTLModeMapDumb)
	file := newFD(t)

	_, err := NewDumbFramebuffer(file, 640, 480, 24, 32)
	if err == nil {
		t.Fatal("expected MapDumb failure to propagate")
	}
	if fake.liveBOs() != 0 {
		t.Errorf("dumb buffer leaked after MapDumb failure: %d live", fake.liveBOs())
	}
	if fake.liveFBs() != 0 {
		t.Errorf("framebuffer leaked after MapDumb failure: %d live", fake.liveFBs())
	}
	if fake.callCount(IOCTLModeRmFB) != 1 {
		t.Errorf("RmFB should run once on MapDumb failure, got %d",
			fake.callCount(IOCTLModeRmFB))
	}
	if fake.callCount(IOCTLModeDestroyDumb) != 1 {
		t.Errorf("DestroyDumb should run once on MapDumb failure, got %d",
			fake.callCount(IOCTLModeDestroyDumb))
	}
}

// TestDestroySurfacesTeardownErrors verifies RmFB/DestroyDumb failures are
// returned rather than silently ignored.
func TestDestroySurfacesTeardownErrors(t *testing.T) {
	t.Run("RmFB fails", func(t *testing.T) {
		fake := newFakeDRM()
		fake.install(t)
		file := newFD(t)
		dfb, err := NewDumbFramebuffer(file, 320, 240, 24, 32)
		if err != nil {
			t.Fatalf("NewDumbFramebuffer: %v", err)
		}
		fake.fail(IOCTLModeRmFB)

		err = dfb.Destroy()
		if err == nil {
			t.Fatal("expected RmFB error to be surfaced")
		}
		// DestroyDumb must still run even though RmFB failed.
		if fake.callCount(IOCTLModeDestroyDumb) != 1 {
			t.Errorf("DestroyDumb should still run after RmFB failure, got %d",
				fake.callCount(IOCTLModeDestroyDumb))
		}
		if fake.liveBOs() != 0 {
			t.Errorf("dumb buffer should still be destroyed, %d live", fake.liveBOs())
		}
	})

	t.Run("DestroyDumb fails", func(t *testing.T) {
		fake := newFakeDRM()
		fake.install(t)
		file := newFD(t)
		dfb, err := NewDumbFramebuffer(file, 320, 240, 24, 32)
		if err != nil {
			t.Fatalf("NewDumbFramebuffer: %v", err)
		}
		fake.fail(IOCTLModeDestroyDumb)

		if err := dfb.Destroy(); err == nil {
			t.Fatal("expected DestroyDumb error to be surfaced")
		}
	})

	t.Run("both fail", func(t *testing.T) {
		fake := newFakeDRM()
		fake.install(t)
		file := newFD(t)
		dfb, err := NewDumbFramebuffer(file, 320, 240, 24, 32)
		if err != nil {
			t.Fatalf("NewDumbFramebuffer: %v", err)
		}
		fake.fail(IOCTLModeRmFB)
		fake.fail(IOCTLModeDestroyDumb)

		err = dfb.Destroy()
		if err == nil {
			t.Fatal("expected combined teardown error")
		}
		// A joined error must mention both failures.
		msg := err.Error()
		if !contains(msg, "framebuffer") || !contains(msg, "dumb buffer") {
			t.Errorf("combined error missing a cause: %q", msg)
		}
	})
}

// TestCreateFBFailureNoResources checks the earliest failure path leaves
// nothing allocated.
func TestCreateFBFailureNoResources(t *testing.T) {
	fake := newFakeDRM()
	fake.install(t)
	fake.fail(IOCTLModeCreateDumb)
	file := newFD(t)

	if _, err := NewDumbFramebuffer(file, 640, 480, 24, 32); err == nil {
		t.Fatal("expected CreateFB failure")
	}
	if fake.liveBOs() != 0 || fake.liveFBs() != 0 {
		t.Fatalf("unexpected live resources: bo=%d fb=%d", fake.liveBOs(), fake.liveFBs())
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
