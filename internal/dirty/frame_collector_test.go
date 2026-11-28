package dirty

import (
	"testing"

	"github.com/gogpu/ui/geometry"
	"github.com/gogpu/ui/widget"
)

// frameTest builds a Collector+Tracker pair for a self-contained widget-tree
// test. No real window or GPU is involved: widgets are plain in-memory mocks
// whose screen origins are stamped manually, exactly like the production Draw
// pass would stamp them.
func frameTest(t *testing.T) (*Tracker, *Collector) {
	t.Helper()
	tr := NewTracker()
	return tr, NewCollector(tr)
}

// assertEveryRegionInside fails if any final dirty region extends outside
// clip — used to prove viewport clipping never lets damage escape the visible
// viewport.
func assertEveryRegionInside(t *testing.T, tr *Tracker, clip geometry.Rect) {
	t.Helper()
	for _, r := range tr.DirtyRegions() {
		if !clip.ContainsRect(r.Bounds) {
			t.Errorf("dirty region %v escapes viewport clip %v", r.Bounds, clip)
		}
	}
}

// TestFrame_LeafDirtyWinsOverParent is the leaf-priority requirement: when a
// container and a descendant are both dirty (the propagation pattern), the
// collector must report the leaf's small rect, never the parent's card-sized
// rect.
func TestFrame_LeafDirtyWinsOverParent(t *testing.T) {
	tr, c := frameTest(t)

	card := newTestWidget(0, 0, 400, 300)
	row := newTestWidget(8, 8, 384, 60)
	row.SetParent(card)
	card.AddChild(row)
	leaf := newTestWidget(16, 16, 40, 24)
	leaf.SetParent(row)
	row.AddChild(leaf)

	// Propagation marks every ancestor dirty; the actual change is the leaf.
	card.SetNeedsRedraw(true)
	row.SetNeedsRedraw(true)
	leaf.SetNeedsRedraw(true)

	c.Collect(card)
	tr.Optimize()

	regions := tr.DirtyRegions()
	if len(regions) != 1 {
		t.Fatalf("region count = %d, want exactly 1 (leaf only)", len(regions))
	}
	if regions[0].Bounds != leaf.ScreenBounds() {
		t.Errorf("reported %v, want leaf bounds %v — parent/card rect leaked",
			regions[0].Bounds, leaf.ScreenBounds())
	}
	// Explicitly prove the card rect was not reported.
	for _, r := range regions {
		if r.Bounds.ContainsRect(card.ScreenBounds()) {
			t.Errorf("card-sized rect %v reported instead of leaf", r.Bounds)
		}
	}
}

// TestFrame_LeafDirtyWithSiblingContainers verifies leaf priority when the
// dirty parent also contains a clean sibling: only the dirty subtree's leaves
// are reported.
func TestFrame_LeafDirtyWithSiblingContainers(t *testing.T) {
	tr, c := frameTest(t)

	root := newTestWidget(0, 0, 800, 600)
	root.ClearRedraw()

	dirtyCard := newTestWidget(0, 0, 200, 200)
	cleanCard := newTestWidget(300, 0, 200, 200)
	cleanCard.ClearRedraw()
	root.AddChild(dirtyCard)
	root.AddChild(cleanCard)
	dirtyCard.SetParent(root)
	cleanCard.SetParent(root)

	leaf := newTestWidget(10, 10, 30, 30)
	leaf.SetParent(dirtyCard)
	dirtyCard.AddChild(leaf)

	dirtyCard.SetNeedsRedraw(true) // propagation artifact
	leaf.SetNeedsRedraw(true)

	c.Collect(root)
	tr.Optimize()

	if tr.RegionCount() != 1 {
		t.Fatalf("region count = %d, want 1 (single leaf)", tr.RegionCount())
	}
	if tr.DirtyRegions()[0].Bounds != leaf.ScreenBounds() {
		t.Errorf("region = %v, want leaf %v",
			tr.DirtyRegions()[0].Bounds, leaf.ScreenBounds())
	}
}

// TestFrame_ViewportClipsDirtyToVisibleRange models a scrolling container:
// content is far taller than the viewport and a dirty widget sits partly (or
// wholly) outside the visible range. No final region may extend past the
// viewport, and the visible portion of the damage must still be covered.
func TestFrame_ViewportClipsDirtyToVisibleRange(t *testing.T) {
	tr, c := frameTest(t)

	viewport := newViewportWidget(300, 300) // visible window: (0,0)-(300,300)
	viewport.ClearRedraw()

	// Content spanning 36000px; the visible slice is the top 300px.
	content := newTestWidget(0, 0, 300, 36000)
	content.SetParent(viewport)
	viewport.kids = append(viewport.kids, content)
	content.SetNeedsRedraw(true)

	c.Collect(viewport)
	tr.Optimize()

	if tr.IsEmpty() {
		t.Fatal("visible portion of dirty scroll content must produce a region")
	}
	visibleClip := geometry.NewRect(0, 0, 300, 300)
	assertEveryRegionInside(t, tr, visibleClip)

	// The visible slice (content ∩ viewport) is covered.
	wantVisible := geometry.NewRect(0, 0, 300, 300)
	assertCovered(t, tr, wantVisible)
}

// TestFrame_ViewportClipsPartiallyOffscreenWidget covers the partial-overlap
// case: a widget straddling the viewport edge contributes only the in-view
// rectangle, and nothing outside the viewport enters the dirty set.
func TestFrame_ViewportClipsPartiallyOffscreenWidget(t *testing.T) {
	tr, c := frameTest(t)

	viewport := newViewportWidget(300, 300)
	viewport.ClearRedraw()

	// Widget from y=250 to y=450: only the 250..300 band is visible.
	content := newTestWidget(0, 250, 300, 200)
	content.SetParent(viewport)
	viewport.kids = append(viewport.kids, content)
	content.SetNeedsRedraw(true)

	c.Collect(viewport)
	tr.Optimize()

	clip := geometry.NewRect(0, 0, 300, 300)
	assertEveryRegionInside(t, tr, clip)
	want := geometry.NewRect(0, 250, 300, 50)
	if tr.RegionCount() != 1 || tr.DirtyRegions()[0].Bounds != want {
		t.Errorf("region = %v, want clipped %v", tr.DirtyRegions(), want)
	}
}

// TestFrame_ViewportFullyOffscreenWidgetProducesNoRegion: when the dirty
// widget is entirely scrolled out of view, clipping removes it completely —
// zero regions, no phantom damage outside the viewport.
func TestFrame_ViewportFullyOffscreenWidgetProducesNoRegion(t *testing.T) {
	tr, c := frameTest(t)

	viewport := newViewportWidget(300, 300)
	viewport.ClearRedraw()

	content := newTestWidget(0, 2000, 300, 200) // entirely below the viewport
	content.SetParent(viewport)
	viewport.kids = append(viewport.kids, content)
	content.SetNeedsRedraw(true)

	c.Collect(viewport)

	if !tr.IsEmpty() {
		t.Errorf("fully offscreen dirty widget produced regions %v; want none",
			tr.DirtyRegions())
	}
}

// TestFrame_InvisibleSubtreeProducesNoDamage covers the invisibility
// requirement: an invisible widget and its entire subtree contribute no dirty
// regions even though descendants are marked dirty.
func TestFrame_InvisibleSubtreeProducesNoDamage(t *testing.T) {
	tr, c := frameTest(t)

	root := newTestWidget(0, 0, 800, 600)
	root.ClearRedraw()

	hidden := &invisibleWidget{}
	hidden.SetVisible(false)
	hidden.SetBounds(geometry.NewRect(0, 0, 400, 400))
	hidden.SetScreenOrigin(geometry.Pt(0, 0))
	hidden.SetNeedsRedraw(true)
	root.AddChild(hidden)

	dirtyLeaf := newTestWidget(10, 10, 50, 50)
	dirtyLeaf.SetNeedsRedraw(true)
	hidden.AddChild(dirtyLeaf)

	// A visible dirty sibling proves the walker still collects visible damage.
	visibleLeaf := newTestWidget(500, 500, 40, 40)
	visibleLeaf.SetNeedsRedraw(true)
	root.AddChild(visibleLeaf)

	c.Collect(root)
	tr.Optimize()

	if tr.RegionCount() != 1 {
		t.Fatalf("region count = %d, want 1 (visible sibling only)", tr.RegionCount())
	}
	if tr.DirtyRegions()[0].Bounds != visibleLeaf.ScreenBounds() {
		t.Errorf("region = %v, want visible leaf %v",
			tr.DirtyRegions()[0].Bounds, visibleLeaf.ScreenBounds())
	}
}

// TestFrame_InvisibleRootProducesNoDamage verifies the subtree skip at the
// root itself.
func TestFrame_InvisibleRootProducesNoDamage(t *testing.T) {
	tr, c := frameTest(t)

	hidden := &invisibleWidget{}
	hidden.SetVisible(false)
	hidden.SetBounds(geometry.NewRect(0, 0, 100, 100))
	hidden.SetScreenOrigin(geometry.Pt(0, 0))
	hidden.SetNeedsRedraw(true)

	leaf := newTestWidget(5, 5, 20, 20)
	leaf.SetNeedsRedraw(true)
	hidden.AddChild(leaf)

	c.Collect(hidden)

	if !tr.IsEmpty() {
		t.Errorf("invisible root subtree produced %v; want no regions",
			tr.DirtyRegions())
	}
}

// TestFrame_ThresholdFallbackThroughCollector is the end-to-end fallback test
// driven by a real (mock) widget tree: many far-apart dirty leaves exceed the
// threshold, Finalize converts the frame to one covering region, and every
// leaf's rect remains contained in it.
func TestFrame_ThresholdFallbackThroughCollector(t *testing.T) {
	const max = 4
	tr := NewTrackerWithOptions(WithMaxRegions(max))
	c := NewCollector(tr)
	viewport := geometry.NewRect(0, 0, 2000, 600)

	root := newTestWidget(0, 0, 2000, 600)
	root.ClearRedraw()

	leafRects := make([]geometry.Rect, 0, max+2)
	for i := 0; i < max+2; i++ {
		// Spread leaves far enough apart that zero-gap merging cannot combine
		// them, so the post-merge count genuinely exceeds the threshold.
		r := geometry.NewRect(float32(i*300), float32((i%2)*300), 20, 20)
		leaf := newTestWidget(r.Min.X, r.Min.Y, r.Width(), r.Height())
		leaf.SetNeedsRedraw(true)
		leaf.SetParent(root)
		root.AddChild(leaf)
		leafRects = append(leafRects, r)
	}

	c.Collect(root)
	tr.Finalize(viewport)

	if !tr.IsFullRepaint() {
		t.Fatalf("expected fallback: %d leaves vs max %d", len(leafRects), max)
	}
	if tr.RegionCount() != 1 {
		t.Errorf("region count = %d, want 1 covering region", tr.RegionCount())
	}
	if !tr.DirtyRegions()[0].Bounds.ContainsRect(viewport) {
		t.Errorf("covering region %v does not contain viewport %v",
			tr.DirtyRegions()[0].Bounds, viewport)
	}
	assertCovered(t, tr, leafRects...)
}

// TestFrame_NoFallbackWhenUnderThresholdThroughCollector is the companion
// guard: the same tree with few enough leaves stays partial — no gratuitous
// whole-window repaint.
func TestFrame_NoFallbackWhenUnderThresholdThroughCollector(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(8))
	c := NewCollector(tr)
	viewport := geometry.NewRect(0, 0, 2000, 600)

	root := newTestWidget(0, 0, 2000, 600)
	root.ClearRedraw()
	leafRects := make([]geometry.Rect, 0, 3)
	for i := 0; i < 3; i++ {
		r := geometry.NewRect(float32(i*300), 0, 20, 20)
		leaf := newTestWidget(r.Min.X, r.Min.Y, r.Width(), r.Height())
		leaf.SetNeedsRedraw(true)
		leaf.SetParent(root)
		root.AddChild(leaf)
		leafRects = append(leafRects, r)
	}

	c.Collect(root)
	tr.Finalize(viewport)

	if tr.IsFullRepaint() {
		t.Error("3 leaves vs max 8 must stay partial")
	}
	if tr.RegionCount() != 3 {
		t.Errorf("region count = %d, want 3", tr.RegionCount())
	}
	assertCovered(t, tr, leafRects...)
}

// TestFrame_AppendedDamageAfterFallbackStillCovered exercises the interleaving
// contract through the collector: tree collection triggers the fallback, then
// a further widget is marked dirty directly on the tracker in the same frame.
func TestFrame_AppendedDamageAfterFallbackStillCovered(t *testing.T) {
	const max = 2
	tr := NewTrackerWithOptions(WithMaxRegions(max))
	c := NewCollector(tr)
	viewport := geometry.NewRect(0, 0, 1000, 800)

	root := newTestWidget(0, 0, 1000, 800)
	root.ClearRedraw()
	collected := make([]geometry.Rect, 0, max+1)
	for i := 0; i < max+1; i++ {
		r := geometry.NewRect(float32(i*250), 0, 20, 20)
		leaf := newTestWidget(r.Min.X, r.Min.Y, r.Width(), r.Height())
		leaf.SetNeedsRedraw(true)
		leaf.SetParent(root)
		root.AddChild(leaf)
		collected = append(collected, r)
	}

	c.Collect(root)
	tr.Finalize(viewport)
	if !tr.IsFullRepaint() {
		t.Fatal("collection should have triggered the fallback")
	}

	// Late damage arriving after the fallback — even outside the viewport.
	late := geometry.NewRect(1200, 900, 60, 60)
	tr.MarkDirty(late)
	tr.Finalize(viewport)

	if !tr.IsFullRepaint() || tr.RegionCount() != 1 {
		t.Fatalf("post-fallback append must keep 1 covering region; "+
			"full=%v count=%d", tr.IsFullRepaint(), tr.RegionCount())
	}
	assertCovered(t, tr, append(collected, late)...)
}

// TestFrame_CrossFrameResetLeavesNoResidue runs two full frame lifecycles on
// one tracker and proves frame 2 starts clean: neither regions nor fallback
// state survive Reset, and a damage-free frame is skippable.
func TestFrame_CrossFrameResetLeavesNoResidue(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(2))
	c := NewCollector(tr)
	viewport := geometry.NewRect(0, 0, 800, 600)

	// Frame 1: enough leaves to force a fallback.
	root := newTestWidget(0, 0, 800, 600)
	root.ClearRedraw()
	frame1 := make([]geometry.Rect, 0, 3)
	for i := 0; i < 3; i++ {
		r := geometry.NewRect(float32(i*250), 0, 20, 20)
		leaf := newTestWidget(r.Min.X, r.Min.Y, r.Width(), r.Height())
		leaf.SetNeedsRedraw(true)
		leaf.SetParent(root)
		root.AddChild(leaf)
		frame1 = append(frame1, r)
	}
	c.Collect(root)
	tr.Finalize(viewport)
	if !tr.IsFullRepaint() {
		t.Fatal("frame 1 should fall back")
	}
	assertCovered(t, tr, frame1...)

	// Frame 2: reset, then clear every redraw flag to simulate an idle frame.
	tr.Reset()
	widget.ClearRedrawInTree(root)
	c.Collect(root)

	if !tr.IsEmpty() {
		t.Errorf("frame 2 carries residue: %v", tr.DirtyRegions())
	}
	if tr.IsFullRepaint() {
		t.Error("fallback state leaked into frame 2")
	}
	tr.Finalize(viewport)
	if !tr.IsEmpty() {
		t.Error("idle frame must remain empty after Finalize and be skippable")
	}

	// Frame 3: one new dirty leaf produces a partial frame — proving the
	// tracker still works normally after a skipped frame.
	leaf := newTestWidget(42, 42, 10, 10)
	leaf.SetNeedsRedraw(true)
	leaf.SetParent(root)
	root.AddChild(leaf)
	tr.Reset()
	c.Collect(root)
	tr.Finalize(viewport)

	if tr.IsFullRepaint() {
		t.Error("frame 3 with one leaf must not be a full repaint")
	}
	if tr.RegionCount() != 1 || tr.DirtyRegions()[0].Bounds != leaf.ScreenBounds() {
		t.Errorf("frame 3 regions = %v, want single leaf %v",
			tr.DirtyRegions(), leaf.ScreenBounds())
	}
}

// TestFrame_ContainmentInvariantAfterMergeAndClip combines clipping, leaf
// priority and merging in one tree: every visible changed area must remain
// covered by a final region after the full collect → finalize pipeline.
func TestFrame_ContainmentInvariantAfterMergeAndClip(t *testing.T) {
	tr := NewTracker()
	c := NewCollector(tr)
	viewport := geometry.NewRect(0, 0, 400, 400)

	vp := newViewportWidget(400, 400)
	vp.ClearRedraw()

	// Two overlapping dirty leaves inside the viewport (merge into one),
	// plus one leaf scrolled entirely out of view (must vanish).
	in1 := newTestWidget(0, 0, 100, 100)
	in2 := newTestWidget(50, 50, 100, 100)
	offscreen := newTestWidget(0, 900, 100, 100)
	for _, w := range []*testWidget{in1, in2, offscreen} {
		w.SetNeedsRedraw(true)
		w.SetParent(vp)
		vp.kids = append(vp.kids, w)
	}

	c.Collect(vp)
	tr.Finalize(viewport)

	// The offscreen leaf contributes nothing.
	for _, r := range tr.DirtyRegions() {
		if r.Bounds.Min.Y >= 400 {
			t.Errorf("offscreen damage leaked into region %v", r.Bounds)
		}
	}
	// Both visible leaves' in-view areas remain covered after merging.
	assertCovered(t, tr,
		geometry.NewRect(0, 0, 100, 100),
		geometry.NewRect(50, 50, 100, 100),
	)
	assertEveryRegionInside(t, tr, viewport)
}
