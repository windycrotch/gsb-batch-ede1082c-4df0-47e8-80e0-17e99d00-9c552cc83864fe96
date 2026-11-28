package eff

import "log"

type shape interface {
	Drawable

	SetBackgroundColor(Color)
	BackgroundColor() Color

	Clear()

	DrawPoint(Point, Color)
	DrawPoints([]Point, Color)
	DrawColorPoints([]Point, []Color)

	DrawLine(Point, Point, Color)
	DrawLines([]Point, Color)

	StrokeRect(Rect, Color)
	StrokeRects([]Rect, Color)
	StrokeColorRects([]Rect, []Color)
	FillRect(Rect, Color)
	FillRects([]Rect, Color)
	FillColorRects([]Rect, []Color)

	DrawImage(Image, Rect)
}

// Shape struct that can be added as a child to a canvas or another Shape
type Shape struct {
	drawable

	bgColor   Color
	drawCalls []func(Graphics)
}

// frameDrawable is implemented by Shape and therefore promoted to every type
// that embeds Shape. It lets the frame traversal descend into a child without
// re-acquiring the frame read lock.
type frameDrawable interface {
	drawFrame(canvas Canvas)
}

// Draw this draws the shape and all of its children to the canvas, typically called by the canvas its added to.
//
// The frame lock is acquired exactly once here and held for the whole tree
// traversal, so the set of nodes rendered is the snapshot that existed at the
// start of the frame: AddChild/RemoveChild block until the frame completes.
func (shape *Shape) Draw(canvas Canvas) {
	lock := shape.frameLock()
	lock.RLock()
	defer lock.RUnlock()

	shape.draw(canvas)
}

// drawFrame is the lock-free traversal entry point used while an ancestor
// already holds the frame read lock.
func (shape *Shape) drawFrame(canvas Canvas) {
	shape.draw(canvas)
}

// draw performs the actual traversal. It assumes the frame read lock is held
// by an ancestor (or by Draw itself) and never re-acquires it.
func (shape *Shape) draw(canvas Canvas) {
	shape.mu.RLock()
	graphics := shape.graphics
	children := make([]Drawable, len(shape.children))
	copy(children, shape.children)
	rect := shape.rect
	shape.mu.RUnlock()

	if graphics == nil {
		return
	}

	// A zero-sized shape cannot own a texture. Skip it and its entire subtree
	// for this frame without touching the renderer, so it can never leave a
	// half-finished texture or corrupt the composition stack.
	if rect.W <= 0 || rect.H <= 0 {
		return
	}

	if err := graphics.Begin(shape); err != nil {
		// Texture creation failed. Nothing was pushed onto the renderer stack,
		// so the rest of the frame composites normally; this shape simply
		// contributes nothing and will be retried on the next frame.
		log.Printf("eff: skipping shape %v, Begin failed: %v", rect, err)
		return
	}

	if shape.ShouldDraw() {
		graphics.FillRect(Rect{X: 0, Y: 0, W: rect.W, H: rect.H}, shape.bgColor)
		for _, fn := range shape.drawCalls {
			fn(graphics)
		}
		shape.SetShouldDraw(false)

		for _, child := range children {
			if child == nil {
				continue
			}
			childRect := child.Rect()
			if rect.LocalInside(childRect) {
				// The frame lock is already held. Route through the lock-free
				// traversal for any Shape-based node (including types that
				// embed Shape, such as the grid/scroll components) so the read
				// lock is never taken recursively and cannot self-deadlock.
				if internal, ok := child.(frameDrawable); ok {
					internal.drawFrame(canvas)
				} else {
					child.Draw(canvas)
				}
			}
		}
	}

	if err := graphics.End(shape); err != nil {
		log.Printf("eff: End failed for shape %v: %v", rect, err)
	}
}

// SetBackgroundColor sets the background color of the shape
func (shape *Shape) SetBackgroundColor(c Color) {
	shape.bgColor = c
	shape.SetShouldDraw(true)
}

// BackgroundColor returns the current background color of the shape
func (shape *Shape) BackgroundColor() Color {
	return shape.bgColor
}

// Clear removes all the of current draw calls on the shape
func (shape *Shape) Clear() {
	shape.drawCalls = nil
	shape.SetShouldDraw(true)
}

// DrawPoint adds a single point to the shape
func (shape *Shape) DrawPoint(p Point, c Color) {
	shape.drawCalls = append(shape.drawCalls, func(g Graphics) {
		g.DrawPoint(p, c)
	})
	shape.SetShouldDraw(true)
}

// DrawPoints draws a slice of points to the shape all the same color
func (shape *Shape) DrawPoints(p []Point, c Color) {
	shape.drawCalls = append(shape.drawCalls, func(g Graphics) {
		g.DrawPoints(p, c)
	})
	shape.SetShouldDraw(true)
}

// DrawColorPoints draws a slice of points to the shape using different colors, expects color slice to equal the point slice
func (shape *Shape) DrawColorPoints(p []Point, c []Color) {
	shape.drawCalls = append(shape.drawCalls, func(g Graphics) {
		g.DrawColorPoints(p, c)
	})
	shape.SetShouldDraw(true)
}

// DrawLine draws a line to the shape
func (shape *Shape) DrawLine(p1 Point, p2 Point, c Color) {
	shape.drawCalls = append(shape.drawCalls, func(g Graphics) {
		g.DrawLine(p1, p2, c)
	})
	shape.SetShouldDraw(true)
}

// DrawLines draws a slice of lines to canvas using a single color.  The point slice length should be even since lines are defined by two points
func (shape *Shape) DrawLines(p []Point, c Color) {
	shape.drawCalls = append(shape.drawCalls, func(g Graphics) {
		g.DrawLines(p, c)
	})
	shape.SetShouldDraw(true)
}

// StrokeRect strokes a rect to the canvas
func (shape *Shape) StrokeRect(r Rect, c Color) {
	shape.drawCalls = append(shape.drawCalls, func(g Graphics) {
		g.StrokeRect(r, c)
	})
	shape.SetShouldDraw(true)
}

// StrokeRects strokes a slice of rects using a single color
func (shape *Shape) StrokeRects(r []Rect, c Color) {
	shape.drawCalls = append(shape.drawCalls, func(g Graphics) {
		g.StrokeRects(r, c)
	})
	shape.SetShouldDraw(true)
}

// StrokeColorRects strokes a slice of rects using different colors, expects the length of color slice to equal the length of the rect slice
func (shape *Shape) StrokeColorRects(r []Rect, c []Color) {
	shape.drawCalls = append(shape.drawCalls, func(g Graphics) {
		g.StrokeColorRects(r, c)
	})
	shape.SetShouldDraw(true)
}

// FillRect fills a single rect to the canvas
func (shape *Shape) FillRect(r Rect, c Color) {
	shape.drawCalls = append(shape.drawCalls, func(g Graphics) {
		g.FillRect(r, c)
	})
	shape.SetShouldDraw(true)
}

// FillRects fills a slice of rects to the canvas using a single color
func (shape *Shape) FillRects(r []Rect, c Color) {
	shape.drawCalls = append(shape.drawCalls, func(g Graphics) {
		g.FillRects(r, c)
	})
	shape.SetShouldDraw(true)
}

// FillColorRects fills a slice of rects to the canvas using a different color for each, expects the length of the color slice to equal the length of the rect slice
func (shape *Shape) FillColorRects(r []Rect, c []Color) {
	shape.drawCalls = append(shape.drawCalls, func(g Graphics) {
		g.FillColorRects(r, c)
	})
	shape.SetShouldDraw(true)
}

// DrawText draws a text string to the canvas
func (shape *Shape) DrawText(f Font, text string, c Color, p Point) {
	shape.drawCalls = append(shape.drawCalls, func(g Graphics) {
		g.DrawText(f, text, c, p)
	})
	shape.SetShouldDraw(true)
}

// DrawImage draws an image to the canvas
func (shape *Shape) DrawImage(i Image, r Rect) {
	shape.drawCalls = append(shape.drawCalls, func(g Graphics) {
		g.DrawImage(i, r)
	})
	shape.SetShouldDraw(true)
}
