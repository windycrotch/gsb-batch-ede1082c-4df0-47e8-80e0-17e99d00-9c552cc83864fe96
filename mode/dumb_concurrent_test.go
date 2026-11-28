package mode

import (
	"sync"
	"testing"
)

// TestConcurrentLifecycle hammers the create-map-destroy sequence from many
// goroutines at once. Each framebuffer must get a distinct handle and id (no
// handle overwriting) and every allocated resource must be released (no
// tearing down another goroutine's buffer). Run with -race.
func TestConcurrentLifecycle(t *testing.T) {
	fake := newFakeDRM()
	fake.install(t)
	file := newFD(t)

	const goroutines = 32
	const iterations = 25

	var wg sync.WaitGroup
	errCh := make(chan error, goroutines*iterations)
	seenHandles := sync.Map{} // handle -> struct{}{}
	seenIDs := sync.Map{}

	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				dfb, err := NewDumbFramebuffer(file, 64, 64, 24, 32)
				if err != nil {
					errCh <- err
					return
				}
				// A handle must never be handed to two live framebuffers.
				if _, loaded := seenHandles.LoadOrStore(dfb.FB.Handle, struct{}{}); loaded {
					errCh <- duplicateError("dumb handle", dfb.FB.Handle)
				}
				if _, loaded := seenIDs.LoadOrStore(dfb.ID, struct{}{}); loaded {
					errCh <- duplicateError("framebuffer id", dfb.ID)
				}
				if err := dfb.Destroy(); err != nil {
					errCh <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Error(err)
	}

	if got := fake.liveBOs(); got != 0 {
		t.Errorf("concurrent run left %d dumb buffers live", got)
	}
	if got := fake.liveFBs(); got != 0 {
		t.Errorf("concurrent run left %d framebuffers live", got)
	}

	want := goroutines * iterations
	handles := countKeys(&seenHandles)
	ids := countKeys(&seenIDs)
	if handles != want {
		t.Errorf("saw %d distinct handles, want %d", handles, want)
	}
	if ids != want {
		t.Errorf("saw %d distinct framebuffer ids, want %d", ids, want)
	}
}

// TestConcurrentCreateAndEnumeration models the requirement that buffer
// creation on a card and enumeration of that card run concurrently without
// corrupting each other's state. The fake is shared and mutex-protected; the
// lifecycle must end with zero leaked resources.
func TestConcurrentCreateAndEnumeration(t *testing.T) {
	fake := newFakeDRM()
	fake.install(t)
	file := newFD(t)

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Buffer creators/destroyers.
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				dfb, err := NewDumbFramebuffer(file, 32, 32, 24, 32)
				if err != nil {
					t.Errorf("NewDumbFramebuffer: %v", err)
					return
				}
				if err := dfb.Destroy(); err != nil {
					t.Errorf("Destroy: %v", err)
					return
				}
			}
		}()
	}

	// Enumeration-style activity: plain CreateFB calls that create and destroy
	// dumb buffers on the same shared device, interleaved with the lifecycle.
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				fb, err := CreateFB(file, 16, 16, 32)
				if err != nil {
					t.Errorf("CreateFB: %v", err)
					return
				}
				if err := DestroyDumb(file, fb.Handle); err != nil {
					t.Errorf("DestroyDumb: %v", err)
					return
				}
			}
		}()
	}

	// Let the mix run briefly then stop and wait.
	for i := 0; i < 200; i++ {
		_ = fake.callCount(IOCTLModeCreateDumb)
	}
	close(stop)
	wg.Wait()

	if got := fake.liveBOs(); got != 0 {
		t.Errorf("mixed workload left %d dumb buffers live", got)
	}
	if got := fake.liveFBs(); got != 0 {
		t.Errorf("mixed workload left %d framebuffers live", got)
	}
}

func countKeys(m *sync.Map) int {
	n := 0
	m.Range(func(_, _ interface{}) bool {
		n++
		return true
	})
	return n
}

type dupErr struct {
	kind string
	id   uint32
}

func (e dupErr) Error() string {
	return "duplicate " + e.kind
}

func duplicateError(kind string, id uint32) error {
	return dupErr{kind: kind, id: id}
}
