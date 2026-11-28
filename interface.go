package glhf

// BeginEnder is an interface for manipulating OpenGL state.
//
// OpenGL is a state machine. Every object can 'enter' it's state and 'leave' it's state. For
// example, you can bind a buffer and unbind a buffer, bind a texture and unbind it, use shader
// and unuse it, and so on.
type BeginEnder interface {
	Begin()
	End()
}

// Resetter is implemented by every object with Begin/End state.
//
// Reset is the uniform recovery action for failure paths. If code panics or
// returns early between Begin and End, a single Reset pops every Begin layer
// still open on the object and restores the binding that was present before
// the outermost Begin. Calling Reset on an object that was never Begun (or
// whose layers were already ended) is a safe no-op.
//
// Shader, Texture, Frame and VertexSlice all implement Resetter.
type Resetter interface {
	Reset()
}
