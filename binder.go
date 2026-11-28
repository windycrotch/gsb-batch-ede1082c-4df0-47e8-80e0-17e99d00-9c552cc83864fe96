package glhf

// binder implements the strictly-LIFO Begin/End state machine for one OpenGL
// object name at one state location (a BindTarget).
//
// Each Begin pushes the name that was bound at the target right before the
// Begin onto prev and binds the object. Each End pops the most recent entry
// and rebinds the name saved there. Nested Begins of the same object and
// Begins interleaved with other objects therefore all unwind layer by layer in
// reverse order.
//
// The state is kept in plain Go data and all OpenGL access goes through the
// swappable BindBackend, which allows the whole machine to be exercised in
// tests with a fake backend and no graphics context.
type binder struct {
	// target identifies the OpenGL state location managed by this binder.
	target BindTarget
	// obj is the OpenGL name of the object managed by this binder.
	obj uint32

	// prev holds one entry per currently open Begin layer, i.e. the name that
	// was bound at target immediately before that layer's Begin. The bottom of
	// the stack is prev[0]; the most recent layer is prev[len(prev)-1].
	prev []uint32

	// registered reports whether the binder is present in the global
	// bindersByTarget registry. A binder is registered exactly while it has at
	// least one open Begin layer, so the registry only ever references binders
	// whose stack can still be repaired on another object's deletion.
	registered bool
}

// bindersByTarget records every binder with an open Begin layer at its state
// location. Object deletion consults this registry to rewrite or drop
// references to the deleted name in every other binder's stack, so that no
// later End can rebind a deleted object.
//
// All access happens on the main thread (the same thread that runs every
// OpenGL call and every finalizer deletion), so no locking is needed.
var bindersByTarget = map[BindTarget]map[*binder]struct{}{}

// register adds the binder to the global registry when its first Begin layer
// opens. Calling it on an already registered binder is a no-op.
func (b *binder) register() {
	if b.registered {
		return
	}
	group := bindersByTarget[b.target]
	if group == nil {
		group = map[*binder]struct{}{}
		bindersByTarget[b.target] = group
	}
	group[b] = struct{}{}
	b.registered = true
}

// unregister removes the binder from the global registry. It is safe to call
// on an unregistered binder. A binder leaves the registry when its last open
// layer closes (and again on deletion), which keeps the registry free of
// binders with empty stacks.
func (b *binder) unregister() {
	if !b.registered {
		return
	}
	if group := bindersByTarget[b.target]; group != nil {
		delete(group, b)
		if len(group) == 0 {
			delete(bindersByTarget, b.target)
		}
	}
	b.registered = false
}

// bind pushes one Begin layer: it remembers the name currently bound at the
// target and binds the managed object.
//
// When the managed object is already the current binding, no backend call is
// issued; the previous name is still recorded so that the matching End restores
// state layer by layer.
//
// The returned binder keeps the chaining convention used by the original
// implementation (e.g. "defer b.bind().restore()").
func (b *binder) bind() *binder {
	if len(b.prev) == 0 {
		b.register()
	}

	prev := activeBackend.CurrentBinding(b.target)
	b.prev = append(b.prev, prev)

	if prev != b.obj {
		activeBackend.Bind(b.target, b.obj)
	}
	return b
}

// restore pops one End layer and rebinds the name saved by the matching Begin.
//
// It is a safe no-op when no Begin layer is open, which makes calling End on an
// object that was never Begun (or whose layers were already restored) harmless
// instead of panicking.
//
// Entries referring to an object deleted while the layer was open have already
// been rewritten to 0 by prepareDelete, so restore never rebinds a deleted
// name.
func (b *binder) restore() *binder {
	if len(b.prev) == 0 {
		return b
	}

	last := len(b.prev) - 1
	prev := b.prev[last]
	b.prev = b.prev[:last]

	if len(b.prev) == 0 {
		// The last layer closed. Leave the registry before the restore call so
		// a later deletion on the same thread cannot observe a registered
		// binder with an empty stack.
		b.unregister()
	}

	if current := activeBackend.CurrentBinding(b.target); current != prev {
		activeBackend.Bind(b.target, prev)
	}
	return b
}

// depth returns the number of currently open Begin layers. It is used by the
// state-machine tests.
func (b *binder) depth() int {
	return len(b.prev)
}

// reset pops every open Begin layer in LIFO order and restores the binding
// that was in place before the first open Begin.
//
// It is the single uniform recovery action intended for panic/early-return
// paths: callers can defer it right after Begin and it leaves the target at
// exactly the binding seen before the outermost Begin, regardless of how many
// layers were pushed or where execution failed. Calling it on an object with no
// open layers (including one that was never Begun) is a safe no-op.
func (b *binder) reset() {
	if len(b.prev) == 0 {
		return
	}

	// The bottom entry is the binding present before the outermost Begin.
	// Dropping every layer at once and binding that value produces exactly the
	// same final state as popping the layers one by one in reverse order.
	original := b.prev[0]
	b.prev = b.prev[:0]
	b.unregister()

	if current := activeBackend.CurrentBinding(b.target); current != original {
		activeBackend.Bind(b.target, original)
	}
}

// prepareDelete detaches a dying object from the binding state machine before
// its OpenGL name is deleted. It runs on the main thread inside the object's
// finalizer, before the actual GL delete call.
//
// It guarantees three things:
//
//   - No still-live binder at the same target keeps the dying name in its
//     stack. Every saved occurrence is rewritten to 0 (the unbound state),
//     which is exactly what OpenGL itself leaves behind when a bound object is
//     deleted. Later End calls therefore restore to 0 instead of a deleted
//     name.
//   - If the dying object is the current binding at its target, the target is
//     unbound to mirror OpenGL's automatic unbinding on deletion.
//   - The dying binder's own open layers are discarded and it leaves the
//     registry, so it can never be touched again through the registry.
//
// The visible binding after interleaved Begins, deletions and Ends is
// consequently the same as if the deleted object had never been rebound: every
// layer that would have restored it restores the unbound state instead.
func (b *binder) prepareDelete() {
	if group := bindersByTarget[b.target]; group != nil {
		for other := range group {
			if other == b {
				continue
			}
			for i := range other.prev {
				if other.prev[i] == b.obj {
					other.prev[i] = 0
				}
			}
		}
	}

	// Discard our own open layers; no End will (or may) run after deletion.
	b.prev = b.prev[:0]
	b.unregister()

	if activeBackend.CurrentBinding(b.target) == b.obj {
		activeBackend.Bind(b.target, 0)
	}
}
