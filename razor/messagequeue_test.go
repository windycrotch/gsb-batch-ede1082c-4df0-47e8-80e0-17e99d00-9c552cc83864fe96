package razor

import (
	"testing"
	"time"
)

// TestMessageQueue_RemovePreservesHeapOrder verifies that cancelling a pending
// message does not corrupt heap ordering so that later due messages are stranded.
func TestMessageQueue_RemovePreservesHeapOrder(t *testing.T) {
	mq := NewMessageQueue[int, int](512)
	now := time.Now()
	zero := 0

	// Push a mix of due and future items, interleaved with cancellations, mirroring
	// the SFU's usage (immediate commands plus a periodic timer).
	for cycle := 0; cycle < 50; cycle++ {
		// periodic timer far in the future
		mq.TryPush(now.Add(time.Hour), 999, &zero)

		// a handful of immediate work items
		for j := 0; j < 5; j++ {
			mq.TryPush(now, j, &zero)
		}

		// cancel the timer (the common sfuReapServers Cancel path)
		mq.RemoveMessagesOfWhat(999)
	}

	// Every immediate item must now be pop-able; nothing may be stranded behind a
	// corrupted root.
	popped := 0
	for i := 0; i < 300; i++ {
		opt := mq.TryPopAtTime(now.Add(time.Second))
		if !opt.IsSet {
			break
		}
		if opt.Value.what == 999 {
			t.Fatal("cancelled timer message was popped")
		}
		popped++
	}

	if popped != 250 {
		t.Fatalf("expected 250 immediate items, got %d (size left %d)", popped, mq.CurrentSize())
	}
}

// TestMessageQueue_HeapPropertyAfterArbitraryRemoval stresses removal from
// arbitrary positions with distinct timestamps and asserts min-heap order on the
// surviving elements.
func TestMessageQueue_HeapPropertyAfterArbitraryRemoval(t *testing.T) {
	mq := NewMessageQueue[int, int](128)
	base := time.Now()

	for i := 0; i < 100; i++ {
		v := i
		mq.TryPush(base.Add(time.Duration(i)*time.Millisecond), i, &v)
	}

	// Remove every third "what" (by value == what here) from arbitrary positions.
	for i := 2; i < 100; i += 3 {
		mq.RemoveMessagesOfWhat(i)
	}

	// The surviving items must pop in strictly non-decreasing time order.
	var last time.Time
	count := 0
	for mq.CurrentSize() > 0 {
		opt := mq.TryPop()
		if !opt.IsSet {
			t.Fatal("heap reported empty inconsistently")
		}
		if count > 0 && opt.Value.at.Before(last) {
			t.Fatalf("heap order violated: %v before %v", opt.Value.at, last)
		}
		last = opt.Value.at
		count++
	}

	if count != 67 { // 100 minus 33 removed (2,5,...,98)
		t.Fatalf("expected 67 surviving items, got %d", count)
	}
}
