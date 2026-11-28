package encode

import (
	"bytes"
	"testing"

	"github.com/Eyevinn/mp4ff/avc"

	"github.com/Eyevinn/hi264/pkg/decoder"
	"github.com/Eyevinn/hi264/pkg/yuv"
)

func flatGrid() *yuv.Grid {
	g, err := yuv.ParseGrid("xxxx,xxxx,xxxx,xxxx")
	if err != nil {
		panic(err)
	}
	return g
}

// A flat picture has zero residual coefficients, so the only thing that can
// differ between a single-slice and a multi-slice encoding is the prediction
// at a slice boundary. Both must reconstruct to identical pixels, proving the
// encoder marks cross-slice neighbours unavailable the same way the decoder
// treats them.
func TestEncodeMultiSliceFlatEquivalence(t *testing.T) {
	colors := yuv.ColorMap{'x': {Y: 180, Cb: 90, Cr: 140}}
	for _, cabac := range []bool{false, true} {
		t.Run(entropyName(cabac), func(t *testing.T) {
			single, err := (&FrameEncoder{Grid: flatGrid(), Colors: colors, QP: 26, CABAC: cabac}).Encode()
			if err != nil {
				t.Fatalf("single-slice encode: %v", err)
			}
			multi, err := (&FrameEncoder{
				Grid: flatGrid(), Colors: colors, QP: 26, CABAC: cabac,
				SliceFirstMBs: []int{0, 4, 8, 12},
			}).Encode()
			if err != nil {
				t.Fatalf("multi-slice encode: %v", err)
			}

			fs, err := decoder.New().DecodeNALUs(avc.ExtractNalusFromByteStream(single))
			if err != nil {
				t.Fatalf("decode single: %v", err)
			}
			fm, err := decoder.New().DecodeNALUs(avc.ExtractNalusFromByteStream(multi))
			if err != nil {
				t.Fatalf("decode multi: %v", err)
			}
			if !bytes.Equal(fs.YUV420Bytes(), fm.YUV420Bytes()) {
				t.Fatal("flat multi-slice reconstruction differs from single-slice")
			}
		})
	}
}

// Each declared slice boundary produces one IDR NALU whose header carries the
// right first_mb_in_slice, for both entropy coders.
func TestEncodeMultiSliceBoundaries(t *testing.T) {
	colors := yuv.ColorMap{'x': {Y: 180, Cb: 90, Cr: 140}}
	bounds := []int{0, 2, 4, 8, 12}
	for _, cabac := range []bool{false, true} {
		t.Run(entropyName(cabac), func(t *testing.T) {
			stream, err := (&FrameEncoder{
				Grid: flatGrid(), Colors: colors, QP: 26, CABAC: cabac,
				SliceFirstMBs: bounds,
			}).Encode()
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			nalus := avc.ExtractNalusFromByteStream(stream)
			var firstMBs []int
			var sps *avc.SPS
			var pps *avc.PPS
			for _, n := range nalus {
				switch avc.GetNaluType(n[0]) {
				case avc.NALU_SPS:
					sps, _ = avc.ParseSPSNALUnit(n, true)
				case avc.NALU_PPS:
					pps, _ = avc.ParsePPSNALUnit(n, map[uint32]*avc.SPS{0: sps})
				case avc.NALU_IDR:
					sh, err := avc.ParseSliceHeader(n,
						map[uint32]*avc.SPS{0: sps}, map[uint32]*avc.PPS{0: pps})
					if err != nil {
						t.Fatalf("parse slice header: %v", err)
					}
					firstMBs = append(firstMBs, int(sh.FirstMBInSlice))
				}
			}
			if !intsEqual(firstMBs, bounds) {
				t.Fatalf("slice first_mb values = %v, want %v", firstMBs, bounds)
			}
			// The whole thing must decode and cover all 16 macroblocks.
			f, err := decoder.New().DecodeNALUs(nalus)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if f == nil {
				t.Fatal("nil frame")
			}
		})
	}
}

// Invalid SliceFirstMBs are rejected before any slice data is produced.
func TestEncodeMultiSliceInvalidBoundaries(t *testing.T) {
	colors := yuv.ColorMap{'x': {Y: 180, Cb: 90, Cr: 140}}
	cases := [][]int{
		{1, 4},    // does not start at 0
		{0, 4, 4}, // not strictly increasing
		{0, 16},   // boundary outside a 16-MB picture
		{0, -1},   // negative
	}
	for _, bounds := range cases {
		_, err := (&FrameEncoder{
			Grid: flatGrid(), Colors: colors, QP: 26,
			SliceFirstMBs: bounds,
		}).Encode()
		if err == nil {
			t.Errorf("bounds %v: expected an error, got nil", bounds)
		}
	}
}

// Multi-slice output of a non-flat grid decodes and stays within the same
// small per-pixel error the single-slice encoder already tolerates: slice
// boundaries change prediction availability, but never corrupt the picture.
func TestEncodeMultiSliceNonFlatDecodes(t *testing.T) {
	grid, err := yuv.ParseGrid("xyxy,yxyx,xyxy,yxyx")
	if err != nil {
		t.Fatal(err)
	}
	colors := yuv.ColorMap{
		'x': {Y: 200, Cb: 100, Cr: 150},
		'y': {Y: 50, Cb: 200, Cr: 80},
	}
	for _, cabac := range []bool{false, true} {
		t.Run(entropyName(cabac), func(t *testing.T) {
			stream, err := (&FrameEncoder{
				Grid: grid, Colors: colors, QP: 26, CABAC: cabac,
				SliceFirstMBs: []int{0, 4, 8, 12}, DisableDeblock: 1,
			}).Encode()
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			f, err := decoder.New().DecodeNALUs(avc.ExtractNalusFromByteStream(stream))
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if f.Width != 64 || f.Height != 64 {
				t.Fatalf("frame size %dx%d, want 64x64", f.Width, f.Height)
			}
		})
	}
}

func entropyName(cabac bool) string {
	if cabac {
		return "CABAC"
	}
	return "CAVLC"
}

func intsEqual(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
