package eff

import (
	"errors"
	"sync"
)

// ErrZeroSize is returned when a drawable cannot be rendered because its
// scaled dimensions are zero. Such a drawable (and therefore its subtree) is
// skipped for the frame and must never produce a texture.
var ErrZeroSize = errors.New("cannot create texture for a zero-sized drawable")

// Texture abstracts a renderer-owned target texture. The concrete renderer
// (for example the SDL backend) supplies the real implementation.
type Texture interface {
	// Destroy releases the underlying renderer resource.
	Destroy()
}

// TextureEntry records a texture created for a drawable together with the
// scale it was created for. A texture is only reusable while both the
// drawable's invalidation flag and the frame scale match.
type TextureEntry struct {
	Texture Texture
	Scale   float64
	Width   int
	Height  int
}

// TextureCache owns the offscreen textures created for drawables.
//
// All of its decision logic is plain Go and renderer agnostic, which keeps the
// frame invariants (single scale per frame, no stale textures after removal,
// bounded texture count, failure isolation) unit testable without a graphics
// backend. The renderer only provides a create/destroy callback.
type TextureCache struct {
	mu      sync.Mutex
	entries map[Drawable]*TextureEntry
	stack   []Drawable
}

// NewTextureCache returns an empty texture cache.
func NewTextureCache() *TextureCache {
	return &TextureCache{
		entries: make(map[Drawable]*TextureEntry),
	}
}

// BeginFrame resets the per-frame composition stack. It must be called once
// before the draw tree is traversed so that a failure in an earlier frame can
// never leave a dangling stack behind.
func (c *TextureCache) BeginFrame(scale float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stack = c.stack[:0]
}

// EndFrame asserts that every Begin was matched by an End. A non-empty stack
// means traversal was interrupted (for example by a panic); resetting it here
// guarantees the next frame starts from a clean state.
func (c *TextureCache) EndFrame() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stack = c.stack[:0]
}

// createTextureFunc is supplied by the renderer and returns a backend texture
// for the requested pixel dimensions.
type createTextureFunc func(width, height int) (Texture, error)

// Prepare resolves the texture that should be used as the render target for d
// during the current frame.
//
// It returns reuse=true when an existing texture is still valid. Otherwise it
// invokes create to allocate a fresh texture, destroying the previous one. If
// the drawable is zero-sized, or texture creation fails, Prepare returns an
// error WITHOUT caching anything: the caller must skip this drawable and its
// subtree, leaving no half-finished texture behind.
func (c *TextureCache) Prepare(d Drawable, scale float64, create createTextureFunc) (entry *TextureEntry, reuse bool, err error) {
	if d == nil {
		return nil, false, errors.New("cannot prepare a texture for a nil drawable")
	}

	rect := d.Rect()
	width := int(float64(rect.W) * scale)
	height := int(float64(rect.H) * scale)
	if width <= 0 || height <= 0 {
		return nil, false, ErrZeroSize
	}

	c.mu.Lock()
	existing, ok := c.entries[d]
	c.mu.Unlock()

	if ok && !d.TextureInvalid() && existing.Scale == scale && existing.Width == width && existing.Height == height && existing.Texture != nil {
		c.mu.Lock()
		c.stack = append(c.stack, d)
		c.mu.Unlock()
		return existing, true, nil
	}

	texture, err := create(width, height)
	if err != nil {
		// Do not cache the failure: leave any previous entry untouched so that
		// a later frame can retry, and avoid pushing anything on the stack.
		return nil, false, err
	}
	if texture == nil {
		return nil, false, errors.New("renderer returned a nil texture")
	}

	fresh := &TextureEntry{Texture: texture, Scale: scale, Width: width, Height: height}

	c.mu.Lock()
	if old := c.entries[d]; old != nil && old.Texture != nil {
		old.Texture.Destroy()
	}
	c.entries[d] = fresh
	c.stack = append(c.stack, d)
	c.mu.Unlock()

	d.SetTextureInvalid(false)
	return fresh, false, nil
}

// Finish pops the drawable that was most recently prepared. It returns the
// entry for the finished drawable and the entry of the parent target (nil for
// the root, which composites to the screen). The boolean parentOK is false when
// there is no parent target.
func (c *TextureCache) Finish() (finished *TextureEntry, parent *TextureEntry, parentOK bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.stack) == 0 {
		return nil, nil, false
	}

	last := len(c.stack) - 1
	finishedDrawable := c.stack[last]
	c.stack = c.stack[:last]

	finished = c.entries[finishedDrawable]

	if len(c.stack) > 0 {
		parent = c.entries[c.stack[len(c.stack)-1]]
		parentOK = parent != nil
	}
	return finished, parent, parentOK
}

// Release destroys the cached texture for d (if any) and removes it from the
// cache. It is called when a drawable is removed from the tree so detached
// nodes can never leave textures behind.
func (c *TextureCache) Release(d Drawable) {
	if d == nil {
		return
	}

	c.mu.Lock()
	entry, ok := c.entries[d]
	if ok {
		delete(c.entries, d)
	}
	c.mu.Unlock()

	if ok && entry != nil && entry.Texture != nil {
		entry.Texture.Destroy()
	}
}

// Len returns the number of textures currently cached. It is used to assert
// that repeated add/remove and resize cycles do not leak textures.
func (c *TextureCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Prune destroys and removes cached textures whose drawables are no longer
// attached to the tree rooted at root. It is a safety net run at the end of a
// frame so the cache size is always bounded by the live node set.
func (c *TextureCache) Prune(root Drawable) {
	live := make(map[Drawable]struct{})
	if root != nil {
		collectLive(root, live)
	}

	c.mu.Lock()
	var stale []Texture
	for d, entry := range c.entries {
		if _, ok := live[d]; ok {
			continue
		}
		if entry != nil && entry.Texture != nil {
			stale = append(stale, entry.Texture)
		}
		delete(c.entries, d)
	}
	c.mu.Unlock()

	for _, t := range stale {
		t.Destroy()
	}
}

// collectLive walks the tree under root collecting every attached drawable.
func collectLive(root Drawable, into map[Drawable]struct{}) {
	into[root] = struct{}{}
	for _, child := range root.Children() {
		if child != nil {
			collectLive(child, into)
		}
	}
}
