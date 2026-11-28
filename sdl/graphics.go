package sdl

import (
	"errors"
	"fmt"

	"github.com/forestgiant/eff"
	"github.com/forestgiant/eff/util"
)

// Graphics sdl graphics struct
type Graphics struct {
	renderer *renderer
	// scale is the global scale captured at the start of each frame. It is
	// only mutated from the SDL main thread between frames, so every shape in
	// a frame is rendered at the same scale.
	scale float64
	// cache owns the decision logic for texture reuse, recreation, release and
	// failure isolation. All of it is pure Go and unit tested in the eff
	// package; this type only supplies SDL create/destroy callbacks.
	cache *eff.TextureCache
}

// sdlTexture adapts an SDL texture to the eff.Texture interface.
type sdlTexture struct {
	texture *texture
}

func (t *sdlTexture) Destroy() {
	if t != nil && t.texture != nil {
		t.texture.destroy()
		t.texture = nil
	}
}

// NewGraphics creates a new Graphics with an sdl renderer pointer
func NewGraphics(r *renderer, s float64) *Graphics {
	return &Graphics{
		renderer: r,
		scale:    s,
		cache:    eff.NewTextureCache(),
	}
}

// BeginFrame records the scale that will be used for the whole frame and
// resets the composition stack.
func (graphics *Graphics) BeginFrame(scale float64) {
	graphics.scale = scale
	graphics.cache.BeginFrame(scale)
}

// EndFrame marks the end of the frame and clears any residual stack state.
func (graphics *Graphics) EndFrame() {
	graphics.cache.EndFrame()
}

// Scale returns the scale captured for the current frame.
func (graphics *Graphics) Scale() float64 {
	return graphics.scale
}

// CachedTextureCount exposes the number of live cached textures; it backs the
// no-leak invariant checks.
func (graphics *Graphics) CachedTextureCount() int {
	return graphics.cache.Len()
}

// PruneTextures releases textures belonging to drawables that are no longer in
// the tree rooted at root.
func (graphics *Graphics) PruneTextures(root eff.Drawable) {
	graphics.cache.Prune(root)
}

// Begin this must be called before calling draw functions. It resolves the
// render target for the shape through the texture cache. It returns an error
// (without caching or leaving partial state) for zero-sized shapes or when
// texture creation fails, so the caller can skip that subtree safely.
func (graphics *Graphics) Begin(shape *eff.Shape) error {
	scale := graphics.scale

	entry, reuse, err := graphics.cache.Prepare(shape, scale, func(w, h int) (eff.Texture, error) {
		var t *texture
		var createErr error
		mainThread <- func() {
			t, createErr = graphics.renderer.createTexture(w, h)
		}
		if createErr != nil {
			return nil, createErr
		}
		if t == nil {
			return nil, errors.New("SDL_CreateTexture returned a nil texture")
		}
		return &sdlTexture{texture: t}, nil
	})
	if err != nil {
		return err
	}

	target := entry.Texture.(*sdlTexture).texture

	mainThread <- func() {
		if !reuse {
			if blendErr := graphics.renderer.setTextureBlendMode(target, blendModeBlend); blendErr != nil {
				fmt.Println("Begin: Set texture blend mode error", blendErr)
			}
		}
		if targetErr := graphics.renderer.setTarget(target); targetErr != nil {
			fmt.Println("Begin: Set target error", targetErr)
		}
	}

	return nil
}

// End this must be called at the end of a draw function. It composites the
// shape's texture onto its parent target (or the screen for the root) and pops
// the composition stack.
func (graphics *Graphics) End(shape *eff.Shape) error {
	finished, parent, parentOK := graphics.cache.Finish()
	if finished == nil {
		return errors.New("End called without a matching Begin")
	}

	child := shape.Rect()
	scale := graphics.scale
	child.X = int(float64(child.X) * scale)
	child.Y = int(float64(child.Y) * scale)
	child.W = int(float64(child.W) * scale)
	child.H = int(float64(child.H) * scale)

	srcRect := &rect{
		X: 0,
		Y: 0,
		W: int32(finished.Width),
		H: int32(finished.Height),
	}

	destRect := &rect{
		X: int32(child.X),
		Y: int32(child.Y),
		W: int32(child.W),
		H: int32(child.H),
	}

	var targetTexture *texture
	if parentOK {
		targetTexture = parent.Texture.(*sdlTexture).texture
	}

	var copyErr error
	mainThread <- func() {
		if err := graphics.renderer.setTarget(targetTexture); err != nil {
			fmt.Println("End setTarget error", err)
			copyErr = err
		}

		texture := finished.Texture.(*sdlTexture).texture
		if err := graphics.renderer.renderCopy(texture, srcRect, destRect); err != nil {
			fmt.Println("End renderCopy error", err)
			copyErr = err
		}
	}

	return copyErr
}

// ReleaseTexture frees the cached texture for the drawable.
func (graphics *Graphics) ReleaseTexture(d eff.Drawable) {
	graphics.cache.Release(d)
}

// DrawPoint draw a point on the screen specifying what color
func (graphics *Graphics) DrawPoint(point eff.Point, color eff.Color) {
	point = point.Scale(graphics.scale)
	mainThread <- func() {
		graphics.renderer.setDrawColor(
			uint8(color.R),
			uint8(color.G),
			uint8(color.B),
			uint8(color.A),
		)
		graphics.renderer.drawPoint(point.X, point.Y)
	}
}

// DrawPoints draw a slice of points all the same color to the screen
func (graphics *Graphics) DrawPoints(points []eff.Point, color eff.Color) {
	var sdlPoints []point
	scale := graphics.scale
	for _, p := range points {
		sdlPoints = append(sdlPoints, point{X: int32(float64(p.X) * scale), Y: int32(float64(p.Y) * scale)})
	}

	mainThread <- func() {
		graphics.renderer.setDrawColor(
			uint8(color.R),
			uint8(color.G),
			uint8(color.B),
			uint8(color.A),
		)

		graphics.renderer.drawPoints(sdlPoints)
	}
}

// DrawColorPoints draw a slide of colorPoints on the screen
func (graphics *Graphics) DrawColorPoints(points []eff.Point, colors []eff.Color) {
	if len(points) != len(colors) {
		fmt.Println("length of points and length of colors mismatch")
		return
	}

	scale := graphics.scale

	mainThread <- func() {
		for i := range points {
			p := points[i]
			c := colors[i]
			graphics.renderer.setDrawColor(
				uint8(c.R),
				uint8(c.G),
				uint8(c.B),
				uint8(c.A),
			)

			graphics.renderer.drawPoint(int(float64(p.X)*scale), int(float64(p.Y)*scale))
		}
	}
}

// DrawLine draw a line of to the screen with a color
func (graphics *Graphics) DrawLine(p1 eff.Point, p2 eff.Point, color eff.Color) {
	p1 = p1.Scale(graphics.scale)
	p2 = p2.Scale(graphics.scale)

	mainThread <- func() {
		graphics.renderer.setDrawColor(
			uint8(color.R),
			uint8(color.G),
			uint8(color.B),
			uint8(color.A),
		)
		graphics.renderer.drawLine(
			int(float64(p1.X)),
			int(float64(p1.Y)),
			int(float64(p2.X)),
			int(float64(p2.Y)),
		)
	}
}

// DrawLines a slice of lines to the screen all the same color
func (graphics *Graphics) DrawLines(points []eff.Point, color eff.Color) {
	if len(points) == 0 {
		return
	}
	var sdlPoints []point
	scale := graphics.scale
	for _, p := range points {
		p := point{X: int32(float64(p.X) * scale), Y: int32(float64(p.Y) * scale)}
		sdlPoints = append(sdlPoints, p)
	}

	mainThread <- func() {
		graphics.renderer.setDrawColor(
			uint8(color.R),
			uint8(color.G),
			uint8(color.B),
			uint8(color.A),
		)

		graphics.renderer.drawLines(sdlPoints)
	}
}

// StrokeRect draw an outlined rectangle to the screen with a color
func (graphics *Graphics) StrokeRect(r eff.Rect, color eff.Color) {
	scale := graphics.scale
	sdlRect := rect{
		X: int32(float64(r.X) * scale),
		Y: int32(float64(r.Y) * scale),
		W: int32(float64(r.W) * scale),
		H: int32(float64(r.H) * scale),
	}

	mainThread <- func() {
		graphics.renderer.setDrawColor(
			uint8(color.R),
			uint8(color.G),
			uint8(color.B),
			uint8(color.A),
		)

		graphics.renderer.drawRect(&sdlRect)
	}
}

// StrokeRects draw a slice of rectangles to the screen all the same color
func (graphics *Graphics) StrokeRects(rects []eff.Rect, color eff.Color) {
	var sdlRects []rect
	scale := graphics.scale
	for _, r := range rects {
		r := rect{
			X: int32(float64(r.X) * scale),
			Y: int32(float64(r.Y) * scale),
			W: int32(float64(r.W) * scale),
			H: int32(float64(r.H) * scale),
		}

		sdlRects = append(sdlRects, r)
	}

	mainThread <- func() {
		graphics.renderer.setDrawColor(
			uint8(color.R),
			uint8(color.G),
			uint8(color.B),
			uint8(color.A),
		)

		graphics.renderer.drawRects(sdlRects)
	}
}

// StrokeColorRects draw a slice of color rectangles to the screen
func (graphics *Graphics) StrokeColorRects(rects []eff.Rect, colors []eff.Color) {
	if len(rects) != len(colors) {
		fmt.Println("length of rects and length of colors mismatch")
		return
	}
	scale := graphics.scale
	mainThread <- func() {
		for i := range rects {
			r := rects[i]
			c := colors[i]
			graphics.renderer.setDrawColor(
				uint8(c.R),
				uint8(c.G),
				uint8(c.B),
				uint8(c.A),
			)

			sdlRect := rect{
				X: int32(float64(r.X) * scale),
				Y: int32(float64(r.Y) * scale),
				W: int32(float64(r.W) * scale),
				H: int32(float64(r.H) * scale),
			}

			graphics.renderer.drawRect(&sdlRect)
		}
	}
}

// FillRect draw a filled in rectangle to the screen
func (graphics *Graphics) FillRect(r eff.Rect, color eff.Color) {
	scale := graphics.scale
	sdlRect := rect{
		X: int32(float64(r.X) * scale),
		Y: int32(float64(r.Y) * scale),
		W: int32(float64(r.W) * scale),
		H: int32(float64(r.H) * scale),
	}

	mainThread <- func() {
		graphics.renderer.setDrawColor(
			uint8(color.R),
			uint8(color.G),
			uint8(color.B),
			uint8(color.A),
		)

		graphics.renderer.fillRect(&sdlRect)
	}
}

// FillRects draw a slice of filled rectangles to the screen all the same color
func (graphics *Graphics) FillRects(rects []eff.Rect, color eff.Color) {
	var sdlRects []rect
	scale := graphics.scale
	for _, r := range rects {
		sdlRects = append(sdlRects,
			rect{
				X: int32(float64(r.X) * scale),
				Y: int32(float64(r.Y) * scale),
				W: int32(float64(r.W) * scale),
				H: int32(float64(r.H) * scale),
			},
		)
	}

	mainThread <- func() {
		graphics.renderer.setDrawColor(
			uint8(color.R),
			uint8(color.G),
			uint8(color.B),
			uint8(color.A),
		)

		graphics.renderer.fillRects(sdlRects)
	}
}

// FillColorRects draw a slice of color rectangles to the screen
func (graphics *Graphics) FillColorRects(rects []eff.Rect, colors []eff.Color) {
	if len(rects) != len(colors) {
		fmt.Println("length of rects and length of colors mismatch")
		return
	}
	scale := graphics.scale
	mainThread <- func() {
		for i := range rects {
			r := rects[i]
			c := colors[i]
			graphics.renderer.setDrawColor(
				uint8(c.R),
				uint8(c.G),
				uint8(c.B),
				uint8(c.A),
			)

			sdlRect := rect{
				X: int32(float64(r.X) * scale),
				Y: int32(float64(r.Y) * scale),
				W: int32(float64(r.W) * scale),
				H: int32(float64(r.H) * scale),
			}

			graphics.renderer.fillRect(&sdlRect)
		}
	}
}

// DrawText draws a string using a font to the screen, the point is the upper left hand corner
func (graphics *Graphics) DrawText(font eff.Font, text string, col eff.Color, point eff.Point) error {
	point.X = int(float64(point.X) * graphics.scale)
	point.Y = int(float64(point.Y) * graphics.scale)
	f := font.(*Font)
	if f.sdlFont == nil {
		return errors.New("Can't draw text no font set")
	}

	rgba := color{
		R: uint8(col.R),
		G: uint8(col.G),
		B: uint8(col.B),
		A: uint8(col.A),
	}

	mainThread <- func() {
		s, err := renderTextBlended(f, text, rgba)
		if err != nil {
			fmt.Println(err)
		}
		t, err := graphics.renderer.createTextureFromSurface(s)

		if err != nil {
			fmt.Println(err)
		}

		r1 := rect{
			X: 0,
			Y: 0,
			W: int32(s.w),
			H: int32(s.h),
		}

		r := rect{
			X: int32(point.X),
			Y: int32(point.Y),
			W: int32(s.w),
			H: int32(s.h),
		}

		freeSurface(s)

		err = graphics.renderer.renderCopy(t, &r1, &r)
		if err != nil {
			fmt.Println(err)
		}

		t.destroy()
	}

	return nil
}

// GetTextSize this uses the currently set font to determine the size of string rendered with that font, does not actually add the text to the canvas
func (graphics *Graphics) GetTextSize(font eff.Font, text string) (int, int, error) {
	f, ok := font.(*Font)
	if !ok {
		return -1, -1, errors.New("Can't get text size font not loaded")
	}

	errChan := make(chan error)
	sizeChan := make(chan point)
	mainThread <- func() {

		w, h, err := sizeText(f, text)

		if err != nil {
			errChan <- err
		}

		p := point{}
		p.X = int32(util.RoundToInt(float64(w) / graphics.scale))
		p.Y = int32(util.RoundToInt(float64(h) / graphics.scale))

		sizeChan <- p
	}

	select {
	case e := <-errChan:
		return -1, -1, e
	case p := <-sizeChan:
		return int(p.X), int(p.Y), nil
	}
}

// DrawImage draw and image to this the screen
func (graphics *Graphics) DrawImage(image eff.Image, r eff.Rect) error {
	i, ok := image.(*Image)
	if !ok {
		return errors.New("Can't draw Image, image not loaded")
	}
	src := rect{
		X: 0,
		Y: 0,
		W: int32(image.Width()),
		H: int32(image.Height()),
	}

	dest := rect{
		X: int32(float64(r.X) * graphics.scale),
		Y: int32(float64(r.Y) * graphics.scale),
		W: int32(float64(r.W) * graphics.scale),
		H: int32(float64(r.H) * graphics.scale),
	}

	mainThread <- func() {
		graphics.renderer.renderCopy(i.texture, &src, &dest)
	}

	return nil
}
