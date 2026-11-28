package glhf

import "testing"

// fakeBindBackend is a headless BindBackend. It keeps the name "currently
// bound" at every target in an ordinary map and records every bind call, so the
// entire Begin/End state machine can be verified without an OpenGL context.
type fakeBindBackend struct {
	current map[BindTarget]uint32
	// calls records every Bind invocation as a target/name pair, in order.
	calls []fakeBindCall
}

type fakeBindCall struct {
	target BindTarget
	name   uint32
}

func newFakeBindBackend() *fakeBindBackend {
	return &fakeBindBackend{current: map[BindTarget]uint32{}}
}

func (f *fakeBindBackend) CurrentBinding(target BindTarget) uint32 {
	return f.current[target]
}

func (f *fakeBindBackend) Bind(target BindTarget, name uint32) {
	f.current[target] = name
	f.calls = append(f.calls, fakeBindCall{target: target, name: name})
}

// callNames returns just the names bound at a given target, for compact
// assertions on the sequence of backend calls.
func (f *fakeBindBackend) callNames(target BindTarget) []uint32 {
	var names []uint32
	for _, call := range f.calls {
		if call.target == target {
			names = append(names, call.name)
		}
	}
	return names
}

// withFakeBackend installs a fresh fake backend for the duration of a test and
// restores the previous backend afterwards. The global binder registry is
// reset as well so tests start from a clean state.
func withFakeBackend(t *testing.T) *fakeBindBackend {
	t.Helper()

	fake := newFakeBindBackend()
	previous := SetBindBackend(fake)
	bindersByTarget = map[BindTarget]map[*binder]struct{}{}

	t.Cleanup(func() {
		SetBindBackend(previous)
		bindersByTarget = map[BindTarget]map[*binder]struct{}{}
	})
	return fake
}

func newTestBinder(target BindTarget, obj uint32) *binder {
	return &binder{target: target, obj: obj}
}
