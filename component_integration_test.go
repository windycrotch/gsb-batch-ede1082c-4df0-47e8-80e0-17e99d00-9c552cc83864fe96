package eff_test

import (
	"testing"
	"time"

	"github.com/forestgiant/eff"
	"github.com/forestgiant/eff/component/grid"
)

// embeddedShape is a user type embedding eff.Shape, the same pattern used by
// the grid/scroll/button components.
type embeddedShape struct {
	eff.Shape
}

// recordingGraphics is a minimal Graphics that counts Begin/End balance.
type recordingGraphics struct {
	begins int
	ends   int
	scale  float64
}

func (g *recordingGraphics) BeginFrame(s float64)        { g.scale = s }
func (g *recordingGraphics) EndFrame()                   {}
func (g *recordingGraphics) ReleaseTexture(eff.Drawable) {}
func (g *recordingGraphics) Begin(s *eff.Shape) error {
	g.begins++
	return nil
}
func (g *recordingGraphics) End(s *eff.Shape) error {
	g.ends++
	return nil
}
func (g *recordingGraphics) DrawPoints([]eff.Point, eff.Color)        {}
func (g *recordingGraphics) DrawPoint(eff.Point, eff.Color)           {}
func (g *recordingGraphics) DrawColorPoints([]eff.Point, []eff.Color) {}
func (g *recordingGraphics) DrawLine(eff.Point, eff.Point, eff.Color) {}
func (g *recordingGraphics) DrawLines([]eff.Point, eff.Color)         {}
func (g *recordingGraphics) StrokeRect(eff.Rect, eff.Color)           {}
func (g *recordingGraphics) StrokeRects([]eff.Rect, eff.Color)        {}
func (g *recordingGraphics) StrokeColorRects([]eff.Rect, []eff.Color) {}
func (g *recordingGraphics) FillRect(eff.Rect, eff.Color)             {}
func (g *recordingGraphics) FillRects([]eff.Rect, eff.Color)          {}
func (g *recordingGraphics) FillColorRects([]eff.Rect, []eff.Color)   {}
func (g *recordingGraphics) DrawText(eff.Font, string, eff.Color, eff.Point) error {
	return nil
}
func (g *recordingGraphics) GetTextSize(eff.Font, string) (int, int, error) { return 0, 0, nil }
func (g *recordingGraphics) DrawImage(eff.Image, eff.Rect) error            { return nil }

// Traversing a tree whose intermediate nodes are embedded-Shape types must not
// deadlock (the frame read lock is taken once) and must keep Begin/End balanced.
func TestFrame_EmbeddedShapeTraversalNoDeadlock(t *testing.T) {
	g := &recordingGraphics{scale: 1.0}

	root := &embeddedShape{}
	root.SetRect(eff.Rect{W: 100, H: 100})
	root.SetGraphics(g)

	mid := &embeddedShape{}
	mid.SetRect(eff.Rect{W: 50, H: 50})
	if err := root.AddChild(mid); err != nil {
		t.Fatal(err)
	}

	leaf := &eff.Shape{}
	leaf.SetRect(eff.Rect{W: 10, H: 10})
	if err := mid.AddChild(leaf); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		g.BeginFrame(1.0)
		root.Draw(nil)
		g.EndFrame()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("traversal of embedded-Shape tree deadlocked")
	}

	if g.begins != 3 || g.ends != 3 {
		t.Fatalf("expected 3 balanced Begin/End pairs, got %d begins and %d ends", g.begins, g.ends)
	}
}

// The real grid component (which embeds Shape and overrides AddChild) must
// traverse and redraw nested children under the frame lock without deadlock.
func TestFrame_GridComponentTraversal(t *testing.T) {
	g := &recordingGraphics{scale: 1.0}

	root := &eff.Shape{}
	root.SetRect(eff.Rect{W: 200, H: 200})
	root.SetGraphics(g)

	grd := grid.NewGrid(2, 2, 5, 0)
	grd.SetRect(eff.Rect{W: 100, H: 100})
	if err := root.AddChild(grd); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		cell := &eff.Shape{}
		if err := grd.AddChild(cell); err != nil {
			t.Fatal(err)
		}
	}

	done := make(chan struct{})
	go func() {
		g.BeginFrame(1.0)
		root.Draw(nil)
		g.EndFrame()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("grid traversal deadlocked")
	}

	// root + grid + 4 cells = 6 Begin/End pairs, all balanced.
	if g.begins != 6 || g.ends != 6 {
		t.Fatalf("expected 6 balanced pairs, got %d begins %d ends", g.begins, g.ends)
	}
}
