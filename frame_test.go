package eff

import (
	"sync"
	"testing"
)

// attach builds a small tree and returns its nodes.
func buildTree(t *testing.T, g *fakeGraphics) (root *Shape, parent *Shape, children []*Shape) {
	t.Helper()
	root = newShapeWithRect(g, Rect{W: 100, H: 100})
	root.SetBackgroundColor(White())

	parent = newShapeWithRect(g, Rect{X: 0, Y: 0, W: 50, H: 50})
	if err := root.AddChild(parent); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 3; i++ {
		child := newShapeWithRect(g, Rect{X: i * 10, Y: 0, W: 8, H: 8})
		child.SetBackgroundColor(White())
		if err := parent.AddChild(child); err != nil {
			t.Fatal(err)
		}
		children = append(children, child)
	}
	return root, parent, children
}

// Every Begin event in a frame must report the same scale, and every visible
// node (including nested children) must be drawn.
func TestFrame_SingleScaleAcrossWholeTree(t *testing.T) {
	g := newFakeGraphics(1.0)
	root, parent, children := buildTree(t, g)

	g.BeginFrame(2.0)
	root.Draw(nil)
	g.EndFrame()

	seen := map[*Shape]bool{}
	for _, ev := range g.events {
		if ev.scale != 2.0 {
			t.Fatalf("shape drawn at scale %v, frame scale was 2.0", ev.scale)
		}
		seen[ev.shape] = true
	}
	expected := append([]*Shape{root, parent}, children...)
	for _, s := range expected {
		if !seen[s] {
			t.Fatal("expected node was not drawn in the frame")
		}
	}
}

// A scale change forces every node to get a fresh texture at the new scale in
// the same frame: no old-scale texture may be reused.
func TestFrame_ScaleChangeRecreatesAllInOneFrame(t *testing.T) {
	g := newFakeGraphics(1.0)
	root, _, children := buildTree(t, g)

	// First frame at scale 1: textures created.
	g.BeginFrame(1.0)
	root.Draw(nil)
	g.EndFrame()
	if g.textureCount() != 5 {
		t.Fatalf("expected 5 textures, got %d", g.textureCount())
	}

	// Simulate the canvas refresh: invalidate all textures and change scale.
	root.SetShouldDraw(true)
	root.SetTextureInvalid(true)
	root.RedrawChildren()
	root.InvalidateChildTextures()

	g.BeginFrame(3.0)
	start := len(g.events)
	root.Draw(nil)
	g.EndFrame()
	frameEvents := g.events[start:]

	for _, ev := range frameEvents {
		if ev.reused {
			t.Fatal("no texture may be reused in the frame after a scale change")
		}
		if ev.scale != 3.0 {
			t.Fatalf("texture created at stale scale %v", ev.scale)
		}
		// Width reflects the new scale (rect width * 3).
		if ev.width != ev.shape.Rect().W*3 {
			t.Fatalf("texture width %d does not match scale 3 for rect width %d", ev.width, ev.shape.Rect().W)
		}
	}

	// Still exactly one texture per node: recreation destroys the old ones.
	if g.textureCount() != 5 {
		t.Fatalf("texture count must stay one per node, got %d", g.textureCount())
	}
	for _, c := range children {
		if ft, ok := g.textures[c]; ok && ft.w != c.Rect().W*3 {
			t.Fatal("child texture not rebuilt at the new scale")
		}
	}
}

// The set of nodes rendered is the snapshot at frame start. A node added while
// traversal is in flight (blocked by the frame lock) appears only in the next
// frame, and a removed node never appears.
func TestFrame_NodeSetSnapshot(t *testing.T) {
	g := newFakeGraphics(1.0)
	root, parent, children := buildTree(t, g)

	var added *Shape
	var wg sync.WaitGroup

	// Hold the frame lock indirectly by starting a draw; instead, verify the
	// blocking contract directly through the tree lock.
	lock := root.frameLock()
	lock.RLock()

	// While the frame read lock is held, AddChild/RemoveChild must block.
	done := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		added = newShapeWithRect(g, Rect{X: 0, Y: 0, W: 4, H: 4})
		if err := parent.AddChild(added); err != nil {
			t.Error(err)
		}
		close(done)
	}()
	go func() {
		defer wg.Done()
		if err := parent.RemoveChild(children[0]); err != nil {
			t.Error(err)
		}
	}()

	select {
	case <-done:
		t.Fatal("AddChild must block while a frame is traversing the tree")
	default:
	}

	// Children visible during the frame are still the original three.
	if len(parent.Children()) != 3 {
		t.Fatalf("frame must see the original node set, got %d", len(parent.Children()))
	}

	lock.RUnlock()
	wg.Wait()

	// After the frame, mutations have landed.
	if len(parent.Children()) != 3 { // -1 removed +1 added
		t.Fatalf("expected 3 children after remove+add, got %d", len(parent.Children()))
	}

	// Next frame renders exactly the post-mutation set: added present, removed gone.
	g.BeginFrame(1.0)
	root.Draw(nil)
	g.EndFrame()

	drawn := map[*Shape]bool{}
	for _, ev := range g.events {
		drawn[ev.shape] = true
	}
	if !drawn[added] {
		t.Fatal("newly added node must be visible in the next frame")
	}
	if drawn[children[0]] {
		t.Fatal("removed node must never be drawn after removal")
	}
}

// A removed node releases its texture and leaves no ghost in the cache.
func TestFrame_RemovedNodeReleasesTexture(t *testing.T) {
	g := newFakeGraphics(1.0)
	root, parent, children := buildTree(t, g)

	g.BeginFrame(1.0)
	root.Draw(nil)
	g.EndFrame()

	removed := children[1]
	oldTex := g.textures[removed]
	if oldTex == nil {
		t.Fatal("expected a cached texture for the child")
	}

	if err := parent.RemoveChild(removed); err != nil {
		t.Fatal(err)
	}

	if !oldTex.destroyed {
		t.Fatal("removing a node must destroy its cached texture")
	}
	if g.textureCount() != 4 {
		t.Fatalf("removed node's texture must leave the cache, got %d", g.textureCount())
	}

	// The next frame renders the parent fully (background fill overwrites any
	// previous content) without the removed child.
	g.BeginFrame(1.0)
	start := len(g.events)
	root.Draw(nil)
	g.EndFrame()
	for _, ev := range g.events[start:] {
		if ev.shape == removed {
			t.Fatal("removed node reappeared in a later frame")
		}
	}
}

// Zero-sized shapes are skipped together with their subtree, create nothing,
// and do not unbalance the composition stack or break the rest of the frame.
func TestFrame_ZeroSizeIsolated(t *testing.T) {
	g := newFakeGraphics(1.0)
	root := newShapeWithRect(g, Rect{W: 100, H: 100})

	zero := newShapeWithRect(g, Rect{X: 0, Y: 0, W: 0, H: 10})
	zeroChild := newShapeWithRect(g, Rect{X: 0, Y: 0, W: 5, H: 5})
	if err := zero.AddChild(zeroChild); err != nil {
		t.Fatal(err)
	}
	if err := root.AddChild(zero); err != nil {
		t.Fatal(err)
	}

	sibling := newShapeWithRect(g, Rect{X: 10, Y: 0, W: 5, H: 5})
	if err := root.AddChild(sibling); err != nil {
		t.Fatal(err)
	}

	g.BeginFrame(1.0)
	root.Draw(nil)
	g.EndFrame()

	drawn := map[*Shape]bool{}
	for _, ev := range g.events {
		drawn[ev.shape] = true
	}
	if drawn[zero] || drawn[zeroChild] {
		t.Fatal("zero-sized shape and its subtree must be skipped")
	}
	if !drawn[root] || !drawn[sibling] {
		t.Fatal("the root and healthy sibling must still render")
	}

	// Every Begin was matched by an End (stack balanced).
	if len(g.composites) != len(g.events) {
		t.Fatalf("unbalanced stack: %d begins vs %d ends", len(g.events), len(g.composites))
	}
}

// A texture creation failure on one node must not leave partial state, must not
// poison future frames, and must not prevent siblings from compositing.
func TestFrame_TextureFailureIsolated(t *testing.T) {
	g := newFakeGraphics(1.0)
	g.failOnID = true
	g.failID = 42

	root := newShapeWithRect(g, Rect{W: 100, H: 100})
	bad := newShapeWithRect(g, Rect{X: 42, Y: 0, W: 10, H: 10})
	good := newShapeWithRect(g, Rect{X: 7, Y: 0, W: 10, H: 10})
	if err := root.AddChild(bad); err != nil {
		t.Fatal(err)
	}
	if err := root.AddChild(good); err != nil {
		t.Fatal(err)
	}

	g.BeginFrame(1.0)
	root.Draw(nil) // must not panic despite the failing child
	g.EndFrame()

	if g.textureCount() != 2 { // root + good only
		t.Fatalf("failed node must not be cached, got %d textures", g.textureCount())
	}

	// Balanced stack: the failed Begin pushed nothing, so the root End matches.
	if len(g.composites) != len(g.events) {
		t.Fatalf("failed node unbalanced the stack: %d begins vs %d ends", len(g.events), len(g.composites))
	}

	// Once the failure condition clears, the node renders normally next frame.
	g.failOnID = false
	bad.SetShouldDraw(true)
	root.SetShouldDraw(true)
	g.BeginFrame(1.0)
	start := len(g.events)
	root.Draw(nil)
	g.EndFrame()
	drawn := map[*Shape]bool{}
	for _, ev := range g.events[start:] {
		drawn[ev.shape] = true
	}
	if !drawn[bad] {
		t.Fatal("node should recover and render once texture creation succeeds")
	}
}

// Repeated scale changes interleaved with add/remove must converge to a cache
// whose size equals the live node count, with no growth across frames.
func TestFrame_ChurnStaysBounded(t *testing.T) {
	g := newFakeGraphics(1.0)
	root := newShapeWithRect(g, Rect{W: 200, H: 200})

	const frames = 100
	scale := 1.0
	var live []*Shape

	for frame := 0; frame < frames; frame++ {
		// Toggle scale every few frames.
		if frame%7 == 0 {
			if scale == 1.0 {
				scale = 2.0
			} else {
				scale = 1.0
			}
			root.SetTextureInvalid(true)
			root.InvalidateChildTextures()
		}

		// Alternate adding and removing a node.
		if frame%2 == 0 {
			s := newShapeWithRect(g, Rect{X: frame, Y: 0, W: 4, H: 4})
			if err := root.AddChild(s); err != nil {
				t.Fatal(err)
			}
			live = append(live, s)
		} else if len(live) > 0 {
			victim := live[0]
			live = live[1:]
			if err := root.RemoveChild(victim); err != nil {
				t.Fatal(err)
			}
		}

		g.BeginFrame(scale)
		root.SetShouldDraw(true)
		root.RedrawChildren()
		root.Draw(nil)
		g.EndFrame()
		g.PruneTextures(root)
	}

	// Final stable cache size must equal the live node count (root + children).
	want := 1 + len(live)
	if g.textureCount() != want {
		t.Fatalf("after %d churn frames cache has %d textures, expected %d live nodes",
			frames, g.textureCount(), want)
	}
}

// After any number of changes, the final frame corresponds exactly to the last
// effective scale and node set.
func TestFrame_FinalStateMatchesLastChange(t *testing.T) {
	g := newFakeGraphics(1.0)
	root, _, _ := buildTree(t, g)

	// Drive several scale + structural changes.
	g.BeginFrame(1.0)
	root.Draw(nil)
	g.EndFrame()

	extra := newShapeWithRect(g, Rect{X: 30, Y: 0, W: 6, H: 6})
	if err := root.AddChild(extra); err != nil {
		t.Fatal(err)
	}
	root.SetTextureInvalid(true)
	root.InvalidateChildTextures()

	g.BeginFrame(4.0)
	start := len(g.events)
	root.RedrawChildren()
	root.Draw(nil)
	g.EndFrame()

	// All events in the final frame use the last scale (4.0) and include the
	// newly added node.
	var lastFrameEvents []drawEvent
	lastFrameEvents = append(lastFrameEvents, g.events[start:]...)
	for _, ev := range lastFrameEvents {
		if ev.scale != 4.0 {
			t.Fatalf("final frame contains scale %v, expected 4.0", ev.scale)
		}
	}
	drawn := map[*Shape]bool{}
	for _, ev := range lastFrameEvents {
		drawn[ev.shape] = true
	}
	if !drawn[extra] {
		t.Fatal("final frame missing the most recently added node")
	}
	if g.textureCount() != 6 { // root, parent, 3 children, extra
		t.Fatalf("expected 6 live textures, got %d", g.textureCount())
	}
}
