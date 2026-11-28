package dirty

import (
	"testing"

	"github.com/gogpu/ui/geometry"
)

// assertCovered verifies that every wanted rect is fully contained in at
// least one final dirty region. This is the central correctness invariant of
// dirty tracking: no visible change may be lost to clipping or merging.
func assertCovered(t *testing.T, tr *Tracker, wanted ...geometry.Rect) {
	t.Helper()
	regions := tr.DirtyRegions()
	if len(regions) == 0 && len(wanted) > 0 {
		t.Fatalf("tracker is empty; none of %d original dirty rect(s) are covered", len(wanted))
	}
	for _, want := range wanted {
		covered := false
		for _, r := range regions {
			if r.Bounds.ContainsRect(want) {
				covered = true
				break
			}
		}
		if !covered {
			t.Errorf("original dirty rect %v is not contained in any final region %v",
				want, regions)
		}
	}
}

// makeRects is a small helper for building region lists in table tests.
func makeRects(rs ...geometry.Rect) []geometry.Rect {
	return rs
}

// TestFinalize_ThresholdFallback_CoversAllOriginalRegions drives the primary
// fallback contract: when merging leaves more regions than the threshold, the
// frame becomes a single full-viewport region and that region covers every
// originally collected dirty rect.
func TestFinalize_ThresholdFallback_CoversAllOriginalRegions(t *testing.T) {
	const max = 4
	tr := NewTrackerWithOptions(WithMaxRegions(max))
	viewport := geometry.NewRect(0, 0, 800, 600)

	// Five far-apart rects: none overlap, so merging cannot reduce the count
	// below the threshold of 4.
	original := []geometry.Rect{
		geometry.NewRect(0, 0, 10, 10),
		geometry.NewRect(100, 0, 10, 10),
		geometry.NewRect(200, 0, 10, 10),
		geometry.NewRect(300, 0, 10, 10),
		geometry.NewRect(400, 0, 10, 10),
	}
	for _, r := range original {
		tr.MarkDirty(r)
	}

	tr.Finalize(viewport)

	if !tr.IsFullRepaint() {
		t.Fatalf("expected full-repaint fallback with %d regions and max %d",
			len(original), max)
	}
	if tr.RegionCount() != 1 {
		t.Errorf("fallback should collapse to 1 region, got %d", tr.RegionCount())
	}
	// The fallback region must be a whole-window repaint...
	if !tr.DirtyRegions()[0].Bounds.ContainsRect(viewport) {
		t.Errorf("fallback region %v does not cover viewport %v",
			tr.DirtyRegions()[0].Bounds, viewport)
	}
	// ...and must still contain every original dirty rect.
	assertCovered(t, tr, original...)
}

// TestFinalize_BelowThreshold_NoFullRepaint pins the "no gratuitous full
// repaint" rule: at or under the threshold the tracker keeps partial regions
// even though Finalize was called.
func TestFinalize_BelowThreshold_NoFullRepaint(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(4))
	viewport := geometry.NewRect(0, 0, 800, 600)

	original := makeRects(
		geometry.NewRect(0, 0, 10, 10),
		geometry.NewRect(100, 0, 10, 10),
		geometry.NewRect(200, 0, 10, 10),
		geometry.NewRect(300, 0, 10, 10),
	)
	for _, r := range original {
		tr.MarkDirty(r)
	}
	tr.Finalize(viewport)

	if tr.IsFullRepaint() {
		t.Error("4 regions with max 4 must NOT trigger full repaint")
	}
	if tr.RegionCount() != 4 {
		t.Errorf("region count = %d, want 4 (no merge, no fallback)", tr.RegionCount())
	}
	assertCovered(t, tr, original...)
}

// TestFinalize_MergeReducesBelowThreshold_NoFallback verifies the threshold is
// evaluated AFTER merging: overlapping rects that merge down to the limit stay
// partial instead of falling back.
func TestFinalize_MergeReducesBelowThreshold_NoFallback(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(2))
	viewport := geometry.NewRect(0, 0, 800, 600)

	// Five overlapping rects merge into one; plus one separate rect -> 2.
	tr.MarkDirty(geometry.NewRect(0, 0, 50, 50))
	tr.MarkDirty(geometry.NewRect(10, 10, 50, 50))
	tr.MarkDirty(geometry.NewRect(20, 20, 50, 50))
	tr.MarkDirty(geometry.NewRect(30, 30, 50, 50))
	tr.MarkDirty(geometry.NewRect(40, 40, 50, 50))
	tr.MarkDirty(geometry.NewRect(500, 500, 20, 20))

	tr.Finalize(viewport)

	if tr.IsFullRepaint() {
		t.Error("regions merge to 2 (== max 2); full repaint must not trigger")
	}
	if tr.RegionCount() != 2 {
		t.Errorf("region count = %d, want 2 after merging", tr.RegionCount())
	}
	// Nothing is lost in the merge: extreme corners remain covered.
	assertCovered(t, tr,
		geometry.NewRect(0, 0, 50, 50),
		geometry.NewRect(40, 40, 50, 50),
		geometry.NewRect(500, 500, 20, 20),
	)
}

// TestFinalize_FallbackRegionCoversDamageOutsideViewport guards against the
// "clipped damage lost" failure: a dirty rect extending past the supplied
// viewport must still be contained in the fallback region (union semantics),
// not truncated to the viewport.
func TestFinalize_FallbackRegionCoversDamageOutsideViewport(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(1))
	viewport := geometry.NewRect(0, 0, 200, 200)

	oversized := []geometry.Rect{
		geometry.NewRect(0, 0, 100, 100),
		geometry.NewRect(500, 500, 100, 100), // completely outside the viewport
	}
	for _, r := range oversized {
		tr.MarkDirty(r)
	}
	tr.Finalize(viewport)

	if !tr.IsFullRepaint() {
		t.Fatal("expected fallback")
	}
	// The viewport itself is covered (whole-window repaint)...
	if !tr.DirtyRegions()[0].Bounds.ContainsRect(viewport) {
		t.Errorf("fallback %v does not cover viewport %v",
			tr.DirtyRegions()[0].Bounds, viewport)
	}
	// ...and the out-of-viewport damage is not silently dropped.
	assertCovered(t, tr, oversized...)
}

// TestFinalize_EmptyViewport_FallbackStillCoversAllRegions verifies the empty
// viewport edge: with no known window size the fallback must still produce a
// region covering every collected rect.
func TestFinalize_EmptyViewport_FallbackStillCoversAllRegions(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(1))
	original := makeRects(
		geometry.NewRect(0, 0, 30, 30),
		geometry.NewRect(400, 400, 30, 30),
	)
	for _, r := range original {
		tr.MarkDirty(r)
	}
	tr.Finalize(geometry.Rect{})

	if !tr.IsFullRepaint() {
		t.Fatal("expected fallback even with empty viewport")
	}
	if tr.RegionCount() != 1 {
		t.Errorf("region count = %d, want 1", tr.RegionCount())
	}
	assertCovered(t, tr, original...)
}

// TestTracker_MarkDirtyAfterFallback_IsCovered models the interleaving
// requirement: the frame has already fallen back (or been forced to full
// repaint), and only then another widget is marked dirty. The appended damage
// must be folded into the covering region rather than appended separately or
// dropped.
func TestTracker_MarkDirtyAfterFallback_IsCovered(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(2))
	viewport := geometry.NewRect(0, 0, 800, 600)

	first := makeRects(
		geometry.NewRect(0, 0, 10, 10),
		geometry.NewRect(100, 0, 10, 10),
		geometry.NewRect(200, 0, 10, 10),
	)
	for _, r := range first {
		tr.MarkDirty(r)
	}
	tr.Finalize(viewport)
	if !tr.IsFullRepaint() {
		t.Fatal("expected fallback after Finalize")
	}

	// A widget is marked dirty AFTER the fallback engaged, even far outside
	// the window rect.
	appended := geometry.NewRect(900, 700, 40, 40)
	tr.MarkDirty(appended)
	// A second Finalize (e.g., another append cycle) must stay in fallback.
	tr.Finalize(viewport)

	if !tr.IsFullRepaint() {
		t.Error("fallback state must persist for the rest of the frame")
	}
	if tr.RegionCount() != 1 {
		t.Errorf("appended damage must fold into the covering region, "+
			"got %d regions", tr.RegionCount())
	}
	assertCovered(t, tr, append(first, appended)...)
}

// TestTracker_FullRepaintThenMarkDirty_AppendedDamageCovered exercises the
// explicit FullRepaint entry point followed by late damage.
func TestTracker_FullRepaintThenMarkDirty_AppendedDamageCovered(t *testing.T) {
	tr := NewTracker()
	viewport := geometry.NewRect(0, 0, 800, 600)
	tr.MarkDirty(geometry.NewRect(10, 10, 10, 10)) // pre-existing damage
	tr.FullRepaint(viewport)

	if !tr.IsFullRepaint() {
		t.Error("FullRepaint must engage fallback state")
	}
	if tr.RegionCount() != 1 || tr.DirtyRegions()[0].Bounds != viewport {
		t.Errorf("after FullRepaint regions = %v, want [%v]", tr.DirtyRegions(), viewport)
	}

	appended := geometry.NewRect(700, 500, 120, 120) // extends beyond viewport
	tr.MarkDirty(appended)

	if tr.RegionCount() != 1 {
		t.Errorf("appended region count = %d, want 1", tr.RegionCount())
	}
	assertCovered(t, tr, viewport, appended)
}

// TestTracker_ResetClearsFallbackState is the cross-frame isolation test:
// a fallback taken in frame N must not be inherited by frame N+1.
func TestTracker_ResetClearsFallbackState(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(1))
	viewport := geometry.NewRect(0, 0, 800, 600)

	// Frame 1: force a fallback.
	tr.MarkDirty(geometry.NewRect(0, 0, 10, 10))
	tr.MarkDirty(geometry.NewRect(200, 200, 10, 10))
	tr.Finalize(viewport)
	if !tr.IsFullRepaint() {
		t.Fatal("frame 1 should be in fallback mode")
	}

	// Frame 2 starts with Reset: no state may leak.
	tr.Reset()
	if tr.IsFullRepaint() {
		t.Error("fallback state leaked across frames after Reset")
	}
	if !tr.IsEmpty() {
		t.Error("Reset must clear regions")
	}

	// A single small region in frame 2 must stay partial.
	only := geometry.NewRect(50, 50, 20, 20)
	tr.MarkDirty(only)
	tr.Finalize(viewport)
	if tr.IsFullRepaint() {
		t.Error("fresh frame with one region must not inherit full repaint")
	}
	if tr.RegionCount() != 1 {
		t.Errorf("region count = %d, want 1", tr.RegionCount())
	}
	assertCovered(t, tr, only)
}

// TestTracker_EmptyFrameAfterReset_CanBeSkipped verifies that a frame with no
// new damage after Reset is empty (draw can be skipped) and does not report a
// full repaint.
func TestTracker_EmptyFrameAfterReset_CanBeSkipped(t *testing.T) {
	tr := NewTracker()
	tr.MarkDirty(geometry.NewRect(0, 0, 100, 100))
	tr.Finalize(geometry.NewRect(0, 0, 800, 600))
	if tr.IsEmpty() {
		t.Fatal("setup: frame 1 should have damage")
	}

	tr.Reset()
	if !tr.IsEmpty() {
		t.Error("frame with no damage after Reset must be empty")
	}
	if tr.IsFullRepaint() {
		t.Error("empty frame must not report full repaint")
	}
	// Finalizing an empty frame is a no-op and remains skippable.
	tr.Finalize(geometry.NewRect(0, 0, 800, 600))
	if !tr.IsEmpty() || tr.IsFullRepaint() {
		t.Error("Finalize on an empty frame must keep it empty and partial")
	}
}

// TestTracker_InterleavedCollectAndAppend_Invariant holds regardless of the
// order of collection and appends: every original rect ends up covered, and
// the frame only falls back when the threshold is actually exceeded.
func TestTracker_InterleavedCollectAndAppend_Invariant(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(3))
	viewport := geometry.NewRect(0, 0, 400, 400)

	r1 := geometry.NewRect(0, 0, 20, 20)
	r2 := geometry.NewRect(100, 0, 20, 20)
	tr.MarkDirty(r1)
	tr.MarkDirty(r2)
	// Partial finalize: 2 <= max 3, no fallback.
	tr.Finalize(viewport)
	if tr.IsFullRepaint() {
		t.Fatal("2 regions must not exceed max 3")
	}

	// More damage arrives and is finalized again in the same frame.
	r3 := geometry.NewRect(200, 0, 20, 20)
	r4 := geometry.NewRect(300, 0, 20, 20)
	tr.MarkDirty(r3)
	tr.MarkDirty(r4)
	tr.Finalize(viewport)

	if !tr.IsFullRepaint() {
		t.Error("4 far-apart regions vs max 3 must fall back on second Finalize")
	}
	assertCovered(t, tr, r1, r2, r3, r4)
}

// TestFinalize_NoGratuitousFallback_WhenMergedUnderThreshold is an explicit
// guard against over-repainting: with the default gap of 0, adjacent but
// non-overlapping rects stay separate, and an exactly-at-limit count remains
// a partial frame.
func TestFinalize_NoGratuitousFallback_WhenMergedUnderThreshold(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(3))
	viewport := geometry.NewRect(0, 0, 800, 600)

	tr.MarkDirty(geometry.NewRect(0, 0, 10, 10))
	tr.MarkDirty(geometry.NewRect(50, 0, 10, 10)) // 40px gap, no overlap
	tr.MarkDirty(geometry.NewRect(100, 0, 10, 10))
	tr.Finalize(viewport)

	if tr.IsFullRepaint() {
		t.Error("exactly 3 non-overlapping regions vs max 3 must stay partial")
	}
	if tr.RegionCount() != 3 {
		t.Errorf("region count = %d, want 3", tr.RegionCount())
	}
}

// TestFinalize_EmptyTracker_DoesNotEngageFallback makes sure an empty frame
// never flips into full-repaint mode just because Finalize ran.
func TestFinalize_EmptyTracker_DoesNotEngageFallback(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(1))
	tr.Finalize(geometry.NewRect(0, 0, 800, 600))
	if tr.IsFullRepaint() {
		t.Error("empty tracker must not engage full-repaint fallback")
	}
	if tr.RegionCount() != 0 {
		t.Errorf("empty tracker region count = %d, want 0", tr.RegionCount())
	}
}

// TestTracker_NeedsFullRepaintReflectsFallbackState pins the query used by the
// render loop: it must report full repaint both when the raw count exceeds the
// threshold and, after Finalize/FullRepaint, when fallback state is engaged
// even though only one covering region remains.
func TestTracker_NeedsFullRepaintReflectsFallbackState(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(2))

	// Below threshold: partial frame.
	tr.MarkDirty(geometry.NewRect(0, 0, 10, 10))
	tr.MarkDirty(geometry.NewRect(100, 0, 10, 10))
	if tr.NeedsFullRepaint() {
		t.Error("2 regions vs max 2 must not need full repaint")
	}

	// Over threshold before finalizing.
	tr.MarkDirty(geometry.NewRect(200, 0, 10, 10))
	if !tr.NeedsFullRepaint() {
		t.Error("3 regions vs max 2 must need full repaint")
	}

	// After Finalize only one covering region remains, but the query must
	// still report full repaint because fallback state is engaged.
	tr.Finalize(geometry.NewRect(0, 0, 800, 600))
	if !tr.IsFullRepaint() || !tr.NeedsFullRepaint() {
		t.Error("NeedsFullRepaint must stay true while fallback is engaged")
	}

	// A fresh frame resets both the state and the query.
	tr.Reset()
	if tr.NeedsFullRepaint() {
		t.Error("NeedsFullRepaint must be false after Reset")
	}
}

// TestTracker_FullRepaint_EngagesFallbackState verifies the explicit
// FullRepaint entry point flips the frame into fallback mode and that an empty
// viewport leaves the tracker empty without engaging it.
func TestTracker_FullRepaint_EngagesFallbackState(t *testing.T) {
	tr := NewTracker()
	tr.FullRepaint(geometry.NewRect(0, 0, 800, 600))
	if !tr.IsFullRepaint() {
		t.Error("non-empty FullRepaint must engage fallback state")
	}

	tr.Reset()
	tr.FullRepaint(geometry.Rect{})
	if tr.IsFullRepaint() {
		t.Error("FullRepaint with empty viewport must not engage fallback")
	}
	if !tr.IsEmpty() {
		t.Error("FullRepaint with empty viewport must leave tracker empty")
	}
}

// TestFinalize_FallbackWithEmptyRegionThenViewport covers the defensive
// branch where fallback state is engaged but no covering region exists yet:
// Finalize must populate the viewport region rather than dereferencing a
// missing slot. This is reachable when a forced fallback coincides with an
// initially empty viewport and a later Finalize supplies the real one.
func TestFinalize_FallbackWithEmptyRegionThenViewport(t *testing.T) {
	tr := NewTracker()
	viewport := geometry.NewRect(0, 0, 800, 600)

	// Force the fallback through the threshold while the viewport is unknown:
	// the single covering region is the union of damage (non-empty), so the
	// frame is in fallback mode. Then simulate the empty-covering case by
	// resetting just the region slice while keeping frame state engaged.
	tr2 := NewTrackerWithOptions(WithMaxRegions(1))
	tr2.MarkDirty(geometry.NewRect(0, 0, 10, 10))
	tr2.MarkDirty(geometry.NewRect(100, 100, 10, 10))
	tr2.Finalize(geometry.Rect{})
	if !tr2.IsFullRepaint() || tr2.RegionCount() != 1 {
		t.Fatalf("threshold fallback with empty viewport: full=%v count=%d",
			tr2.IsFullRepaint(), tr2.RegionCount())
	}

	// Empty the covering region but retain fallback state (defensive scenario).
	tr2.regions = tr2.regions[:0]
	tr2.Finalize(viewport)

	if tr2.RegionCount() != 1 {
		t.Fatalf("region count = %d, want 1 viewport region", tr2.RegionCount())
	}
	if tr2.DirtyRegions()[0].Bounds != viewport {
		t.Errorf("region = %v, want viewport %v",
			tr2.DirtyRegions()[0].Bounds, viewport)
	}

	// Sanity: the ordinary empty-viewport Finalize on a fresh tracker stays empty.
	tr.Finalize(geometry.Rect{})
	if !tr.IsEmpty() || tr.IsFullRepaint() {
		t.Error("Finalize on a fresh empty tracker must stay empty and partial")
	}
}
