package gridder

import (
	"bytes"
	"errors"
	"image/color"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/golang/freetype/truetype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/image/font/gofont/goregular"
)

// failingWriter always fails and records that it was invoked.
type failingWriter struct{ calls int }

func (f *failingWriter) Write(p []byte) (int, error) {
	f.calls++
	return 0, errors.New("disk on fire")
}

func newTestGridder(t *testing.T, imageConfig ImageConfig) *Gridder {
	t.Helper()
	gridder, err := New(imageConfig, GridConfig{
		Rows:              3,
		Columns:           4,
		LineDashes:        5,
		LineStrokeWidth:   2,
		BorderDashes:      3,
		BorderStrokeWidth: 4,
	})
	require.Nil(t, err)
	return gridder
}

func drawTestContent(t *testing.T, g *Gridder) {
	t.Helper()
	require.Nil(t, g.PaintCell(0, 0, color.RGBA{R: 255, A: 255}))
	require.Nil(t, g.DrawCircle(1, 1, CircleConfig{Radius: 12, Color: color.RGBA{G: 255, A: 255}, Stroke: true, StrokeWidth: 3, Dashes: 4}))
	require.Nil(t, g.DrawRectangle(2, 2, RectangleConfig{Width: 18, Height: 10, Color: color.RGBA{B: 255, A: 255}, StrokeWidth: 2}))
	require.Nil(t, g.DrawPath(0, 3, 2, 0, PathConfig{StrokeWidth: 2, Color: color.RGBA{R: 255, G: 128, A: 255}}))
	require.Nil(t, g.DrawLine(1, 3, LineConfig{Length: 20, Rotate: 45, StrokeWidth: 2, Color: color.RGBA{G: 128, B: 128, A: 255}}))

	font, err := truetype.Parse(goregular.TTF)
	require.Nil(t, err)
	fontFace := truetype.NewFace(font, &truetype.Options{Size: 24})
	require.Nil(t, g.DrawString(2, 1, "Test", fontFace, StringConfig{Color: color.Black}))
}

// TestEncodePNGIdempotent verifies that exporting the same canvas any number
// of times always produces identical PNG bytes: grid and border appear
// exactly once and never accumulate.
func TestEncodePNGIdempotent(t *testing.T) {
	g := newTestGridder(t, ImageConfig{Width: 400, Height: 300})
	drawTestContent(t, g)

	var first []byte
	for i := 0; i < 5; i++ {
		buf := new(bytes.Buffer)
		require.Nil(t, g.EncodePNG(buf))
		if first == nil {
			first = buf.Bytes()
			require.NotEmpty(t, first)
		} else {
			assert.True(t, bytes.Equal(first, buf.Bytes()), "export %d differs from the first export", i+1)
		}
	}
}

// TestSavePNGIdempotent verifies byte-identical repeated file exports and
// matches EncodePNG output for the same canvas state.
func TestSavePNGIdempotent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "grid.png")
	g := newTestGridder(t, ImageConfig{Width: 400, Height: 300, Name: path})
	drawTestContent(t, g)

	require.Nil(t, g.SavePNG())
	first, err := os.ReadFile(path)
	require.Nil(t, err)

	for i := 0; i < 3; i++ {
		require.Nil(t, g.SavePNG())
		current, err := os.ReadFile(path)
		require.Nil(t, err)
		assert.True(t, bytes.Equal(first, current), "file export %d differs from the first export", i+2)
	}

	encoded := new(bytes.Buffer)
	require.Nil(t, g.EncodePNG(encoded))
	assert.True(t, bytes.Equal(first, encoded.Bytes()), "SavePNG and EncodePNG outputs diverge")
}

// TestFailedExportLeavesNoTrace verifies that a failed export neither
// swallows previously drawn content nor leaves grid/border remnants on the
// canvas: after the failure, a successful export is byte-identical to an
// export performed before the failure.
func TestFailedExportLeavesNoTrace(t *testing.T) {
	g := newTestGridder(t, ImageConfig{Width: 400, Height: 300})
	drawTestContent(t, g)

	before := new(bytes.Buffer)
	require.Nil(t, g.EncodePNG(before))

	// Unwritable target via EncodePNG ...
	failing := &failingWriter{}
	err := g.EncodePNG(failing)
	assert.NotNil(t, err)
	assert.Equal(t, 1, failing.calls)

	// ... and via SavePNG with an illegal/unwritable file name.
	badName := newTestGridder(t, ImageConfig{Width: 400, Height: 300, Name: ""})
	drawTestContent(t, badName)
	assert.NotNil(t, badName.SavePNG())

	// A directory cannot be opened as a regular file for writing either.
	dirGridder := newTestGridder(t, ImageConfig{Width: 400, Height: 300, Name: t.TempDir()})
	drawTestContent(t, dirGridder)
	assert.NotNil(t, dirGridder.SavePNG())

	after := new(bytes.Buffer)
	require.Nil(t, g.EncodePNG(after))
	assert.True(t, bytes.Equal(before.Bytes(), after.Bytes()),
		"canvas changed despite the failed export")

	// Content drawn after a failure is preserved on the next export.
	require.Nil(t, g.DrawCircle(0, 3, CircleConfig{Radius: 8, Color: color.Black}))
	retry := new(bytes.Buffer)
	require.Nil(t, g.EncodePNG(retry))
	assert.NotEqual(t, before.Bytes(), retry.Bytes(),
		"shape added after a failed export must appear in subsequent exports")

	// The gridder whose SavePNG failed must still render exactly like a
	// fresh canvas carrying only the caller-drawn content (no grid/border
	// remnants from the failed attempt).
	reference := newTestGridder(t, ImageConfig{Width: 400, Height: 300})
	drawTestContent(t, reference)
	expected := new(bytes.Buffer)
	require.Nil(t, reference.EncodePNG(expected))

	actual := new(bytes.Buffer)
	require.Nil(t, badName.EncodePNG(actual))
	assert.True(t, bytes.Equal(expected.Bytes(), actual.Bytes()),
		"failed SavePNG left visible artifacts on the canvas")
}

// TestExportSnapshotIsolation verifies that shapes added while an export is
// in progress (after its snapshot) are absent from that export but present
// in every later export.
func TestExportSnapshotIsolation(t *testing.T) {
	g := newTestGridder(t, ImageConfig{Width: 400, Height: 300})
	drawTestContent(t, g)

	buf := new(bytes.Buffer)
	block := make(chan struct{})
	release := make(chan struct{})
	writer := &blockingWriter{target: buf, block: block, release: release}

	done := make(chan struct{})
	go func() {
		assert.Nil(t, g.EncodePNG(writer))
		close(done)
	}()

	<-block // snapshot and grid/border rendering are done; encoding is blocked

	lateCircle := CircleConfig{Radius: 15, Color: color.RGBA{R: 200, G: 10, B: 90, A: 255}, StrokeWidth: 5}
	require.Nil(t, g.DrawCircle(0, 0, lateCircle))

	close(release)
	<-done

	// The in-flight export must equal an export of a canvas that never
	// received the late shape.
	reference := newTestGridder(t, ImageConfig{Width: 400, Height: 300})
	drawTestContent(t, reference)
	expected := new(bytes.Buffer)
	require.Nil(t, reference.EncodePNG(expected))
	assert.True(t, bytes.Equal(expected.Bytes(), buf.Bytes()),
		"in-flight export saw content added after its snapshot")

	// A subsequent export must contain the late shape.
	refWithLate := newTestGridder(t, ImageConfig{Width: 400, Height: 300})
	drawTestContent(t, refWithLate)
	require.Nil(t, refWithLate.DrawCircle(0, 0, lateCircle))
	expectedWithLate := new(bytes.Buffer)
	require.Nil(t, refWithLate.EncodePNG(expectedWithLate))

	after := new(bytes.Buffer)
	require.Nil(t, g.EncodePNG(after))
	assert.True(t, bytes.Equal(expectedWithLate.Bytes(), after.Bytes()),
		"shape added during an export is missing from the next export")
}

type blockingWriter struct {
	target  *bytes.Buffer
	block   chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingWriter) Write(p []byte) (int, error) {
	b.once.Do(func() { close(b.block); <-b.release })
	return b.target.Write(p)
}

// TestExportDoesNotLeakGraphicsState verifies the transform, dash pattern,
// line width and color used while painting grid/border never leak into
// subsequent caller drawing operations, even after many exports.
func TestExportDoesNotLeakGraphicsState(t *testing.T) {
	g := newTestGridder(t, ImageConfig{Width: 400, Height: 300})

	circle := CircleConfig{Radius: 11, Color: color.RGBA{R: 7, G: 77, B: 199, A: 255}, Stroke: true, StrokeWidth: 6, Dashes: 9}
	require.Nil(t, g.DrawCircle(1, 1, circle))

	reference := new(bytes.Buffer)
	require.Nil(t, g.EncodePNG(reference))

	for i := 0; i < 10; i++ {
		buf := new(bytes.Buffer)
		require.Nil(t, g.EncodePNG(buf))
		assert.True(t, bytes.Equal(reference.Bytes(), buf.Bytes()), "export %d changed the canvas state", i+1)
	}

	// A shape drawn after exports must use the caller's own settings:
	// compare against a fresh gridder that never exported.
	fresh := newTestGridder(t, ImageConfig{Width: 400, Height: 300})
	require.Nil(t, fresh.DrawCircle(1, 1, circle))
	require.Nil(t, fresh.DrawCircle(2, 2, circle))
	expected := new(bytes.Buffer)
	require.Nil(t, fresh.EncodePNG(expected))

	require.Nil(t, g.DrawCircle(2, 2, circle))
	actual := new(bytes.Buffer)
	require.Nil(t, g.EncodePNG(actual))
	assert.True(t, bytes.Equal(expected.Bytes(), actual.Bytes()),
		"post-export drawing did not use the caller's color and line width")
}

// TestConcurrentExportsAndDraws exercises SavePNG/EncodePNG running in
// parallel with a drawing operation and with each other. The race detector
// guards against data races; every successful EncodePNG output must equal
// one of the two valid snapshot states (before or after the single
// concurrent shape), i.e. no export ever observes a half-rendered grid.
func TestConcurrentExportsAndDraws(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "concurrent.png")
	g := newTestGridder(t, ImageConfig{Width: 400, Height: 300, Name: path})
	drawTestContent(t, g)

	base := newTestGridder(t, ImageConfig{Width: 400, Height: 300})
	drawTestContent(t, base)
	basePNG := new(bytes.Buffer)
	require.Nil(t, base.EncodePNG(basePNG))

	lateCircle := CircleConfig{Radius: 14, Color: color.RGBA{R: 99, G: 22, B: 200, A: 255}, StrokeWidth: 4}
	withCircle := newTestGridder(t, ImageConfig{Width: 400, Height: 300})
	drawTestContent(t, withCircle)
	require.Nil(t, withCircle.DrawCircle(0, 0, lateCircle))
	withCirclePNG := new(bytes.Buffer)
	require.Nil(t, withCircle.EncodePNG(withCirclePNG))

	const workers = 16
	ready := make(chan struct{})

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-ready
			for j := 0; j < 25; j++ {
				buf := new(bytes.Buffer)
				assert.Nil(t, g.EncodePNG(buf))
				png := buf.Bytes()
				assert.True(t, bytes.Equal(basePNG.Bytes(), png) || bytes.Equal(withCirclePNG.Bytes(), png),
					"export observed a partially rendered grid")
				// SavePNG shares the same snapshot path; exercising it
				// concurrently keeps the race detector honest. File bytes
				// are only checked after all writers have finished, since
				// concurrent writes to one path are the caller's concern.
				if i%4 == 0 && j%5 == 0 {
					assert.Nil(t, g.SavePNG())
				}
			}
		}(i)
	}

	close(ready)
	// One single mutation while exports are in flight: exactly two valid
	// snapshot states exist for the assertions above.
	require.Nil(t, g.DrawCircle(0, 0, lateCircle))

	wg.Wait()

	// After the mutation is visible, exports must always match the
	// post-draw state, including the on-disk file.
	final := new(bytes.Buffer)
	require.Nil(t, g.EncodePNG(final))
	assert.True(t, bytes.Equal(withCirclePNG.Bytes(), final.Bytes()))

	require.Nil(t, g.SavePNG())
	onDisk, err := os.ReadFile(path)
	require.Nil(t, err)
	assert.True(t, bytes.Equal(withCirclePNG.Bytes(), onDisk))
}
