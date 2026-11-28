package razor

import (
	"time"
)

type MessageQueueWhat comparable

type MessageQueueItem[MessageQueueWhat, PayloadType any] struct {
	at      time.Time
	what    MessageQueueWhat
	payload *PayloadType

	// seq is a monotonic insertion order used to break ties when two items share
	// the same scheduled time. Without it the heap has no defined order among
	// same-timestamp items, so immediately-sent commands (all stamped time.Now())
	// could be processed out of insertion order (e.g. a remove before its add).
	seq uint64
}

type MessageQueue[What MessageQueueWhat, PayloadType any] struct {
	heap     []MessageQueueItem[What, PayloadType]
	size     uint16
	capacity uint16
	nextSeq  uint64
}

// less defines the min-heap ordering: earlier scheduled time first, and for
// equal times earlier insertion (lower seq) first, which yields FIFO delivery.
func (mq *MessageQueue[What, PayloadType]) less(i, j uint16) bool {
	if mq.heap[i].at.Equal(mq.heap[j].at) {
		return mq.heap[i].seq < mq.heap[j].seq
	}
	return mq.heap[i].at.Before(mq.heap[j].at)
}

func NewMessageQueue[MessageQueueWhat comparable, PayloadType any](capacity uint16) *MessageQueue[MessageQueueWhat, PayloadType] {
	return &MessageQueue[MessageQueueWhat, PayloadType]{
		heap:     make([]MessageQueueItem[MessageQueueWhat, PayloadType], capacity),
		size:     0,
		capacity: capacity,
	}
}

func (mq *MessageQueue[MessageQueueWhat, PayloadType]) CurrentSize() uint16 {
	return mq.size
}

func (mq *MessageQueue[MessageQueueWhat, PayloadType]) Capacity() uint16 {
	return mq.capacity
}

func (mq *MessageQueue[MessageQueueWhat, PayloadType]) TryPush(at time.Time, what MessageQueueWhat, payload *PayloadType) bool {
	Assert(mq.size < mq.capacity)

	if mq.size >= mq.capacity {
		return false
	}

	mq.heap[mq.size] = MessageQueueItem[MessageQueueWhat, PayloadType]{at: at, what: what, payload: payload, seq: mq.nextSeq}
	mq.nextSeq++
	mq.size++

	mq.heapifyUp(mq.size - 1)
	return true
}

func (mq *MessageQueue[MessageQueueWhat, PayloadType]) TryPop() Optional[MessageQueueItem[MessageQueueWhat, PayloadType]] {
	if mq.size == 0 {
		return NilOptional[MessageQueueItem[MessageQueueWhat, PayloadType]]()
	}

	item := mq.heap[0]
	mq.size--
	mq.heap[0] = mq.heap[mq.size]
	mq.heapifyDown(0)

	return NewOptional(item)
}

func (mq *MessageQueue[MessageQueueWhat, PayloadType]) TryPopAtTime(at time.Time) Optional[MessageQueueItem[MessageQueueWhat, PayloadType]] {
	if mq.size == 0 {
		return NilOptional[MessageQueueItem[MessageQueueWhat, PayloadType]]()
	}

	item := mq.heap[0]
	if at.After(item.at) {
		mq.size--
		mq.heap[0] = mq.heap[mq.size]
		mq.heapifyDown(0)

		return NewOptional(item)
	} else {
		return NilOptional[MessageQueueItem[MessageQueueWhat, PayloadType]]()
	}
}

func (mq *MessageQueue[MessageQueueWhat, PayloadType]) TryPeek() Optional[MessageQueueItem[MessageQueueWhat, PayloadType]] {
	if mq.size == 0 {
		return NilOptional[MessageQueueItem[MessageQueueWhat, PayloadType]]()
	}

	item := mq.heap[0]
	return NewOptional(item)
}

func (mq *MessageQueue[MessageQueueWhat, PayloadType]) Clear() {
	// Delete all buffers
	for i := uint16(0); i < mq.size; i++ {
		if mq.heap[i].payload != nil {
			// delete heap[i].payload;
			mq.heap[i].payload = nil
		}
	}

	// Set size to 0
	mq.size = 0
}

func (mq *MessageQueue[WHAT, PayloadType]) RemoveMessagesOfWhat(what WHAT) {
	for i := uint16(0); i < mq.size; {
		if mq.heap[i].what == what {
			// Delete the payload!!
			item := mq.heap[i]
			if item.payload != nil {
				// delete item.payload;
				mq.heap[i].payload = nil
			}

			// Replace the item with the last item
			mq.size--
			if mq.size > 0 {
				mq.heap[i] = mq.heap[mq.size]

				// Restore the heap property in both directions. The replacement
				// element may need to sink (if it is larger than its children) or
				// rise (if it is smaller than its parent). Only sinking previously
				// left the heap invalid, which could strand due messages behind an
				// out-of-order root and stop them ever being popped.
				mq.heapifyDown(i)
				mq.heapifyUp(i)
			}
		} else {
			i++ // Only move to the next item if no removal happened
		}
	}
}

func (mq *MessageQueue[MessageQueueWhat, PayloadType]) heapifyUp(index uint16) {
	for index > 0 {
		parent := (index - 1) / 2
		if mq.less(index, parent) {
			Swap(&mq.heap[index], &mq.heap[parent])
			index = parent
		} else {
			return
		}
	}

}

func (mq *MessageQueue[MessageQueueWhat, PayloadType]) heapifyDown(index uint16) {
	for {
		left := 2*index + 1
		right := 2*index + 2
		smallest := index

		if left < mq.size && mq.less(left, smallest) {
			smallest = left
		}

		if right < mq.size && mq.less(right, smallest) {
			smallest = right
		}

		if smallest == index {
			// Completed!
			return
		}

		Swap(&mq.heap[index], &mq.heap[smallest])
		index = smallest
	}
}
