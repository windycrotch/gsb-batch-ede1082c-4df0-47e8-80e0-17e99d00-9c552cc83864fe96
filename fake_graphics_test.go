package eff

import (
	"errors"
	"sync"
)

// fakeTexture is a renderer-agnostic texture used to exercise the real draw
// traversal without an SDL backend. It records its dimensions and whether it
// was destroyed.
type fakeTexture struct {
	id        int
	w, h      int
	destroyed bool
}

func (t *fakeTexture) Destroy() {
	t.destroyed = true
}

// drawEvent records one render target selection made through the fake backend.
type drawEvent struct {
	shape  *Shape
	scale  float64
	width  int
	height int
	reused bool
}

// fakeGraphics implements Graphics against a real TextureCache, mirroring how
// the SDL backend drives it. It records every Begin/End and the scale in use so
// tests can assert frame-level invariants.
type fakeGraphics struct {
	mu sync.Mutex

	cache *TextureCache
	scale float64

	// createErr, when non-nil, makes texture creation fail for shapes whose id
	// (rectangle X) matches failID.
	failID    int
	failOnID  bool
	zeroFail  bool
	nextTexID int
	textures  map[Drawable]*fakeTexture

	events []drawEvent
	// ended counts completed End calls and composites records each composite.
	composites []compositeRecord
}

type compositeRecord struct {
	shape *Shape
	scale float64
}

func newFakeGraphics(scale float64) *fakeGraphics {
	return &fakeGraphics{
		cache:    NewTextureCache(),
		scale:    scale,
		textures: make(map[Drawable]*fakeTexture),
	}
}

func (g *fakeGraphics) BeginFrame(scale float64) {
	g.scale = scale
	g.cache.BeginFrame(scale)
}

func (g *fakeGraphics) EndFrame() {
	g.cache.EndFrame()
}

func (g *fakeGraphics) PruneTextures(root Drawable) {
	g.cache.Prune(root)
}

func (g *fakeGraphics) ReleaseTexture(d Drawable) {
	// Mark the fake texture destroyed before the cache drops its reference, so
	// cleanup remains observable to tests.
	if ft := g.textures[d]; ft != nil {
		ft.destroyed = true
	}
	g.cache.Release(d)
	delete(g.textures, d)
}

func (g *fakeGraphics) Begin(shape *Shape) error {
	entry, reused, err := g.cache.Prepare(shape, g.scale, func(w, h int) (Texture, error) {
		if g.failOnID && shape.Rect().X == g.failID {
			return nil, errors.New("simulated texture creation failure")
		}
		g.nextTexID++
		ft := &fakeTexture{id: g.nextTexID, w: w, h: h}
		// Mirror the cache replacing an old texture so destroy bookkeeping is
		// observable through the fake's own map.
		if old := g.textures[shape]; old != nil {
			old.destroyed = true
		}
		g.textures[shape] = ft
		return ft, nil
	})
	if err != nil {
		return err
	}

	g.mu.Lock()
	g.events = append(g.events, drawEvent{
		shape:  shape,
		scale:  g.scale,
		width:  entry.Width,
		height: entry.Height,
		reused: reused,
	})
	g.mu.Unlock()
	return nil
}

func (g *fakeGraphics) End(shape *Shape) error {
	finished, _, _ := g.cache.Finish()
	if finished == nil {
		return errors.New("End without Begin")
	}
	g.mu.Lock()
	g.composites = append(g.composites, compositeRecord{shape: shape, scale: g.scale})
	g.mu.Unlock()
	return nil
}

func (g *fakeGraphics) textureCount() int { return g.cache.Len() }

// The remaining Graphics methods are no-ops for traversal tests.
func (g *fakeGraphics) DrawPoints([]Point, Color)                  {}
func (g *fakeGraphics) DrawPoint(Point, Color)                     {}
func (g *fakeGraphics) DrawColorPoints([]Point, []Color)           {}
func (g *fakeGraphics) DrawLine(Point, Point, Color)               {}
func (g *fakeGraphics) DrawLines([]Point, Color)                   {}
func (g *fakeGraphics) StrokeRect(Rect, Color)                     {}
func (g *fakeGraphics) StrokeRects([]Rect, Color)                  {}
func (g *fakeGraphics) StrokeColorRects([]Rect, []Color)           {}
func (g *fakeGraphics) FillRect(Rect, Color)                       {}
func (g *fakeGraphics) FillRects([]Rect, Color)                    {}
func (g *fakeGraphics) FillColorRects([]Rect, []Color)             {}
func (g *fakeGraphics) DrawText(Font, string, Color, Point) error  { return nil }
func (g *fakeGraphics) GetTextSize(Font, string) (int, int, error) { return 0, 0, nil }
func (g *fakeGraphics) DrawImage(Image, Rect) error                { return nil }
