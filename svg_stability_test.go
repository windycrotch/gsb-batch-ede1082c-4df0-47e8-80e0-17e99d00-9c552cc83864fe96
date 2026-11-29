// Stability tests for repeated parse/expand/draw cycles of the same icon.
//
// These tests use small, locally defined SVG documents (no network
// resources) to pin down the following cross-state guarantees:
//
//   - Expanding a <use> reference composes the referenced element's style
//     and transform on top of the referencing state, and afterwards the
//     caller's style stack and transform are restored exactly.
//   - Expanding the same definition multiple times is independent: no
//     leftover paths or styles leak from one expansion into the next.
//   - Stylesheet classes and element inline attributes resolve conflicts
//     by SVG/CSS priority.
//   - Drawing the same icon twice, or drawing after Draw/SetTarget/Draw
//     sequences, never accumulates a previous temporary matrix; stroke
//     width only follows the transform passed to the current draw.
//   - The error mode only decides whether an error is reported; it never
//     changes the geometry or style of the successfully parsed parts.
package oksvg_test

import (
	"image"
	"image/color"
	"strings"
	"testing"

	. "github.com/srwiley/oksvg"
	. "github.com/srwiley/rasterx"
)

// renderIcon draws icon into a fresh w by h image and returns it.
func renderIcon(icon *SvgIcon, w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	scanner := NewScannerGV(w, h, img, img.Bounds())
	raster := NewDasher(w, h, scanner)
	icon.Draw(raster, 1.0)
	return img
}

// mustRead parses the SVG document in strict mode and fails the test on error.
func mustRead(t *testing.T, svg string) *SvgIcon {
	t.Helper()
	icon, err := ReadIconStream(strings.NewReader(svg), StrictErrorMode)
	if err != nil {
		t.Fatalf("strict parse failed: %v", err)
	}
	return icon
}

// opaque reports whether the pixel at (x, y) is (nearly) fully covered.
func opaque(img *image.RGBA, x, y int) bool {
	_, _, _, a := img.At(x, y).RGBA()
	return a > 0x8000
}

// isColor reports whether the pixel at (x, y) matches the wanted 8-bit color.
func isColor(img *image.RGBA, x, y int, want color.NRGBA) bool {
	r, g, b, a := img.At(x, y).RGBA()
	return a > 0x8000 &&
		uint8(r>>8) == want.R && uint8(g>>8) == want.G && uint8(b>>8) == want.B
}

// bitmapsEqual reports whether two same-sized images are pixel identical.
func bitmapsEqual(a, b *image.RGBA) bool {
	if !a.Bounds().Eq(b.Bounds()) {
		return false
	}
	for y := 0; y < a.Bounds().Dy(); y++ {
		for x := 0; x < a.Bounds().Dx(); x++ {
			if a.RGBAAt(x, y) != b.RGBAAt(x, y) {
				return false
			}
		}
	}
	return true
}

// strokeThickness measures the length of the first opaque run found along
// a horizontal scan line at height y, starting the search at x0.
func strokeThickness(img *image.RGBA, x0, y int) int {
	x := x0
	for ; x < img.Bounds().Dx() && !opaque(img, x, y); x++ {
	}
	n := 0
	for ; x < img.Bounds().Dx() && opaque(img, x, y); x++ {
		n++
	}
	return n
}

// TestUseExpansionRestoresCallerState verifies that a <use> expansion
// composes the referenced element's style and transform on top of the
// referencing state, and that after the reference ends the caller's style
// stack and transform are back to their pre-reference values: a sibling
// drawn after the <use> must keep its own position and the default style
// rather than inheriting the referenced element's fill or the use's x/y.
func TestUseExpansionRestoresCallerState(t *testing.T) {
	const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">
  <defs>
    <g id="grp" fill="#ff0000" transform="scale(1,1)">
      <rect x="0" y="0" width="10" height="10"/>
    </g>
  </defs>
  <use href="#grp" x="10" y="10"/>
  <rect x="60" y="60" width="10" height="10"/>
</svg>`
	icon := mustRead(t, svg)
	if len(icon.SVGPaths) != 2 {
		t.Fatalf("got %d paths, want 2", len(icon.SVGPaths))
	}
	// The sibling rect has no fill attribute: it must use the default
	// black fill, not the referenced group's red.
	if got := icon.SVGPaths[1].GetFillColor(); got != (color.NRGBA{0, 0, 0, 0xff}) {
		t.Errorf("sibling inherited referenced fill: got %v, want black", got)
	}
	img := renderIcon(icon, 100, 100)
	// The referenced rect is translated by the use's x/y.
	if !isColor(img, 15, 15, color.NRGBA{0xff, 0, 0, 0xff}) {
		t.Errorf("used element missing at translated position (15,15): %v", img.RGBAAt(15, 15))
	}
	// The sibling must be at its own coordinates (no leaked x/y shift)
	// and painted with the default fill (no leaked red).
	if !isColor(img, 65, 65, color.NRGBA{0, 0, 0, 0xff}) {
		t.Errorf("sibling at (65,65) = %v, want opaque black", img.RGBAAt(65, 65))
	}
	if opaque(img, 75, 75) {
		t.Error("sibling appears shifted by the use's x/y: unexpected pixel at (75,75)")
	}
}

// TestUseExpansionRepeatedIndependent expands the same definition twice
// and requires both expansions to be independent: identical local geometry
// and style, translated only by each use's own x/y, with no residue from
// the first expansion carried into the second.
func TestUseExpansionRepeatedIndependent(t *testing.T) {
	const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">
  <defs>
    <rect id="cell" x="0" y="0" width="10" height="10" fill="#00ff00"/>
  </defs>
  <use href="#cell" x="10" y="10"/>
  <use href="#cell" x="50" y="50"/>
</svg>`
	icon := mustRead(t, svg)
	if len(icon.SVGPaths) != 2 {
		t.Fatalf("got %d paths, want 2", len(icon.SVGPaths))
	}
	// Both expansions store the same local path data ...
	if len(icon.SVGPaths[0].Path) != len(icon.SVGPaths[1].Path) {
		t.Fatalf("expansion path lengths differ: %d vs %d",
			len(icon.SVGPaths[0].Path), len(icon.SVGPaths[1].Path))
	}
	for i := range icon.SVGPaths[0].Path {
		if icon.SVGPaths[0].Path[i] != icon.SVGPaths[1].Path[i] {
			t.Fatalf("expansion paths differ at index %d", i)
		}
	}
	// ... and the same style.
	if icon.SVGPaths[0].GetFillColor() != icon.SVGPaths[1].GetFillColor() {
		t.Errorf("expansion fills differ: %v vs %v",
			icon.SVGPaths[0].GetFillColor(), icon.SVGPaths[1].GetFillColor())
	}
	// Each expansion lands at its own use position.
	img := renderIcon(icon, 100, 100)
	if !isColor(img, 15, 15, color.NRGBA{0, 0xff, 0, 0xff}) {
		t.Errorf("first use missing at (15,15): %v", img.RGBAAt(15, 15))
	}
	if !isColor(img, 55, 55, color.NRGBA{0, 0xff, 0, 0xff}) {
		t.Errorf("second use missing at (55,55): %v", img.RGBAAt(55, 55))
	}
}

// TestUseExpansionSkipsBadElement checks the error modes for an
// unprocessable element inside a referenced definition: strict mode
// reports an error, while warn and ignore modes keep expanding the rest
// of the definition, keep the style stack balanced for following
// siblings, and leave no residue behind for a second expansion of the
// same definition.
func TestUseExpansionSkipsBadElement(t *testing.T) {
	const svgBad = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">
  <defs>
    <g id="grp" fill="#ff0000">
      <rect x="0" y="0" width="10" height="10"/>
      <frobnicate x="1"/>
      <rect x="20" y="20" width="10" height="10"/>
    </g>
  </defs>
  <use href="#grp"/>
  <use href="#grp" x="40" y="40"/>
  <rect x="80" y="80" width="10" height="10" fill="#0000ff"/>
</svg>`
	if _, err := ReadIconStream(strings.NewReader(svgBad), StrictErrorMode); err == nil {
		t.Fatal("strict mode should report the unknown element")
	}
	for _, mode := range []ErrorMode{WarnErrorMode, IgnoreErrorMode} {
		icon, err := ReadIconStream(strings.NewReader(svgBad), mode)
		if err != nil {
			t.Fatalf("mode %v: unexpected error %v", mode, err)
		}
		// Two rects per expansion, two expansions, one sibling.
		if len(icon.SVGPaths) != 5 {
			t.Fatalf("mode %v: got %d paths, want 5", mode, len(icon.SVGPaths))
		}
		img := renderIcon(icon, 100, 100)
		// The rect after the bad element survived in both expansions.
		if !isColor(img, 25, 25, color.NRGBA{0xff, 0, 0, 0xff}) {
			t.Errorf("mode %v: rect after bad element lost in first expansion: %v",
				mode, img.RGBAAt(25, 25))
		}
		if !isColor(img, 65, 65, color.NRGBA{0xff, 0, 0, 0xff}) {
			t.Errorf("mode %v: rect after bad element lost in second expansion: %v",
				mode, img.RGBAAt(65, 65))
		}
		// The sibling after the uses kept its own fill: the style stack
		// was balanced again after the skipped element.
		if !isColor(img, 85, 85, color.NRGBA{0, 0, 0xff, 0xff}) {
			t.Errorf("mode %v: sibling after use lost or mis-styled: %v",
				mode, img.RGBAAt(85, 85))
		}
	}
}

// TestClassInlinePriority checks that conflicts between stylesheet class
// rules and element inline attributes resolve by SVG/CSS priority:
// presentation attributes have specificity zero (a class rule beats
// them), and the inline style attribute beats the class rule.
func TestClassInlinePriority(t *testing.T) {
	const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">
  <style>.a {fill: #ff0000;}</style>
  <rect class="a" x="0" y="0" width="10" height="10" fill="#0000ff"/>
  <rect class="a" x="20" y="20" width="10" height="10" style="fill:#00ff00"/>
  <rect class="a" x="40" y="40" width="10" height="10"/>
</svg>`
	icon := mustRead(t, svg)
	if len(icon.SVGPaths) != 3 {
		t.Fatalf("got %d paths, want 3", len(icon.SVGPaths))
	}
	red := color.NRGBA{0xff, 0, 0, 0xff}
	green := color.NRGBA{0, 0xff, 0, 0xff}
	// Class rule overrides the presentation attribute (specificity zero).
	if got := icon.SVGPaths[0].GetFillColor(); got != red {
		t.Errorf("class should beat presentation attribute: got %v, want %v", got, red)
	}
	// Inline style attribute overrides the class rule.
	if got := icon.SVGPaths[1].GetFillColor(); got != green {
		t.Errorf("inline style should beat class: got %v, want %v", got, green)
	}
	// Class rule applies when nothing inline conflicts.
	if got := icon.SVGPaths[2].GetFillColor(); got != red {
		t.Errorf("class should apply without inline conflict: got %v, want %v", got, red)
	}
}

// TestDrawRepeatedDeterministic draws the same icon twice and requires
// identical bitmaps: no temporary matrix or stroke state from the first
// draw may leak into the second.
func TestDrawRepeatedDeterministic(t *testing.T) {
	const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">
  <rect x="10" y="10" width="30" height="30" fill="#0000ff" stroke="#000000" stroke-width="4"/>
</svg>`
	icon := mustRead(t, svg)
	first := renderIcon(icon, 100, 100)
	second := renderIcon(icon, 100, 100)
	if !bitmapsEqual(first, second) {
		t.Error("drawing the same icon twice produced different bitmaps")
	}
}

// TestDrawSetTargetNoAccumulation checks that the transform of a draw
// depends only on the current icon target: after a Draw, a SetTarget and
// another Draw, restoring the identity transform must reproduce the
// original bitmap exactly, with no accumulation of temporary matrices.
func TestDrawSetTargetNoAccumulation(t *testing.T) {
	const svg = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">
  <rect x="10" y="10" width="30" height="30" fill="none" stroke="#000000" stroke-width="4"/>
</svg>`
	icon := mustRead(t, svg)
	plain := renderIcon(icon, 100, 100)

	// Stretch the icon non-uniformly into a 50x200 target and draw it.
	// The rect (10,10)-(40,40) lands on device pixels (5,20)-(20,80).
	icon.SetTarget(0, 0, 50, 200)
	stretched := renderIcon(icon, 50, 200)
	if !opaque(stretched, 5, 50) {
		t.Fatal("stretched draw missing its left vertical stroke")
	}

	// Back to the identity transform: the draw must match the original
	// bitmap, including the nominal stroke width.
	icon.Transform = Identity
	again := renderIcon(icon, 100, 100)
	if !bitmapsEqual(plain, again) {
		t.Error("draw after SetTarget accumulated state; bitmap differs from the original")
	}
	if got := strokeThickness(again, 5, 25); got < 3 || got > 6 {
		t.Errorf("stroke thickness after stretched draw = %d, want nominal ~4", got)
	}
}

// TestStrokeWidthDrawOrder draws a non-uniformly scaled icon and then a
// plain icon through the same dasher. The second icon's stroke must be
// its nominal width: the temporary anisotropic stroke handling of the
// first draw must not make following strokes thicker or thinner.
func TestStrokeWidthDrawOrder(t *testing.T) {
	const svgStretched = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">
  <g transform="scale(0.5,2)">
    <rect x="120" y="10" width="40" height="20" fill="none" stroke="#000000" stroke-width="4"/>
  </g>
</svg>`
	const svgPlain = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">
  <rect x="10" y="10" width="40" height="40" fill="none" stroke="#000000" stroke-width="4"/>
</svg>`
	stretched := mustRead(t, svgStretched)
	plain := mustRead(t, svgPlain)

	img := image.NewRGBA(image.Rect(0, 0, 100, 100))
	scanner := NewScannerGV(100, 100, img, img.Bounds())
	raster := NewDasher(100, 100, scanner)
	stretched.Draw(raster, 1.0)
	plain.Draw(raster, 1.0)

	// The plain icon's left vertical stroke, scanned along y = 30.
	if got := strokeThickness(img, 5, 30); got < 3 || got > 6 {
		t.Errorf("plain icon stroke thickness after anisotropic draw = %d, want nominal ~4", got)
	}
}

// TestStrokeWidthUniformAndRotation pins the nominal stroke width
// behavior for isotropic transforms: a uniform scale and a pure rotation
// must keep the stroke at its nominal width, unlike non-uniform scaling.
func TestStrokeWidthUniformAndRotation(t *testing.T) {
	const svgScale = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">
  <g transform="scale(2,2)">
    <rect x="10" y="10" width="20" height="20" fill="none" stroke="#000000" stroke-width="4"/>
  </g>
</svg>`
	// Rotating the rect by 90 degrees about its own center maps it onto
	// itself, so the stroke thickness stays directly measurable.
	const svgRotate = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">
  <g transform="rotate(90 30 30)">
    <rect x="10" y="10" width="40" height="40" fill="none" stroke="#000000" stroke-width="4"/>
  </g>
</svg>`
	for _, tc := range []struct {
		name string
		svg  string
		y    int
	}{
		{"uniform scale", svgScale, 40},
		{"pure rotation", svgRotate, 30},
	} {
		icon := mustRead(t, tc.svg)
		img := renderIcon(icon, 100, 100)
		if got := strokeThickness(img, 0, tc.y); got < 3 || got > 6 {
			t.Errorf("%s: stroke thickness = %d, want nominal ~4", tc.name, got)
		}
	}
}

// TestErrorModesConsistentResults parses a document with unprocessable
// elements under every error mode. Strict mode must fail; warn and
// ignore modes must produce an icon whose paths, fill colors, stroke
// colors and rendered bitmap exactly match strict mode parsing the same
// document without the bad elements.
func TestErrorModesConsistentResults(t *testing.T) {
	const svgBad = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">
  <rect x="0" y="0" width="10" height="10" fill="#ff0000"/>
  <frobnicate x="1"/>
  <path d="M20,20 L30,30 ZZZ garbage" stroke="#000000" fill="none"/>
  <rect x="40" y="40" width="10" height="10" fill="#0000ff" stroke="#00ff00" stroke-width="2"/>
</svg>`
	const svgClean = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100">
  <rect x="0" y="0" width="10" height="10" fill="#ff0000"/>
  <rect x="40" y="40" width="10" height="10" fill="#0000ff" stroke="#00ff00" stroke-width="2"/>
</svg>`
	if _, err := ReadIconStream(strings.NewReader(svgBad), StrictErrorMode); err == nil {
		t.Fatal("strict mode should report the unprocessable elements")
	}
	want := mustRead(t, svgClean)
	wantImg := renderIcon(want, 100, 100)

	for _, mode := range []ErrorMode{WarnErrorMode, IgnoreErrorMode} {
		icon, err := ReadIconStream(strings.NewReader(svgBad), mode)
		if err != nil {
			t.Fatalf("mode %v: unexpected error %v", mode, err)
		}
		if len(icon.SVGPaths) != len(want.SVGPaths) {
			t.Fatalf("mode %v: got %d paths, want %d", mode, len(icon.SVGPaths), len(want.SVGPaths))
		}
		for i := range want.SVGPaths {
			if got, w := icon.SVGPaths[i].GetFillColor(), want.SVGPaths[i].GetFillColor(); got != w {
				t.Errorf("mode %v: path %d fill = %v, want %v", mode, i, got, w)
			}
			if got, w := icon.SVGPaths[i].GetLineColor(), want.SVGPaths[i].GetLineColor(); got != w {
				t.Errorf("mode %v: path %d stroke = %v, want %v", mode, i, got, w)
			}
		}
		if got := renderIcon(icon, 100, 100); !bitmapsEqual(got, wantImg) {
			t.Errorf("mode %v: rendered bitmap differs from the strict-mode clean parse", mode)
		}
	}
}
