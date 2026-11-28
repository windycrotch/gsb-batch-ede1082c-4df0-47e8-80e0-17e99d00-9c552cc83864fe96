package eff

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

// Drawable interface describing required methods for drawable objects
type Drawable interface {
	Draw(canvas Canvas)

	SetRect(Rect)
	Rect() Rect
	ParentOffsetRect() Rect

	SetParent(Drawable)
	Parent() Drawable

	SetGraphics(Graphics)
	Graphics() Graphics

	SetUpdateHandler(func())
	HandleUpdate()

	SetGraphicsReadyHandler(func())

	SetResizeHandler(func())

	AddChild(Drawable) error
	RemoveChild(Drawable) error
	Children() []Drawable

	ShouldDraw() bool
	SetShouldDraw(bool)
	RedrawChildren()

	TextureInvalid() bool
	SetTextureInvalid(bool)
	InvalidateChildTextures()

	IsVisible() bool
}

type drawable struct {
	mu                   sync.RWMutex
	rect                 Rect
	parent               Drawable
	graphics             Graphics
	drawNeeded           atomic.Bool
	textureInvalid       atomic.Bool
	children             []Drawable
	updateHandler        func()
	graphicsReadyHandler func()
	resizeHandler        func()

	// frameMu serializes tree mutation (AddChild/RemoveChild) against frame
	// traversal. It is shared by every node in the same tree: the root creates
	// it and AddChild propagates it to the attached subtree. A frame therefore
	// renders an immutable snapshot of the node set that existed when the frame
	// began.
	frameMu *sync.RWMutex
}

func (d *drawable) init() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.children == nil {
		d.children = []Drawable{}
	}
}

// frameLock returns the tree-wide traversal/mutation lock, creating one for a
// detached tree on first use.
func (d *drawable) frameLock() *sync.RWMutex {
	d.mu.RLock()
	lock := d.frameMu
	d.mu.RUnlock()
	if lock != nil {
		return lock
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.frameMu == nil {
		d.frameMu = &sync.RWMutex{}
	}
	return d.frameMu
}

// attachFrameLock propagates the tree-wide lock to d and all of its children.
func (d *drawable) attachFrameLock(lock *sync.RWMutex) {
	if lock == nil {
		return
	}

	d.mu.Lock()
	d.frameMu = lock
	children := d.children
	d.mu.Unlock()

	for _, child := range children {
		if child != nil {
			attachFrameLockTo(child, lock)
		}
	}
}

// attachFrameLockTo is the interface-level entry point used across packages.
func attachFrameLockTo(d Drawable, lock *sync.RWMutex) {
	if holder, ok := d.(interface{ attachLock(*sync.RWMutex) }); ok {
		holder.attachLock(lock)
	}
}

// attachLock implements the frame lock propagation hook.
func (d *drawable) attachLock(lock *sync.RWMutex) {
	d.attachFrameLock(lock)
}

func (d *drawable) SetRect(r Rect) {
	resized := false
	if r.W != d.rect.W || r.H != d.rect.H {
		resized = true
	}

	d.rect = r
	if d.Parent() != nil {
		d.Parent().SetShouldDraw(true)
	}

	if resized {
		d.SetTextureInvalid(true)
		if d.resizeHandler != nil {
			d.resizeHandler()
		}
	}
}

func (d *drawable) Rect() Rect {
	return d.rect
}

func (d *drawable) SetParent(p Drawable) {
	d.mu.Lock()
	d.parent = p
	d.mu.Unlock()
}

func (d *drawable) Parent() Drawable {
	return d.parent
}

func (d *drawable) SetGraphics(g Graphics) {
	d.graphics = g
	if d.graphics != nil && d.graphicsReadyHandler != nil {
		d.graphicsReadyHandler()
	}

	for _, child := range d.children {
		child.SetGraphics(g)
	}
}

func (d *drawable) Graphics() Graphics {
	return d.graphics
}

func (d *drawable) Draw(c Canvas) {}

func (d *drawable) AddChild(c Drawable) error {
	if d == nil {
		return errors.New("parent is nil")
	}

	if c == nil {
		return errors.New("child was nil")
	}

	d.init()

	// Block tree mutation while a frame is traversing this tree.
	d.frameLock().Lock()
	defer d.frameLock().Unlock()

	d.mu.Lock()

	c.SetParent(Drawable(d))
	if lock := d.frameMu; lock != nil {
		attachFrameLockTo(c, lock)
	}

	d.children = append(d.children, c)
	d.mu.Unlock()

	if d.graphics != nil {
		c.SetGraphics(d.graphics)
	}
	d.SetShouldDraw(true)

	return nil
}

func (d *drawable) RemoveChild(c Drawable) error {
	if d == nil {
		return errors.New("parent is nil")
	}

	if c == nil {
		return errors.New("child is nil")
	}

	d.init()

	d.frameLock().Lock()
	defer d.frameLock().Unlock()

	d.mu.Lock()

	index := -1
	for i, child := range d.children {
		if c == child {
			index = i
			break
		}
	}
	if index == -1 {
		d.mu.Unlock()
		return fmt.Errorf("Could not find %v to remove", c)
	}

	removed := d.children[index]
	graphics := removed.Graphics()

	// Release every cached texture while the subtree still knows its graphics
	// backend. This must happen before SetGraphics(nil), otherwise the removed
	// node could no longer reach the backend and its texture would leak.
	releaseTexturesWith(graphics, removed)

	d.children[index].SetParent(nil)
	d.children[index].SetGraphics(nil)

	d.children = append(d.children[:index], d.children[index+1:]...)
	d.mu.Unlock()

	d.SetShouldDraw(true)
	return nil
}

// releaseTexturesWith asks g to release every texture held by d and its
// descendants. g is captured before the subtree is detached, so it remains
// reachable even though the nodes' own Graphics field is cleared afterwards.
func releaseTexturesWith(g Graphics, d Drawable) {
	if d == nil {
		return
	}
	if g != nil {
		g.ReleaseTexture(d)
	}
	for _, child := range d.Children() {
		releaseTexturesWith(g, child)
	}
}

func (d *drawable) Children() []Drawable {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.children
}

func (d *drawable) SetUpdateHandler(handler func()) {
	d.updateHandler = handler
}

// HandleUpdate invokes update handlers. It deliberately does not hold the
// frame lock while user code runs, because handlers are allowed to add and
// remove children; those changes take effect on the next frame.
func (d *drawable) HandleUpdate() {
	d.mu.RLock()
	handler := d.updateHandler
	children := make([]Drawable, len(d.children))
	copy(children, d.children)
	d.mu.RUnlock()

	if handler != nil {
		handler()
	}

	for _, child := range children {
		child.HandleUpdate()
	}
}

func (d *drawable) SetGraphicsReadyHandler(handler func()) {
	d.graphicsReadyHandler = handler
}

func (d *drawable) SetResizeHandler(handler func()) {
	d.resizeHandler = handler
}

func (d *drawable) ParentOffsetRect() Rect {
	pRect := Rect{}
	if d.parent != nil {
		pRect = d.parent.ParentOffsetRect()
	}

	return Rect{
		X: d.rect.X + pRect.X,
		Y: d.rect.Y + pRect.Y,
		W: d.rect.W,
		H: d.rect.H,
	}
}

func (d *drawable) ShouldDraw() bool {
	return d.drawNeeded.Load()
}

func (d *drawable) SetShouldDraw(b bool) {
	d.drawNeeded.Store(b)
	if d.Parent() != nil && b {
		d.Parent().SetShouldDraw(b)
	}
}

func (d *drawable) RedrawChildren() {
	for _, child := range d.children {
		child.SetShouldDraw(true)
		child.RedrawChildren()
	}
}

func (d *drawable) TextureInvalid() bool {
	return d.textureInvalid.Load()
}

func (d *drawable) SetTextureInvalid(invalid bool) {
	d.textureInvalid.Store(invalid)
}

func (d *drawable) InvalidateChildTextures() {
	for _, child := range d.children {
		child.SetTextureInvalid(true)
		child.InvalidateChildTextures()
	}
}

func (d *drawable) IsVisible() bool {
	if d.Parent() == nil {
		return false
	}

	rect := d.Rect()
	if rect.X+rect.W < 0 || rect.Y+rect.H < 0 {
		return false
	}
	for p := d.Parent(); p != nil; p = p.Parent() {
		rect.X += p.Rect().X
		rect.Y += p.Rect().Y
		if rect.X+rect.W < 0 || rect.Y+rect.H < 0 {
			return false
		}
	}

	return true
}
