package main

import (
	"encoding/binary"
	"testing"
	"time"
)

// box is one parsed ISO BMFF box: its four-character type and the bytes
// following the size/type header.
type box struct {
	typ  string
	body []byte
}

// parseBoxes walks the top-level boxes in an MP4 buffer.
func parseBoxes(t *testing.T, buf []byte) []box {
	t.Helper()

	var boxes []box
	for len(buf) >= 8 {
		size := int(binary.BigEndian.Uint32(buf[:4]))
		if size < 8 || size > len(buf) {
			t.Fatalf("invalid box size %d (remaining %d bytes)", size, len(buf))
		}
		boxes = append(boxes, box{
			typ:  string(buf[4:8]),
			body: append([]byte(nil), buf[8:size]...),
		})
		buf = buf[size:]
	}
	if len(buf) != 0 {
		t.Fatalf("%d trailing bytes after parsing boxes", len(buf))
	}
	return boxes
}

func findBox(t *testing.T, boxes []box, typ string) box {
	t.Helper()
	for _, b := range boxes {
		if b.typ == typ {
			return b
		}
	}
	t.Fatalf("box %q not found", typ)
	return box{}
}

// fragmentInfo describes one MOOF+MDAT media fragment.
type fragmentInfo struct {
	seq        uint32
	baseDecode uint64
	nal        []byte
	trunFlags  uint32
	sampleSize uint32
}

// parseFragment parses a media fragment buffer into its sequence number,
// TFDT base media decode time, trun fields and the encapsulated NAL unit.
func parseFragment(t *testing.T, buf []byte) fragmentInfo {
	t.Helper()

	boxes := parseBoxes(t, buf)
	if len(boxes) != 2 || boxes[0].typ != "moof" || boxes[1].typ != "mdat" {
		t.Fatalf("expected moof+mdat fragment, got %v", boxTypes(boxes))
	}

	moofChildren := parseBoxes(t, boxes[0].body)
	mfhd := findBox(t, moofChildren, "mfhd")
	// mfhd body: version/flags (4 bytes) then sequence number (4 bytes).
	seq := binary.BigEndian.Uint32(mfhd.body[4:])

	traf := findBox(t, moofChildren, "traf")
	trafChildren := parseBoxes(t, traf.body)

	tfdt := findBox(t, trafChildren, "tfdt")
	// version 1 (0x01000000) followed by a 64-bit decode time.
	if got := binary.BigEndian.Uint32(tfdt.body); got != 0x01000000 {
		t.Fatalf("unexpected tfdt version/flags: %#08x", got)
	}
	baseDecode := binary.BigEndian.Uint64(tfdt.body[4:])

	// trun body layout (24 bytes):
	//   0: version/flags       4: sample count     8: data offset
	//  12: first sample flags 16: sample duration 20: sample size
	trun := findBox(t, trafChildren, "trun")
	if len(trun.body) < 24 {
		t.Fatalf("trun body too short: %d bytes", len(trun.body))
	}
	trunFlags := binary.BigEndian.Uint32(trun.body[12:])
	sampleSize := binary.BigEndian.Uint32(trun.body[20:])

	mdat := boxes[1].body
	if len(mdat) < 4 {
		t.Fatal("mdat too short")
	}
	nalLen := binary.BigEndian.Uint32(mdat[:4])
	if int(nalLen) != len(mdat)-4 {
		t.Fatalf("mdat length field %d does not match body %d",
			nalLen, len(mdat)-4)
	}

	return fragmentInfo{
		seq:        seq,
		baseDecode: baseDecode,
		nal:        append([]byte(nil), mdat[4:]...),
		trunFlags:  trunFlags,
		sampleSize: sampleSize,
	}
}

func boxTypes(boxes []box) []string {
	types := make([]string, len(boxes))
	for i, b := range boxes {
		types[i] = b.typ
	}
	return types
}

// --- Test NAL constructors -------------------------------------------------

func idrNAL(payload byte) []byte {
	return []byte{0x00, 0x00, 0x00, 0x01, 0x65, payload}
}

func pNAL(payload byte) []byte {
	return []byte{0x00, 0x00, 0x00, 0x01, 0x41, payload}
}

// --- Hub test helpers ------------------------------------------------------

func newTestHub(t *testing.T) *hub {
	t.Helper()
	h := newHub(frameWidth, frameHeight)
	go h.run()
	t.Cleanup(h.Close)
	return h
}

func registerViewer(t *testing.T, h *hub) *viewer {
	t.Helper()
	v := h.newViewer()
	if !h.add(v) {
		t.Fatal("failed to register viewer")
	}
	// Every new session must immediately receive an initialization segment.
	initSeg := recv(t, v, time.Second)
	boxes := parseBoxes(t, initSeg)
	if len(boxes) < 2 || boxes[0].typ != "ftyp" || boxes[1].typ != "moov" {
		t.Fatalf("expected ftyp+moov init segment, got %v", boxTypes(boxes))
	}
	return v
}

func recv(t *testing.T, v *viewer, timeout time.Duration) []byte {
	t.Helper()
	select {
	case b, ok := <-v.out:
		if !ok {
			t.Fatal("viewer fragment channel was closed")
		}
		return b
	case <-time.After(timeout):
		t.Fatal("timed out waiting for fragment")
		return nil
	}
}

// assertNoFragment verifies no fragment is queued after the hub has
// finished processing everything ingested so far.
func assertNoFragment(t *testing.T, h *hub, v *viewer) {
	t.Helper()
	h.sync(func() {})
	select {
	case b, ok := <-v.out:
		if ok {
			t.Fatalf("unexpected fragment delivered before keyframe: %d bytes", len(b))
		}
		t.Fatal("viewer was dropped before receiving a keyframe")
	default:
	}
}

func eventually(t *testing.T, timeout time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", timeout)
}
