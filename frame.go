package glhf

import (
	"runtime"

	"github.com/faiface/mainthread"
	"github.com/go-gl/gl/v3.3-core/gl"
)

// Frame is a fixed resolution texture that you can draw on.
type Frame struct {
	fb  binder // framebuffer bound via gl.BindFramebuffer(gl.FRAMEBUFFER, ...)
	tex *Texture
}

// NewFrame creates a new fully transparent Frame with given dimensions in pixels.
func NewFrame(width, height int, smooth bool) *Frame {
	f := &Frame{
		fb: binder{
			target: TargetFramebuffer,
		},
		tex: NewTexture(width, height, smooth, make([]uint8, width*height*4)),
	}

	gl.GenFramebuffers(1, &f.fb.obj)

	f.fb.bind()
	gl.FramebufferTexture2D(gl.FRAMEBUFFER, gl.COLOR_ATTACHMENT0, gl.TEXTURE_2D, f.tex.tex.obj, 0)
	f.fb.restore()

	runtime.SetFinalizer(f, (*Frame).delete)

	return f
}

func (f *Frame) delete() {
	mainthread.CallNonBlock(func() {
		// Detach the framebuffer from the binding state machine before deleting
		// its name: any saved reference to the dying framebuffer in another
		// binder's stack is rewritten to the unbound state and a currently
		// bound framebuffer is unbound, so no later End can restore a deleted
		// framebuffer. (Blit uses local binders that need no cleanup here.)
		f.fb.prepareDelete()
		gl.DeleteFramebuffers(1, &f.fb.obj)
	})
}

// ID returns the OpenGL framebuffer ID of this Frame.
func (f *Frame) ID() uint32 {
	return f.fb.obj
}

// Begin binds the Frame. All draw operations will target this Frame until End is called.
//
// Begins nest strictly LIFO: the binding present before each Begin is restored
// by the matching End.
func (f *Frame) Begin() {
	f.fb.bind()
}

// End unbinds the Frame. All draw operations will go to whatever was bound before this Frame.
// Calling End without a matching Begin (or after a Reset) is a safe no-op.
func (f *Frame) End() {
	f.fb.restore()
}

// Reset pops every Begin layer still open on this Frame and restores the
// framebuffer binding that was in place before the outermost Begin.
//
// It is the uniform recovery action for failure paths (panic or early return
// between Begin and End): one deferred Reset leaves the framebuffer state
// exactly as it was before the Frame was entered. Calling it on a Frame that
// was never Begun (or whose layers were already ended) is a safe no-op.
func (f *Frame) Reset() {
	f.fb.reset()
}

// Blit copies rectangle (sx0, sy0, sx1, sy1) in this Frame onto rectangle (dx0, dy0, dx1, dy1) in
// dst Frame.
//
// If the dst Frame is nil, the destination will be the framebuffer 0, which is the screen.
//
// If the sizes of the rectangles don't match, the source will be stretched to fit the destination
// rectangle. The stretch will be either smooth or pixely according to the source Frame's
// smoothness.
func (f *Frame) Blit(dst *Frame, sx0, sy0, sx1, sy1, dx0, dy0, dx1, dy1 int) {
	// Use throwaway binders for the read/draw bind points: each local binder
	// carries the source/destination framebuffer names for this one call and is
	// gone afterwards, so Blit never mutates the Frame's own binder state and
	// the Frame's finalizer only has to clean up its own framebuffer.
	read := binder{target: TargetReadFramebuffer, obj: f.fb.obj}
	drawName := uint32(0)
	if dst != nil {
		drawName = dst.fb.obj
	}
	draw := binder{target: TargetDrawFramebuffer, obj: drawName}

	read.bind()
	draw.bind()

	filter := gl.NEAREST
	if f.tex.smooth {
		filter = gl.LINEAR
	}

	gl.BlitFramebuffer(
		int32(sx0), int32(sy0), int32(sx1), int32(sy1),
		int32(dx0), int32(dy0), int32(dx1), int32(dy1),
		gl.COLOR_BUFFER_BIT, uint32(filter),
	)

	draw.restore()
	read.restore()
}

// Texture returns the Frame's underlying Texture that the Frame draws on.
func (f *Frame) Texture() *Texture {
	return f.tex
}
