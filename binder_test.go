package glhf

import (
	"reflect"
	"testing"
)

// TestBindRestoreLIFO covers the basic contract: a Begin binds the object and
// the matching End restores whatever was bound before, with no redundant
// backend calls when the visible binding already matches.
func TestBindRestoreLIFO(t *testing.T) {
	fake := withFakeBackend(t)
	const target = TargetTexture2D

	fake.Bind(target, 7) // pre-existing binding
	b := newTestBinder(target, 42)

	b.bind()
	if got := fake.CurrentBinding(target); got != 42 {
		t.Fatalf("after Begin: current = %d, want 42", got)
	}

	b.restore()
	if got := fake.CurrentBinding(target); got != 7 {
		t.Fatalf("after End: current = %d, want 7", got)
	}
	if got := b.depth(); got != 0 {
		t.Fatalf("after End: depth = %d, want 0", got)
	}

	wantCalls := []uint32{7, 42, 7}
	if got := fake.callNames(target); !reflect.DeepEqual(got, wantCalls) {
		t.Fatalf("bind call sequence = %v, want %v", got, wantCalls)
	}
}

// TestNestedLIFO verifies strict LIFO across multiple distinct objects at the
// same target: every End returns to the binding saved by its matching Begin.
func TestNestedLIFO(t *testing.T) {
	fake := withFakeBackend(t)
	const target = TargetCurrentProgram

	fake.Bind(target, 1)
	outer := newTestBinder(target, 10)
	inner := newTestBinder(target, 20)

	outer.bind() // saves 1, binds 10
	inner.bind() // saves 10, binds 20

	if got := fake.CurrentBinding(target); got != 20 {
		t.Fatalf("nested current = %d, want 20", got)
	}

	inner.restore() // restores 10
	if got := fake.CurrentBinding(target); got != 10 {
		t.Fatalf("after inner End: current = %d, want 10", got)
	}

	outer.restore() // restores 1
	if got := fake.CurrentBinding(target); got != 1 {
		t.Fatalf("after outer End: current = %d, want 1", got)
	}
}

// TestReentrantSameObject verifies that Begin-ing the same object repeatedly
// and End-ing it the same number of times unwinds layer by layer, even when
// the object never changes the visible binding after the first Begin.
func TestReentrantSameObject(t *testing.T) {
	fake := withFakeBackend(t)
	const target = TargetVertexArray

	fake.Bind(target, 3)
	b := newTestBinder(target, 99)

	for i := 0; i < 3; i++ {
		b.bind()
	}
	if got := b.depth(); got != 3 {
		t.Fatalf("depth after 3 Begins = %d, want 3", got)
	}
	// Only the first Begin needed a backend bind call.
	if got := fake.callNames(target); !reflect.DeepEqual(got, []uint32{3, 99}) {
		t.Fatalf("call sequence after nested Begins = %v, want [3 99]", got)
	}

	b.restore() // saved 99, visible 99 -> no call, depth 2
	b.restore() // saved 99, visible 99 -> no call, depth 1
	if got := fake.CurrentBinding(target); got != 99 {
		t.Fatalf("current after two Ends = %d, want 99", got)
	}

	b.restore() // bottom layer saved 3 -> restore 3
	if got := fake.CurrentBinding(target); got != 3 {
		t.Fatalf("current after final End = %d, want 3", got)
	}
	if got := b.depth(); got != 0 {
		t.Fatalf("depth = %d, want 0", got)
	}
	if got := fake.callNames(target); !reflect.DeepEqual(got, []uint32{3, 99, 3}) {
		t.Fatalf("final call sequence = %v, want [3 99 3]", got)
	}
}

// TestRestoreWithoutBegin requires End on an object that was never Begun (and
// extra Ends) to be a safe no-op instead of panicking on an empty stack.
func TestRestoreWithoutBegin(t *testing.T) {
	fake := withFakeBackend(t)
	const target = TargetArrayBuffer
	fake.Bind(target, 5)

	b := newTestBinder(target, 50)

	b.restore() // never Begun
	b.restore() // still nothing to restore
	b.reset()

	if got := fake.CurrentBinding(target); got != 5 {
		t.Fatalf("current = %d, want unchanged 5", got)
	}
	if len(fake.callNames(target)) != 1 {
		t.Fatalf("spurious backend calls = %v, want only the initial bind", fake.callNames(target))
	}
}

// TestResetPopsAllLayers checks the uniform recovery action on an object with
// several open layers, including a layer opened while another object was
// active: a single Reset returns to the binding seen before the outermost
// Begin.
func TestResetPopsAllLayers(t *testing.T) {
	fake := withFakeBackend(t)
	const target = TargetFramebuffer

	fake.Bind(target, 0)
	a := newTestBinder(target, 11)
	b := newTestBinder(target, 22)

	a.bind() // saves 0
	b.bind() // saves 11
	a.bind() // saves 22, rebinds 11

	a.reset() // must return to 0 regardless of the interleaving

	if got := fake.CurrentBinding(target); got != 0 {
		t.Fatalf("after Reset: current = %d, want 0", got)
	}
	if got := a.depth(); got != 0 {
		t.Fatalf("depth after Reset = %d, want 0", got)
	}

	// Layers belonging to other binders are untouched: b still holds its layer.
	if got := b.depth(); got != 1 {
		t.Fatalf("other binder depth = %d, want 1", got)
	}
	b.restore()
	if got := fake.CurrentBinding(target); got != 11 {
		t.Fatalf("after other binder End: current = %d, want 11", got)
	}
}

// TestResetWithoutBegin requires Reset on an object that was never Begun to be
// a safe, side-effect-free no-op.
func TestResetWithoutBegin(t *testing.T) {
	fake := withFakeBackend(t)
	const target = TargetTexture2D
	fake.Bind(target, 8)

	b := newTestBinder(target, 80)
	b.reset()
	b.reset()

	if got := fake.CurrentBinding(target); got != 8 {
		t.Fatalf("current = %d, want unchanged 8", got)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("spurious backend calls = %v, want only the initial bind", fake.calls)
	}
}

// TestResetAfterEndIsNoop verifies Reset after a balanced Begin/End pair does
// nothing, so defer-style recovery stays harmless on the success path.
func TestResetAfterEndIsNoop(t *testing.T) {
	fake := withFakeBackend(t)
	const target = TargetCurrentProgram
	fake.Bind(target, 4)

	b := newTestBinder(target, 14)
	b.bind()
	b.restore()
	callsAfterEnd := len(fake.calls)
	b.reset()

	if len(fake.calls) != callsAfterEnd {
		t.Fatalf("Reset after End issued backend calls: %v", fake.calls[callsAfterEnd:])
	}
	if got := fake.CurrentBinding(target); got != 4 {
		t.Fatalf("current = %d, want 4", got)
	}
}

// TestDeferredResetOnPanic mirrors a draw that panics midway: the deferred
// Reset must still restore the pre-Begin binding as the panic unwinds.
func TestDeferredResetOnPanic(t *testing.T) {
	fake := withFakeBackend(t)
	const target = TargetTexture2D
	fake.Bind(target, 6)
	b := newTestBinder(target, 16)

	func() {
		defer func() {
			// The panic is expected; the deferred Reset below must run first.
			_ = recover()
		}()
		b.bind()
		defer b.reset()
		b.bind() // second layer, never explicitly restored
		panic("draw failure")
	}()

	if got := fake.CurrentBinding(target); got != 6 {
		t.Fatalf("after panic + deferred Reset: current = %d, want 6", got)
	}
	if got := b.depth(); got != 0 {
		t.Fatalf("depth = %d, want 0", got)
	}
}

// TestDeleteWhileBoundByOthers covers GC of an object whose name is saved in
// another object's binding stack: the dying name must be rewritten to the
// unbound state so that later Ends never rebind a deleted object, while each
// layer still pops in order.
func TestDeleteWhileBoundByOthers(t *testing.T) {
	fake := withFakeBackend(t)
	const target = TargetTexture2D

	fake.Bind(target, 0)
	dying := newTestBinder(target, 100)
	survivor := newTestBinder(target, 200)

	dying.bind()    // stack: [0], current 100
	survivor.bind() // saves 100, current 200
	dying.bind()    // saves 200, current 100
	survivor.bind() // saves 100, current 200

	// GC deletes "dying" while survivor layers are still open.
	callsBeforeDelete := len(fake.calls)
	dying.prepareDelete()

	if got := dying.depth(); got != 0 {
		t.Fatalf("dying binder depth = %d, want 0", got)
	}
	// Every saved occurrence of 100 in the survivor stack is now 0. Both
	// survivor layers happened while the dying object was the current binding.
	wantStack := []uint32{0, 0}
	if got := append([]uint32(nil), survivor.prev...); !reflect.DeepEqual(got, wantStack) {
		t.Fatalf("survivor stack = %v, want %v (dying name rewritten to 0)", got, wantStack)
	}

	// Unwind the survivor layers: the layers that would have restored 100 now
	// restore 0; no backend call issued at or after the deletion may mention
	// the deleted name again.
	survivor.restore()
	if got := fake.CurrentBinding(target); got != 0 {
		t.Fatalf("after first survivor End: current = %d, want 0 (deleted object unbound)", got)
	}
	survivor.restore()
	if got := fake.CurrentBinding(target); got != 0 {
		t.Fatalf("after second survivor End: current = %d, want 0", got)
	}
	for _, call := range fake.calls[callsBeforeDelete:] {
		if call.target == target && call.name == 100 {
			t.Fatalf("deleted name 100 rebound after deletion: %v", fake.calls[callsBeforeDelete:])
		}
	}
}

// TestDeleteWhileCurrentlyBound requires the target to be unbound when the
// currently bound object is collected, mirroring OpenGL's automatic unbinding
// on deletion.
func TestDeleteWhileCurrentlyBound(t *testing.T) {
	fake := withFakeBackend(t)
	const target = TargetCurrentProgram

	fake.Bind(target, 1)
	dying := newTestBinder(target, 77)
	dying.bind() // current 77

	dying.prepareDelete()

	if got := fake.CurrentBinding(target); got != 0 {
		t.Fatalf("current after deleting bound object = %d, want 0", got)
	}
	if got := dying.depth(); got != 0 {
		t.Fatalf("dying depth = %d, want 0", got)
	}
	if _, present := bindersByTarget[target][dying]; present {
		t.Fatal("dying binder still registered after prepareDelete")
	}
}

// TestDeleteWhileNestedInsideAnother is the exact scenario from the task:
// object A is Begun, object B is nested inside A, then B is garbage collected
// before its End. A's stack must be repaired and its remaining Ends must still
// produce a consistent binding.
func TestDeleteWhileNestedInsideAnother(t *testing.T) {
	fake := withFakeBackend(t)
	const target = TargetVertexArray

	fake.Bind(target, 0)
	a := newTestBinder(target, 10) // outer
	b := newTestBinder(target, 20) // nested, collected early

	a.bind() // saves 0, current 10
	b.bind() // saves 10, current 20

	b.prepareDelete() // GC of B while nested inside A

	// OpenGL semantics: deleting the currently bound VAO unbinds it.
	if got := fake.CurrentBinding(target); got != 0 {
		t.Fatalf("current after nested delete = %d, want 0", got)
	}
	// A's saved reference to B is repaired.
	if got := a.prev; !reflect.DeepEqual(got, []uint32{0}) {
		t.Fatalf("outer stack = %v, want [0]", got)
	}

	a.restore()
	if got := fake.CurrentBinding(target); got != 0 {
		t.Fatalf("outer End after nested delete: current = %d, want 0", got)
	}
}

// TestInterleavedSemanticsAfterDelete verifies the global invariant: after
// interleaved Begins, a deletion and the remaining Ends, the visible binding
// equals what the last successful Begin would have produced with the deleted
// object treated as unbound.
func TestInterleavedSemanticsAfterDelete(t *testing.T) {
	fake := withFakeBackend(t)
	const target = TargetArrayBuffer

	fake.Bind(target, 1)
	a := newTestBinder(target, 10)
	b := newTestBinder(target, 20)
	c := newTestBinder(target, 30)

	a.bind()          // current 10, saves 1
	b.bind()          // current 20, saves 10
	b.prepareDelete() // B collected while it is the active binding -> 0
	c.bind()          // current 30, saves 0
	a.bind()          // current 10, saves 30

	// Balanced unwind of everything still open.
	a.restore() // restores 30
	if got := fake.CurrentBinding(target); got != 30 {
		t.Fatalf("after first End: current = %d, want 30", got)
	}
	c.restore() // restores 0 (the binding left by B's deletion)
	if got := fake.CurrentBinding(target); got != 0 {
		t.Fatalf("after c End: current = %d, want 0", got)
	}
	a.restore() // restores 1
	if got := fake.CurrentBinding(target); got != 1 {
		t.Fatalf("after final End: current = %d, want 1", got)
	}
}

// TestDeleteNeverBegunIsHarmless requires prepareDelete on an object that
// never entered the state machine to do nothing but leave the target alone.
func TestDeleteNeverBegunIsHarmless(t *testing.T) {
	fake := withFakeBackend(t)
	const target = TargetTexture2D
	fake.Bind(target, 9)

	b := newTestBinder(target, 90)
	b.prepareDelete()

	if got := fake.CurrentBinding(target); got != 9 {
		t.Fatalf("current = %d, want unchanged 9", got)
	}
	if len(fake.callNames(target)) != 1 {
		t.Fatalf("spurious backend calls = %v, want only the initial bind", fake.callNames(target))
	}
}

// TestIndependentTargets ensures operations on one state location never touch
// the binding at another, and deletions only rewrite stacks of their own
// target.
func TestIndependentTargets(t *testing.T) {
	fake := withFakeBackend(t)

	tex := newTestBinder(TargetTexture2D, 5)
	prog := newTestBinder(TargetCurrentProgram, 6)

	tex.bind()
	prog.bind()

	tex.prepareDelete()

	if got := fake.CurrentBinding(TargetCurrentProgram); got != 6 {
		t.Fatalf("program binding = %d, want 6 unaffected by texture deletion", got)
	}
	if got := fake.CurrentBinding(TargetTexture2D); got != 0 {
		t.Fatalf("texture binding = %d, want 0", got)
	}
	if got := prog.depth(); got != 1 {
		t.Fatalf("program stack depth = %d, want 1", got)
	}
	prog.restore()
}

// TestRegistryCleanup verifies that the registry tracks exactly the binders
// with open layers: entries appear on Begin, disappear when the last layer
// closes (End or Reset) and are removed on deletion, so the registry never
// accumulates binders with empty stacks.
func TestRegistryCleanup(t *testing.T) {
	withFakeBackend(t)
	const target = TargetDrawFramebuffer

	a := newTestBinder(target, 1)
	b := newTestBinder(target, 2)

	if _, present := bindersByTarget[target]; present {
		t.Fatal("registry should be empty before any Begin")
	}

	a.bind()
	b.bind()
	if _, present := bindersByTarget[target][a]; !present {
		t.Fatal("a missing from registry while its layer is open")
	}
	if _, present := bindersByTarget[target][b]; !present {
		t.Fatal("b missing from registry while its layer is open")
	}

	// Re-entrant Begins must not double-register a binder.
	a.bind()
	if len(bindersByTarget[target]) != 2 {
		t.Fatalf("registry size = %d, want 2 (re-entrant Begin adds no entry)", len(bindersByTarget[target]))
	}
	a.restore()
	if _, present := bindersByTarget[target][a]; !present {
		t.Fatal("a must stay registered while one of its layers is still open")
	}

	a.prepareDelete()
	if _, present := bindersByTarget[target][a]; present {
		t.Fatal("a still registered after deletion")
	}
	if _, present := bindersByTarget[target][b]; !present {
		t.Fatal("b missing from registry")
	}

	b.restore()
	if _, present := bindersByTarget[target]; present {
		t.Fatal("target group should be removed once every layer is closed")
	}
}

// TestRegistryUnregistersOnBalancedEnd verifies that a fully balanced Begin/End
// pair leaves no registry entry behind, which is what keeps the registry from
// growing over the lifetime of a long-running render loop.
func TestRegistryUnregistersOnBalancedEnd(t *testing.T) {
	withFakeBackend(t)
	const target = TargetReadFramebuffer

	a := newTestBinder(target, 7)
	for i := 0; i < 4; i++ {
		a.bind()
	}
	if _, present := bindersByTarget[target][a]; !present {
		t.Fatal("a missing from registry while layers are open")
	}

	for i := 0; i < 4; i++ {
		a.restore()
	}
	if _, present := bindersByTarget[target]; present {
		t.Fatal("registry entry leaked after balanced Begin/End pairs")
	}

	// Reset on fresh layers must likewise clear the entry.
	a.bind()
	a.bind()
	a.reset()
	if _, present := bindersByTarget[target]; present {
		t.Fatal("registry entry leaked after Reset")
	}
}

// TestBackendSwapRestores checks the test helper itself: installing and
// restoring a backend leaves the production backend in place afterwards.
func TestBackendSwapRestores(t *testing.T) {
	original := activeBackend
	fake := newFakeBindBackend()
	previous := SetBindBackend(fake)
	if previous != original {
		t.Fatal("SetBindBackend did not return the previously active backend")
	}
	if activeBackend != fake {
		t.Fatal("fake backend not installed")
	}
	SetBindBackend(nil)
	if _, ok := activeBackend.(glBindBackend); !ok {
		t.Fatal("nil backend did not restore the default GL backend")
	}
}
