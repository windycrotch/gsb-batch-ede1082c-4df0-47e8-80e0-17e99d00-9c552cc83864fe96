package eff

// Graphics describes the Graphics struct which is used to add graphics to the canvas
type Graphics interface {
	DrawPoints(points []Point, color Color)
	DrawPoint(Point, Color)
	DrawColorPoints([]Point, []Color)

	DrawLine(Point, Point, Color)
	DrawLines([]Point, Color)

	StrokeRect(Rect, Color)
	StrokeRects([]Rect, Color)
	StrokeColorRects([]Rect, []Color)
	FillRect(Rect, Color)
	FillRects([]Rect, Color)
	FillColorRects([]Rect, []Color)

	DrawText(Font, string, Color, Point) error
	GetTextSize(Font, string) (int, int, error)

	DrawImage(Image, Rect) error

	// BeginFrame is called once before the draw tree is traversed for a frame.
	// The scale passed in is the single scale that every drawable in the frame
	// must be rendered at; it must not change while the tree is being drawn.
	BeginFrame(scale float64)

	// EndFrame is called once after the draw tree has been fully traversed.
	EndFrame()

	// Begin prepares the render target for a shape. It returns an error when
	// the shape cannot be rendered (zero size or texture creation failure); in
	// that case the shape and its subtree are skipped and no partial texture is
	// left behind.
	Begin(*Shape) error
	End(*Shape) error

	// ReleaseTexture frees any cached texture held for the drawable. It is
	// invoked when the drawable is removed from the tree.
	ReleaseTexture(Drawable)
}
