// BerryMSE: Low-latency live video via Media Source Extensions (MSE)
// Copyright (C) 2020 Chris Hiszpanski
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as
// published by the Free Software Foundation, either version 3 of the
// License, or (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package main

import (
	"bytes"
	"sync"
	"sync/atomic"
)

const (
	nalTypeNonIDRCodedSlice = 1
	nalTypeIDRCodedSlice    = 5

	// fragmentQueueDepth is the number of outbound MP4 fragments a
	// viewer may buffer before it is considered too slow and dropped.
	fragmentQueueDepth = 30

	// Stream geometry, embedded in every viewer's initialization segment.
	frameWidth  uint16 = 1280
	frameHeight uint16 = 720
)

// viewer is one playback session: exactly one websocket connection owns
// exactly one viewer. The fragment sequence number and keyframe state are
// private to the viewer and are never shared, so reconnecting always
// starts a brand-new session that cannot inherit state or late frames
// from the connection it replaces.
type viewer struct {
	id   int64
	out  chan []byte
	stop chan struct{}

	closeOnce sync.Once

	// seq is the sequence number of the next MP4 fragment (1-based,
	// per session). It is touched only by the hub's run goroutine.
	seq int

	// haveIDR is the keyframe gate: no media fragment is enqueued
	// until an IDR frame has arrived for this viewer.
	haveIDR bool
}

func newViewer(id int64) *viewer {
	return &viewer{
		id:   id,
		out:  make(chan []byte, fragmentQueueDepth),
		stop: make(chan struct{}),
		seq:  1,
	}
}

// enqueue hands a fragment to the connection's write pump. It never
// blocks: a full queue means the viewer cannot keep up and must be
// dropped. Only the hub's run goroutine calls enqueue, and only that
// goroutine closes the channels, so no send-on-closed-channel race is
// possible.
func (v *viewer) enqueue(b []byte) bool {
	select {
	case <-v.stop:
		return false
	default:
	}
	select {
	case v.out <- b:
		return true
	case <-v.stop:
		return false
	default:
		return false
	}
}

// close releases the session exactly once. Repeated calls are no-ops.
func (v *viewer) close() {
	v.closeOnce.Do(func() {
		close(v.stop)
		close(v.out)
	})
}

// hub operation kinds.
type opKind int

const (
	opRegister opKind = iota
	opUnregister
	opNAL
	opControl
	opShutdown
)

// hubOp is one unit of work for the hub goroutine. Every state change
// goes through the single ops channel, so operations take effect in the
// exact FIFO order they were submitted: a frame ingested before a
// reconnect can never be applied to the new session, and a disconnect
// cannot overtake an in-flight registration.
type hubOp struct {
	kind   opKind
	viewer *viewer
	nal    []byte
	fn     func()
}

// hub maintains the set of active viewers and fans NAL units out as MP4
// fragments. All mutable state lives behind the run goroutine and is
// reachable only via the FIFO ops channel, so concurrent registrations,
// disconnects and reconnects cannot interleave or corrupt each other.
type hub struct {
	viewers map[int64]*viewer

	ops  chan hubOp
	done chan struct{}

	closed atomic.Bool

	closeOnce sync.Once
	nextID    int64

	width  uint16
	height uint16
}

// newHub instantiates a new hub.
func newHub(width, height uint16) *hub {
	return &hub{
		viewers: make(map[int64]*viewer),
		ops:     make(chan hubOp, 32),
		done:    make(chan struct{}),
		width:   width,
		height:  height,
	}
}

// newViewer allocates a fresh playback session. Safe for concurrent use.
func (h *hub) newViewer() *viewer {
	return newViewer(atomic.AddInt64(&h.nextID, 1))
}

// run is the sole owner of hub state. It returns after shutdown.
func (h *hub) run() {
	for op := range h.ops {
		switch op.kind {
		case opRegister:
			h.handleRegister(op.viewer)
		case opUnregister:
			h.drop(op.viewer)
		case opNAL:
			h.broadcast(op.nal)
		case opControl:
			op.fn()
		case opShutdown:
			for id, v := range h.viewers {
				delete(h.viewers, id)
				v.close()
			}
			return
		}
	}
}

func (h *hub) handleRegister(v *viewer) {
	// Defensive: a duplicate registration for the same session id must
	// never overwrite or reset an existing viewer.
	if _, exists := h.viewers[v.id]; exists {
		return
	}
	h.viewers[v.id] = v

	// Every session starts with an initialization segment so the
	// browser can construct its SourceBuffer.
	var init bytes.Buffer
	writeFTYP(&init)
	writeMOOV(&init, h.width, h.height)
	if !v.enqueue(init.Bytes()) {
		h.drop(v)
	}
}

// drop removes a viewer and releases its session. It is idempotent:
// removing the same viewer repeatedly, or removing a viewer that was
// never registered, is a no-op and can never panic or double-close.
func (h *hub) drop(v *viewer) {
	if _, ok := h.viewers[v.id]; !ok {
		return
	}
	delete(h.viewers, v.id)
	v.close()
}

// broadcast packages one NAL unit as an MP4 fragment for every viewer
// that is allowed to receive it.
func (h *hub) broadcast(nal []byte) {
	nal = trimStartCode(nal)
	if len(nal) == 0 {
		return
	}
	nalType := nal[0] & 0x1f
	if nalType != nalTypeIDRCodedSlice &&
		nalType != nalTypeNonIDRCodedSlice {
		// Parameter sets and other non-VCL NALs are not streamed.
		return
	}

	for _, v := range h.viewers {
		if nalType == nalTypeIDRCodedSlice {
			// A keyframe is always a valid decodable starting point.
			v.haveIDR = true
		} else if !v.haveIDR {
			// Wait for a keyframe: sending a P frame first would leave
			// the viewer with no decodable picture (black screen).
			continue
		}

		var frag bytes.Buffer
		writeMOOF(&frag, v.seq, nal)
		writeMDAT(&frag, nal)

		if !v.enqueue(frag.Bytes()) {
			// Slow viewer: remove only this one; every other viewer
			// keeps streaming unaffected.
			h.drop(v)
			continue
		}

		// Advance only after the fragment is safely queued, so the
		// sequence number (and the derived TFDT decode time) can never
		// repeat or go backwards within the session.
		v.seq++
	}
}

// submit enqueues an operation, preserving FIFO ordering. It returns
// false once the hub has been shut down.
func (h *hub) submit(op hubOp) bool {
	if h.closed.Load() {
		return false
	}
	select {
	case h.ops <- op:
		return true
	case <-h.done:
		return false
	}
}

// add registers a viewer, delivering its initialization segment. It
// returns false once the hub has been shut down.
func (h *hub) add(v *viewer) bool {
	return h.submit(hubOp{kind: opRegister, viewer: v})
}

// remove unregisters a viewer. It is safe to call any number of times,
// including for a viewer that was never registered or that has already
// been removed; such calls are ignored without side effects.
func (h *hub) remove(v *viewer) {
	h.submit(hubOp{kind: opUnregister, viewer: v})
}

// ingest feeds a NAL unit from the camera source into the hub.
func (h *hub) ingest(nal []byte) {
	h.submit(hubOp{kind: opNAL, nal: nal})
}

// Close stops the hub and releases every viewer. Idempotent.
func (h *hub) Close() {
	h.closeOnce.Do(func() {
		// Reject every subsequent submit deterministically, then ask
		// run to drain. The ops channel has spare room at this point
		// because all submitters now observe closed == true.
		h.closed.Store(true)
		close(h.done)
		h.ops <- hubOp{kind: opShutdown}
	})
}

// sync runs fn inside the hub goroutine and blocks until it completes.
// FIFO ordering guarantees every operation submitted before sync has
// taken effect when fn runs. It is a test helper for observing hub
// state without data races.
func (h *hub) sync(fn func()) {
	done := make(chan struct{})
	if h.submit(hubOp{
		kind: opControl,
		fn:   func() { defer close(done); fn() },
	}) {
		<-done
	}
}

// viewerCount returns the number of currently registered viewers.
func (h *hub) viewerCount() int {
	var n int
	h.sync(func() { n = len(h.viewers) })
	return n
}

// trimStartCode strips an Annex B start code (3 or 4 byte) from a NAL.
func trimStartCode(nal []byte) []byte {
	if bytes.HasPrefix(nal, []byte{0, 0, 0, 1}) {
		return nal[4:]
	}
	if bytes.HasPrefix(nal, []byte{0, 0, 1}) {
		return nal[3:]
	}
	return nal
}
