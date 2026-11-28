package wrtc

// SetRecorderFactory swaps the storage adapter factory used by every newly
// created broadcaster session. It is intended for tests that need to inject
// startup failures or observe writes after Close. Passing nil restores the
// default file-backed factory. The function returns the previous factory so
// tests can restore it with defer.
func SetRecorderFactory(f RecorderFactory) (previous RecorderFactory) {
	previous = defaultRecorderFactory
	if f == nil {
		defaultRecorderFactory = func(b *Broadcaster) Recorder {
			return newFileRecorder(b)
		}
		return previous
	}
	defaultRecorderFactory = f
	return previous
}

// NewLifecycleRecorderForTest wraps an externally supplied adapter with the
// same idempotent lifecycle guard production recorders use. Tests inject a
// controllable adapter (startup failure, post-close write counting) and
// verify the wrapper enforces the session-level guarantees.
func NewLifecycleRecorderForTest(adapter Recorder) Recorder {
	return newRecorderLifecycle(adapter)
}
