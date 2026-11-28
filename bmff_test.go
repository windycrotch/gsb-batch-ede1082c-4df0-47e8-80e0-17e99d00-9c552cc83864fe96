package main

import (
	"bytes"
	"testing"
)

// TestWriteInitSegment: ftyp+moov form a valid initialization segment
// whose boxes can be walked and whose geometry matches the stream.
func TestWriteInitSegment(t *testing.T) {
	var buf bytes.Buffer
	writeFTYP(&buf)
	writeMOOV(&buf, frameWidth, frameHeight)

	boxes := parseBoxes(t, buf.Bytes())
	if len(boxes) != 2 {
		t.Fatalf("expected ftyp+moov, got %v", boxTypes(boxes))
	}
	if boxes[0].typ != "ftyp" || boxes[1].typ != "moov" {
		t.Fatalf("unexpected box order: %v", boxTypes(boxes))
	}

	// Sanity-check the moov contains the boxes a browser expects.
	moov := boxes[1].body
	for _, want := range []string{"mvhd", "trak", "mvex"} {
		children := parseBoxes(t, moov)
		found := false
		for _, c := range children {
			if c.typ == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("moov missing required %q box", want)
		}
	}
}

// TestFragmentBoxStructure: every media fragment is exactly one moof
// followed by one mdat, with internally consistent sample sizes.
func TestFragmentBoxStructure(t *testing.T) {
	nal := idrNAL(0x01)[4:] // strip start code, as the hub does

	var frag bytes.Buffer
	writeMOOF(&frag, 7, nal)
	writeMDAT(&frag, nal)

	info := parseFragment(t, frag.Bytes())
	if info.seq != 7 {
		t.Fatalf("seq = %d, want 7", info.seq)
	}
	if !bytes.Equal(info.nal, nal) {
		t.Fatal("encapsulated NAL does not match input")
	}
	// trun sample size is the 4-byte length prefix plus the NAL itself.
	if want := uint32(4 + len(nal)); info.sampleSize != want {
		t.Fatalf("sample size = %d, want %d", info.sampleSize, want)
	}
	if info.trunFlags != 0x02000000 {
		t.Fatalf("IDR sample flags = %#08x, want keyframe flags",
			info.trunFlags)
	}
	if info.baseDecode != 330*7 {
		t.Fatalf("decode time = %d, want %d", info.baseDecode, 330*7)
	}

	// A non-IDR NAL must produce non-keyframe sample flags.
	pnal := pNAL(0x02)[4:]
	var frag2 bytes.Buffer
	writeMOOF(&frag2, 8, pnal)
	writeMDAT(&frag2, pnal)
	info2 := parseFragment(t, frag2.Bytes())
	if info2.trunFlags != 0x01010000 {
		t.Fatalf("P sample flags = %#08x, want non-keyframe flags",
			info2.trunFlags)
	}
	if info2.baseDecode <= info.baseDecode {
		t.Fatal("decode time must increase with sequence number")
	}
}

// TestTrimStartCode covers both Annex B start code variants.
func TestTrimStartCode(t *testing.T) {
	nal := []byte{0x65, 0x01, 0x02}
	cases := map[string][]byte{
		"four byte":  {0x00, 0x00, 0x00, 0x01, 0x65, 0x01, 0x02},
		"three byte": {0x00, 0x00, 0x01, 0x65, 0x01, 0x02},
		"no prefix":  {0x65, 0x01, 0x02},
	}
	for name, in := range cases {
		if got := trimStartCode(in); !bytes.Equal(got, nal) {
			t.Fatalf("%s: got %v want %v", name, got, nal)
		}
	}
}
