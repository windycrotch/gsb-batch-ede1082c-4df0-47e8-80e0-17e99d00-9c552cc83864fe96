package main

import (
	"runtime"
	"sync"
	"testing"
	"time"
)

// TestKeyframeGate: a new viewer must receive nothing until an IDR key
// frame arrives; P frames before that keyframe are suppressed.
func TestKeyframeGate(t *testing.T) {
	h := newTestHub(t)
	v := registerViewer(t, h)

	// P frames before any keyframe must not be delivered.
	h.ingest(pNAL(0x10))
	h.ingest(pNAL(0x11))
	assertNoFragment(t, h, v)

	// The IDR is the first delivered media fragment and must carry the
	// keyframe sample flags.
	h.ingest(idrNAL(0x20))
	frag := parseFragment(t, recv(t, v, time.Second))
	if frag.nal[0]&0x1f != nalTypeIDRCodedSlice {
		t.Fatalf("first fragment is not an IDR: %#x", frag.nal[0])
	}
	if frag.trunFlags != 0x02000000 {
		t.Fatalf("IDR trun flags = %#08x, want keyframe flags", frag.trunFlags)
	}

	// Subsequent P frames now flow.
	h.ingest(pNAL(0x12))
	frag2 := parseFragment(t, recv(t, v, time.Second))
	if frag2.nal[0]&0x1f != nalTypeNonIDRCodedSlice {
		t.Fatalf("second fragment is not a P slice: %#x", frag2.nal[0])
	}
	if frag2.trunFlags != 0x01010000 {
		t.Fatalf("P trun flags = %#08x", frag2.trunFlags)
	}
}

// TestSequenceAndDecodeTimeMonotonic: within one session the mfhd
// sequence number and the tfdt base media decode time must be strictly
// increasing with no repeats or gaps in ordering.
func TestSequenceAndDecodeTimeMonotonic(t *testing.T) {
	h := newTestHub(t)
	v := registerViewer(t, h)

	h.ingest(idrNAL(0x01))
	const count = 25
	for i := 0; i < count; i++ {
		h.ingest(pNAL(byte(i + 2)))
	}

	var prevSeq uint32
	var prevTD uint64
	for i := 0; i < count+1; i++ {
		frag := parseFragment(t, recv(t, v, time.Second))

		if i == 0 && frag.seq != 1 {
			t.Fatalf("first sequence number = %d, want 1", frag.seq)
		}
		if i > 0 && frag.seq <= prevSeq {
			t.Fatalf("sequence number regressed: prev=%d got=%d",
				prevSeq, frag.seq)
		}
		if i > 0 && frag.baseDecode <= prevTD {
			t.Fatalf("decode time regressed: prev=%d got=%d",
				prevTD, frag.baseDecode)
		}
		if got, want := frag.baseDecode, uint64(330)*uint64(frag.seq); got != want {
			t.Fatalf("tfdt=%d, want 330*seq=%d", got, want)
		}

		prevSeq = frag.seq
		prevTD = frag.baseDecode
	}

	if got, want := prevSeq, uint32(count+1); got != want {
		t.Fatalf("final seq = %d, want %d", got, want)
	}
}

// TestReconnectStartsFresh: a reconnecting viewer gets a brand-new
// session whose sequence numbers and keyframe state start over.
func TestReconnectStartsFresh(t *testing.T) {
	h := newTestHub(t)

	// First session: advance well past the initial keyframe.
	old := registerViewer(t, h)
	h.ingest(idrNAL(0x01))
	h.ingest(pNAL(0x02))
	h.ingest(pNAL(0x03))
	for i := 1; i <= 3; i++ {
		frag := parseFragment(t, recv(t, old, time.Second))
		if frag.seq != uint32(i) {
			t.Fatalf("old session seq = %d, want %d", frag.seq, i)
		}
	}

	// Old viewer goes away.
	h.remove(old)
	eventually(t, time.Second, func() bool { return h.viewerCount() == 0 })

	// New session: no inherited keyframe state, seq restarts at 1.
	fresh := registerViewer(t, h)
	h.ingest(pNAL(0x04)) // P before keyframe must be suppressed again
	assertNoFragment(t, h, fresh)

	h.ingest(idrNAL(0x05))
	first := parseFragment(t, recv(t, fresh, time.Second))
	if first.seq != 1 {
		t.Fatalf("reconnected session starts at seq=%d, want 1", first.seq)
	}
	if first.nal[1] != 0x05 {
		t.Fatalf("reconnected session did not start on the new IDR: payload=%#x",
			first.nal[1])
	}
}

// TestOldSessionFramesDoNotCross: fragments generated after a viewer
// disconnects must never reach the replacement session, even if the old
// session's queue still held data.
func TestOldSessionFramesDoNotCross(t *testing.T) {
	h := newTestHub(t)

	old := registerViewer(t, h)
	h.ingest(idrNAL(0x01))
	recv(t, old, time.Second)

	// Fill the old session's queue without draining it, then disconnect.
	h.remove(old)

	// Frames broadcast after disconnect are dropped for the old session;
	// they must not be replayed to anyone new.
	h.ingest(pNAL(0x06))
	h.ingest(idrNAL(0x07))
	h.ingest(pNAL(0x08))

	fresh := registerViewer(t, h)
	assertNoFragment(t, h, fresh) // nothing buffered from the old timeline

	h.ingest(idrNAL(0x09))
	first := parseFragment(t, recv(t, fresh, time.Second))
	if first.nal[1] != 0x09 {
		t.Fatalf("new session received stale frame %#x, want fresh IDR 0x09",
			first.nal[1])
	}
	if first.seq != 1 {
		t.Fatalf("new session seq = %d, want 1", first.seq)
	}

	// Old session must not have accepted any post-disconnect fragment:
	// its channel is closed; reads return ok=false.
	if _, ok := <-old.out; ok {
		t.Fatal("old session unexpectedly still open")
	}
}

// TestIdempotentRemove: removing the same viewer repeatedly, removing an
// unknown viewer, and double-closing must never panic or double-close.
func TestIdempotentRemove(t *testing.T) {
	h := newTestHub(t)
	v := registerViewer(t, h)

	unknown := h.newViewer()

	for i := 0; i < 5; i++ {
		h.remove(v)       // repeated removal of same viewer
		h.remove(unknown) // never-registered viewer
	}
	eventually(t, time.Second, func() bool { return h.viewerCount() == 0 })

	// Repeated release of the session itself must be a no-op.
	v.close()
	v.close()

	// A still-registered viewer is unaffected by the removals above.
	other := registerViewer(t, h)
	h.ingest(idrNAL(0x0a))
	frag := parseFragment(t, recv(t, other, time.Second))
	if frag.seq != 1 {
		t.Fatalf("unaffected viewer seq = %d, want 1", frag.seq)
	}
}

// TestConcurrentRegisterDisconnectReconnect: many viewers registering,
// disconnecting and reconnecting concurrently must not corrupt hub
// state, must not panic, and each viewer's fragments stay its own.
func TestConcurrentRegisterDisconnectReconnect(t *testing.T) {
	h := newTestHub(t)

	const viewers = 12
	const rounds = 8

	var wg sync.WaitGroup
	for i := 0; i < viewers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				v := h.newViewer()
				if !h.add(v) {
					return
				}
				// Drain init segment.
				<-v.out

				// P frame while no keyframe is known: must be gated.
				h.ingest(pNAL(byte(id)))

				// The first media fragment for every fresh session
				// must be an IDR at sequence number 1, regardless of
				// which concurrent viewer's keyframe unlocks it.
				h.ingest(idrNAL(byte(id)))
				first := parseFragment(t, recv(t, v, time.Second))
				if first.seq != 1 {
					t.Errorf("viewer %d round %d: first seq=%d want 1",
						id, r, first.seq)
					return
				}
				if first.nal[0]&0x1f != nalTypeIDRCodedSlice {
					t.Errorf("viewer %d round %d: did not start on IDR",
						id, r)
					return
				}

				// The session's own timeline then advances in order.
				// Another goroutine's IDR may interleave on the shared
				// broadcast, so only the sequence continuity is asserted;
				// the frame must still be a decodable slice NAL.
				h.ingest(pNAL(byte(0x80 + id)))
				second := parseFragment(t, recv(t, v, time.Second))
				if second.seq != 2 {
					t.Errorf("viewer %d round %d: second seq=%d want 2",
						id, r, second.seq)
					return
				}
				switch second.nal[0] & 0x1f {
				case nalTypeIDRCodedSlice, nalTypeNonIDRCodedSlice:
				default:
					t.Errorf("viewer %d round %d: second fragment is not a slice NAL",
						id, r)
					return
				}

				h.remove(v)
				h.remove(v) // double removal must be harmless
			}
		}(i)
	}
	wg.Wait()

	eventually(t, time.Second, func() bool { return h.viewerCount() == 0 })
}

// TestSlowViewerDroppedOthersUnaffected: a viewer whose queue fills is
// dropped while every other viewer keeps receiving in order.
func TestSlowViewerDroppedOthersUnaffected(t *testing.T) {
	h := newTestHub(t)

	slow := registerViewer(t, h)
	fast := registerViewer(t, h)

	// First keyframe both can hold.
	h.ingest(idrNAL(0x30))
	recv(t, slow, time.Second)
	recv(t, fast, time.Second)

	// Saturate the slow viewer's queue and one extra frame overflows it.
	for i := 0; i < fragmentQueueDepth+5; i++ {
		h.ingest(pNAL(byte(0x40 + i)))
	}

	// Fast viewer drains everything; sequence must stay strictly increasing.
	prev := uint32(1)
	for i := 0; i < fragmentQueueDepth+5; i++ {
		frag := parseFragment(t, recv(t, fast, 2*time.Second))
		if frag.seq != prev+1 {
			t.Fatalf("fast viewer sequence gap: prev=%d got=%d",
				prev, frag.seq)
		}
		prev = frag.seq
	}

	// Slow viewer is eventually removed without taking the hub down.
	eventually(t, time.Second, func() bool { return h.viewerCount() == 1 })
	h.sync(func() {
		if _, ok := h.viewers[slow.id]; ok {
			t.Fatal("slow viewer was not removed")
		}
		if _, ok := h.viewers[fast.id]; !ok {
			t.Fatal("fast viewer was removed by mistake")
		}
	})

	// Life goes on for the surviving viewer.
	h.ingest(idrNAL(0x70))
	frag := parseFragment(t, recv(t, fast, time.Second))
	if frag.seq != prev+1 {
		t.Fatalf("surviving viewer sequence broke: prev=%d got=%d",
			prev, frag.seq)
	}
}

// TestHubShutdownReleasesAll: closing the hub releases every viewer and
// in-flight registration/unregistration calls cannot panic.
func TestHubShutdownReleasesAll(t *testing.T) {
	h := newHub(frameWidth, frameHeight)
	go h.run()

	var viewers []*viewer
	for i := 0; i < 5; i++ {
		v := h.newViewer()
		if !h.add(v) {
			t.Fatal("registration before shutdown failed")
		}
		<-v.out
		viewers = append(viewers, v)
	}

	h.Close()
	h.Close() // idempotent

	// Every session channel is eventually closed.
	deadline := time.Now().Add(time.Second)
	for _, v := range viewers {
		for time.Now().Before(deadline) {
			select {
			case _, ok := <-v.out:
				if !ok {
					goto next
				}
			default:
				time.Sleep(2 * time.Millisecond)
			}
		}
		t.Fatalf("viewer %d not released after shutdown", v.id)
	next:
	}

	// Calls after shutdown must return cleanly rather than block/panic.
	if h.add(h.newViewer()) {
		t.Fatal("registration succeeded after shutdown")
	}
	h.remove(h.newViewer())
	h.ingest(idrNAL(0x01))
	runtime.Gosched()
}

// TestNonVCLNALsIgnored: SPS/PPS and other non slice NAL types must not
// be streamed as media fragments.
func TestNonVCLNALsIgnored(t *testing.T) {
	h := newTestHub(t)
	v := registerViewer(t, h)

	sps := []byte{0, 0, 0, 1, 0x67, 0x42, 0x00, 0x0a}
	pps := []byte{0, 0, 0, 1, 0x68, 0xce, 0x3c, 0x80}
	h.ingest(sps)
	h.ingest(pps)
	assertNoFragment(t, h, v)

	h.ingest(idrNAL(0x31))
	first := parseFragment(t, recv(t, v, time.Second))
	if first.seq != 1 || first.nal[0]&0x1f != nalTypeIDRCodedSlice {
		t.Fatal("first deliverable fragment should be the IDR at seq 1")
	}
}
