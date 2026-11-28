package eff

import (
	"errors"
	"sync"
	"testing"
)

// countingTexture records destroys so leak/cleanup invariants are observable.
type countingTexture struct {
	destroyed bool
}

func (t *countingTexture) Destroy() { t.destroyed = true }

func newShapeWithRect(g Graphics, r Rect) *Shape {
	s := &Shape{}
	s.SetRect(r)
	s.SetGraphics(g)
	return s
}

// A cache with no create calls returns zero entries and a healthy stack.
func TestTextureCache_Empty(t *testing.T) {
	c := NewTextureCache()
	if c.Len() != 0 {
		t.Fatalf("new cache should be empty, got %d", c.Len())
	}
	// Finish on an empty stack must not panic and reports no parent.
	if finished, parent, ok := c.Finish(); finished != nil || parent != nil || ok {
		t.Fatal("Finish on empty cache should return zero values")
	}
}

func TestTextureCache_ReuseWhileValid(t *testing.T) {
	c := NewTextureCache()
	s := &Shape{}
	s.SetRect(Rect{W: 10, H: 10})

	createCalls := 0
	create := func(w, h int) (Texture, error) {
		createCalls++
		return &countingTexture{}, nil
	}

	c.BeginFrame(1.0)
	first, reused, err := c.Prepare(s, 1.0, create)
	if err != nil || reused || first == nil {
		t.Fatalf("first Prepare should create, reused=%v err=%v", reused, err)
	}
	c.Finish()
	c.EndFrame()

	// Still valid (not invalidated, same scale/size) -> reuse, no new texture.
	c.BeginFrame(1.0)
	second, reused, err := c.Prepare(s, 1.0, create)
	if err != nil || !reused || second != first {
		t.Fatalf("second Prepare should reuse the texture, reused=%v err=%v", reused, err)
	}
	c.Finish()
	c.EndFrame()

	if createCalls != 1 {
		t.Fatalf("expected exactly one create call, got %d", createCalls)
	}
	if c.Len() != 1 {
		t.Fatalf("cache should hold one texture, got %d", c.Len())
	}
}

func TestTextureCache_RecreateOnScaleChange(t *testing.T) {
	c := NewTextureCache()
	s := &Shape{}
	s.SetRect(Rect{W: 10, H: 10})

	var textures []*countingTexture
	create := func(w, h int) (Texture, error) {
		ct := &countingTexture{}
		textures = append(textures, ct)
		return ct, nil
	}

	c.BeginFrame(1.0)
	first, _, err := c.Prepare(s, 1.0, create)
	if err != nil {
		t.Fatal(err)
	}
	c.Finish()

	// Scale change: even without explicit invalidation, the scale mismatch
	// forces recreation and destroys the old texture.
	c.BeginFrame(2.0)
	second, reused, err := c.Prepare(s, 2.0, create)
	if err != nil || reused {
		t.Fatalf("scale change must recreate, reused=%v err=%v", reused, err)
	}
	if second == first {
		t.Fatal("a new texture must be created on scale change")
	}
	c.Finish()
	c.EndFrame()

	if !textures[0].destroyed {
		t.Fatal("the old-scale texture must be destroyed when recreated")
	}
	if c.Len() != 1 {
		t.Fatalf("cache must not grow after recreation, got %d entries", c.Len())
	}
}

func TestTextureCache_RecreateOnInvalidation(t *testing.T) {
	c := NewTextureCache()
	s := &Shape{}
	s.SetRect(Rect{W: 10, H: 10})

	var textures []*countingTexture
	create := func(w, h int) (Texture, error) {
		ct := &countingTexture{}
		textures = append(textures, ct)
		return ct, nil
	}

	c.BeginFrame(1.0)
	if _, _, err := c.Prepare(s, 1.0, create); err != nil {
		t.Fatal(err)
	}
	c.Finish()

	s.SetTextureInvalid(true)

	c.BeginFrame(1.0)
	if _, reused, err := c.Prepare(s, 1.0, create); err != nil || reused {
		t.Fatalf("invalidated texture must be recreated, reused=%v err=%v", reused, err)
	}
	c.Finish()
	c.EndFrame()

	if !textures[0].destroyed {
		t.Fatal("invalidated texture must be destroyed")
	}
	if c.Len() != 1 {
		t.Fatalf("cache size must remain bounded, got %d", c.Len())
	}
}

func TestTextureCache_ZeroSizeRejected(t *testing.T) {
	c := NewTextureCache()
	s := &Shape{}
	s.SetRect(Rect{W: 0, H: 10})

	createCalled := false
	create := func(w, h int) (Texture, error) {
		createCalled = true
		return &countingTexture{}, nil
	}

	c.BeginFrame(1.0)
	if _, _, err := c.Prepare(s, 1.0, create); !errors.Is(err, ErrZeroSize) {
		t.Fatalf("expected ErrZeroSize, got %v", err)
	}
	if createCalled {
		t.Fatal("the renderer must not be asked to create a zero-sized texture")
	}
	if c.Len() != 0 {
		t.Fatal("zero-sized shape must not be cached")
	}
	// The stack must be untouched so subsequent Finish calls stay balanced.
	if finished, _, _ := c.Finish(); finished != nil {
		t.Fatal("a rejected Prepare must not push onto the stack")
	}
	c.EndFrame()
}

func TestTextureCache_CreateFailureNotCached(t *testing.T) {
	c := NewTextureCache()
	s := &Shape{}
	s.SetRect(Rect{W: 10, H: 10})

	boom := errors.New("boom")
	failCreate := func(w, h int) (Texture, error) { return nil, boom }

	c.BeginFrame(1.0)
	if _, _, err := c.Prepare(s, 1.0, failCreate); !errors.Is(err, boom) {
		t.Fatalf("expected creation error, got %v", err)
	}
	if c.Len() != 0 {
		t.Fatal("a failed creation must not cache anything")
	}

	// A later frame with a healthy create must succeed (no poisoned entry).
	c.BeginFrame(1.0)
	good := &countingTexture{}
	if _, reused, err := c.Prepare(s, 1.0, func(int, int) (Texture, error) { return good, nil }); err != nil || reused {
		t.Fatalf("retry after failure should create fresh, reused=%v err=%v", reused, err)
	}
	c.Finish()
	c.EndFrame()
	if c.Len() != 1 {
		t.Fatalf("successful retry should cache one texture, got %d", c.Len())
	}
}

func TestTextureCache_ReleaseRemovesAndDestroys(t *testing.T) {
	c := NewTextureCache()
	s := &Shape{}
	s.SetRect(Rect{W: 10, H: 10})
	ct := &countingTexture{}

	c.BeginFrame(1.0)
	if _, _, err := c.Prepare(s, 1.0, func(int, int) (Texture, error) { return ct, nil }); err != nil {
		t.Fatal(err)
	}
	c.Finish()
	c.EndFrame()

	c.Release(s)
	if !ct.destroyed {
		t.Fatal("Release must destroy the texture")
	}
	if c.Len() != 0 {
		t.Fatal("Release must remove the cache entry")
	}
	// Releasing again / nil must be safe.
	c.Release(s)
	c.Release(nil)
}

// Repeated add/remove-style cycles must not leak textures: the cache size must
// stay bounded by the number of live drawables, no matter how many cycles run.
func TestTextureCache_RepeatedCyclesDoNotLeak(t *testing.T) {
	c := NewTextureCache()
	create := func(w, h int) (Texture, error) { return &countingTexture{}, nil }

	const cycles = 200
	for cycle := 0; cycle < cycles; cycle++ {
		c.BeginFrame(1.0)
		// Each cycle uses a fresh drawable, simulating add then remove.
		s := &Shape{}
		s.SetRect(Rect{W: 5, H: 5})
		if _, _, err := c.Prepare(s, 1.0, create); err != nil {
			t.Fatal(err)
		}
		c.Finish()
		c.EndFrame()
		c.Release(s) // node removed before/around the next frame
	}

	if c.Len() != 0 {
		t.Fatalf("after %d add/remove cycles cache must be empty, got %d", cycles, c.Len())
	}
}

func TestTextureCache_PruneReclaimsDetached(t *testing.T) {
	c := NewTextureCache()
	create := func(w, h int) (Texture, error) { return &countingTexture{}, nil }

	root := &Shape{}
	root.SetRect(Rect{W: 100, H: 100})
	child := &Shape{}
	child.SetRect(Rect{W: 10, H: 10})
	orphan := &Shape{}
	orphan.SetRect(Rect{W: 8, H: 8})

	if err := root.AddChild(child); err != nil {
		t.Fatal(err)
	}

	c.BeginFrame(1.0)
	for _, s := range []*Shape{root, child, orphan} {
		if _, _, err := c.Prepare(s, 1.0, create); err != nil {
			t.Fatal(err)
		}
	}
	c.EndFrame()

	if c.Len() != 3 {
		t.Fatalf("expected 3 cached textures, got %d", c.Len())
	}

	// orphan is not attached to root; prune must reclaim it but keep the live
	// root and child.
	c.Prune(root)
	if c.Len() != 2 {
		t.Fatalf("prune should leave only the 2 live nodes, got %d", c.Len())
	}
}

func TestTextureCache_ParentTargetStack(t *testing.T) {
	c := NewTextureCache()
	create := func(w, h int) (Texture, error) { return &countingTexture{}, nil }

	root := &Shape{}
	root.SetRect(Rect{W: 100, H: 100})
	child := &Shape{}
	child.SetRect(Rect{W: 10, H: 10})

	c.BeginFrame(1.0)
	rootEntry, _, err := c.Prepare(root, 1.0, create)
	if err != nil {
		t.Fatal(err)
	}
	childEntry, _, err := c.Prepare(child, 1.0, create)
	if err != nil {
		t.Fatal(err)
	}

	// Finishing the child reports the root as its composition target.
	finished, parent, ok := c.Finish()
	if finished != childEntry || !ok || parent != rootEntry {
		t.Fatal("child should composite onto the root texture")
	}
	// Finishing the root has no parent target (it composites to the screen).
	finished, parent, ok = c.Finish()
	if finished != rootEntry || ok || parent != nil {
		t.Fatal("root should composite to the default screen target")
	}
	c.EndFrame()
}

// Concurrent prepare/release/access must be race free; run with -race.
func TestTextureCache_Concurrent(t *testing.T) {
	c := NewTextureCache()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := &Shape{}
			s.SetRect(Rect{W: 3, H: 3})
			for j := 0; j < 50; j++ {
				c.BeginFrame(1.0)
				_, _, _ = c.Prepare(s, 1.0, func(int, int) (Texture, error) {
					return &countingTexture{}, nil
				})
				_, _, _ = c.Finish()
				c.EndFrame()
				c.Len()
			}
			c.Release(s)
		}(i)
	}
	wg.Wait()
}
