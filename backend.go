package glhf

import "github.com/go-gl/gl/v3.3-core/gl"

// BindTarget identifies one bindable OpenGL state location (e.g. the currently
// bound 2D texture or the current program). A target fully describes how a
// name is bound and how the currently bound name is queried, so that the
// binding state machine does not have to issue any OpenGL calls itself.
type BindTarget uint32

// All bindable OpenGL state locations used by GLHF.
//
// Most targets use the numeric value of the OpenGL enum that queries the
// location. TargetFramebuffer and TargetDrawFramebuffer are an exception: the
// corresponding GL enums (gl.FRAMEBUFFER_BINDING and
// gl.DRAW_FRAMEBUFFER_BINDING) are aliases with the same numeric value, so the
// two targets get distinct logical IDs and the GL backend maps them to the
// proper binding calls.
const (
	// TargetCurrentProgram is the current program object (gl.CURRENT_PROGRAM).
	TargetCurrentProgram BindTarget = BindTarget(gl.CURRENT_PROGRAM)
	// TargetTexture2D is the currently bound 2D texture (gl.TEXTURE_BINDING_2D).
	TargetTexture2D BindTarget = BindTarget(gl.TEXTURE_BINDING_2D)
	// TargetVertexArray is the currently bound vertex array object
	// (gl.VERTEX_ARRAY_BINDING).
	TargetVertexArray BindTarget = BindTarget(gl.VERTEX_ARRAY_BINDING)
	// TargetArrayBuffer is the currently bound array buffer object
	// (gl.ARRAY_BUFFER_BINDING).
	TargetArrayBuffer BindTarget = BindTarget(gl.ARRAY_BUFFER_BINDING)
	// TargetFramebuffer is the framebuffer bound to both the read and draw
	// bind points via gl.BindFramebuffer(gl.FRAMEBUFFER, ...).
	TargetFramebuffer BindTarget = 1<<24 + iota
	// TargetReadFramebuffer is the framebuffer bound to the read bind point
	// (gl.READ_FRAMEBUFFER_BINDING).
	TargetReadFramebuffer
	// TargetDrawFramebuffer is the framebuffer bound to the draw bind point
	// (gl.DRAW_FRAMEBUFFER_BINDING).
	TargetDrawFramebuffer
)

// BindBackend is the swappable binding-state backend used by the Begin/End
// state machine.
//
// The production backend (glBindBackend) forwards every call to OpenGL. Tests
// can install a fake backend that records the binding state in ordinary Go
// maps, which makes the whole state machine verifiable without a graphics
// context.
//
// All methods are only ever called from the main thread, where every OpenGL
// call of this package happens. Implementations therefore need not be
// thread-safe.
type BindBackend interface {
	// CurrentBinding returns the name currently bound at the given state
	// location, or 0 when nothing is bound there.
	CurrentBinding(target BindTarget) uint32
	// Bind makes name the object bound at the given state location. A name of
	// 0 unbinds whatever is currently bound there.
	Bind(target BindTarget, name uint32)
}

// glBindBackend is the production BindBackend backed by real OpenGL calls.
//
// Each branch corresponds one-to-one to the bindFunc closure that used to be
// constructed at every binder creation site, and the binding queries use the
// same GetIntegerv enum locations as the original implementation.
type glBindBackend struct{}

// queryEnum maps a logical BindTarget to the OpenGL enum used to query the
// name currently bound at that location.
func queryEnum(target BindTarget) (uint32, bool) {
	switch target {
	case TargetCurrentProgram:
		return gl.CURRENT_PROGRAM, true
	case TargetTexture2D:
		return gl.TEXTURE_BINDING_2D, true
	case TargetVertexArray:
		return gl.VERTEX_ARRAY_BINDING, true
	case TargetArrayBuffer:
		return gl.ARRAY_BUFFER_BINDING, true
	case TargetFramebuffer:
		return gl.FRAMEBUFFER_BINDING, true
	case TargetReadFramebuffer:
		return gl.READ_FRAMEBUFFER_BINDING, true
	case TargetDrawFramebuffer:
		return gl.DRAW_FRAMEBUFFER_BINDING, true
	default:
		return 0, false
	}
}

func (glBindBackend) CurrentBinding(target BindTarget) uint32 {
	enum, ok := queryEnum(target)
	if !ok {
		panic("glhf: unknown bind target")
	}
	var current int32
	gl.GetIntegerv(enum, &current)
	return uint32(current)
}

func (glBindBackend) Bind(target BindTarget, name uint32) {
	switch target {
	case TargetCurrentProgram:
		gl.UseProgram(name)
	case TargetTexture2D:
		gl.BindTexture(gl.TEXTURE_2D, name)
	case TargetVertexArray:
		gl.BindVertexArray(name)
	case TargetArrayBuffer:
		gl.BindBuffer(gl.ARRAY_BUFFER, name)
	case TargetFramebuffer:
		gl.BindFramebuffer(gl.FRAMEBUFFER, name)
	case TargetReadFramebuffer:
		gl.BindFramebuffer(gl.READ_FRAMEBUFFER, name)
	case TargetDrawFramebuffer:
		gl.BindFramebuffer(gl.DRAW_FRAMEBUFFER, name)
	default:
		panic("glhf: unknown bind target")
	}
}

// activeBackend is the backend used by every binder. It is a variable instead
// of a constant so that tests can swap in a fake backend; production code
// always uses the OpenGL backend.
var (
	activeBackend BindBackend = glBindBackend{}

	// Compile-time guarantee that the production backend satisfies the
	// swappable backend interface.
	_ BindBackend = glBindBackend{}
)

// SetBindBackend replaces the binding backend used by the Begin/End state
// machine and returns the backend that was active before the call, so that
// callers (notably tests) can restore it later.
//
// Passing nil restores the default OpenGL backend. This function is intended
// for testing the state machine without a graphics context; regular programs
// never need to call it.
func SetBindBackend(backend BindBackend) (previous BindBackend) {
	previous = activeBackend
	if backend == nil {
		activeBackend = glBindBackend{}
	} else {
		activeBackend = backend
	}
	return previous
}
