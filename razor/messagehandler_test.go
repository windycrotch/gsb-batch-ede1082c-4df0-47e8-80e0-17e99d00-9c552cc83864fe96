package razor

import (
	"sync"
	"testing"
	"time"
)

// TestMessageHandler_ProcessesAllImmediateMessages mirrors the SFU usage pattern:
// a periodic timer plus many back-to-back immediate commands, some of which cancel
// other pending whats. Every immediate command must be observed, in send order.
func TestMessageHandler_ProcessesAllImmediateMessages(t *testing.T) {
	logger := NewLogger(LoggingLevelOff, false)

	var mu sync.Mutex
	seen := make([]int, 0)

	var mh *MessageHandler[int, int]

	mh = NewMessageHandler[int, int](logger, "test", 1024, func(what int, payload *int) bool {
		// Periodic command re-arms itself like sfuReapServers, but is excluded from
		// the ordering assertions below.
		if what == 1000 {
			mh.Timeout(1000, nil, 5*time.Millisecond)
			return true
		}

		mu.Lock()
		seen = append(seen, what)
		mu.Unlock()
		return true
	})

	mh.Loop(nil)
	mh.Timeout(1000, nil, 5*time.Millisecond)

	const n = 50
	for i := 0; i < n; i++ {
		v := i
		mh.Send(1, &v) // "add"
		// Occasionally cancel a different what, exercising RemoveMessagesOfWhat.
		mh.Cancel(999)
		mh.Send(2, &v) // "remove"
	}

	// Allow the processing loop to drain everything.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := len(seen)
		mu.Unlock()
		if done >= 2*n {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	mh.Abort()

	mu.Lock()
	defer mu.Unlock()

	if len(seen) != 2*n {
		t.Fatalf("expected %d immediate messages processed, got %d", 2*n, len(seen))
	}

	// Ordering: each "add"(1) must be immediately followed by its "remove"(2).
	for i := 0; i < n; i++ {
		if seen[2*i] != 1 || seen[2*i+1] != 2 {
			lo, hi := max(0, 2*i-2), min(len(seen), 2*i+2)
			t.Fatalf("message order broken at index %d: %v", i, seen[lo:hi])
		}
	}
}
