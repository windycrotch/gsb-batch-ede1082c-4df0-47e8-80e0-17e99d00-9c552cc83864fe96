package library

import (
	"context"
	"sync"
)

// MockAudioLibrary is an in-memory AudioShelf with hooks for failure injection,
// so tests can exercise save/delete error paths without touching the disk.
type MockAudioLibrary struct {
	mu              sync.Mutex
	tracks          []Track
	saveErr         error
	deleteErr       error
	saved           []Track
	deleted         []Track
	saveCallCount   int
	deleteCallCount int
}

func NewMockAudioLibrary(tracks []Track) *MockAudioLibrary {
	l := MockAudioLibrary{
		tracks: append([]Track(nil), tracks...),
	}

	return &l
}

// Tracks --
func (l *MockAudioLibrary) Tracks() []Track {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.tracks
}

func (l *MockAudioLibrary) LoadTracks() (uint64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return uint64(len(l.tracks)), nil
}

func (l *MockAudioLibrary) LoadTrack(ctx context.Context, location string) (*Track, error) {
	return nil, nil
}

func (l *MockAudioLibrary) SaveTrack(ctx context.Context, prev, track *Track) (*Track, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.saveCallCount++
	if l.saveErr != nil {
		return nil, l.saveErr
	}

	// mirror a real shelf: update the stored copy so later reads see the change
	if track != nil {
		for i := range l.tracks {
			if samePath(l.tracks[i].Path, track.Path) {
				l.tracks[i] = *track
				break
			}
		}
		l.saved = append(l.saved, *track)
	}
	return track, nil
}

func (l *MockAudioLibrary) DeleteTrack(ctx context.Context, track *Track) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.deleteCallCount++
	if l.deleteErr != nil {
		return l.deleteErr
	}

	if track == nil {
		return nil
	}

	kept := l.tracks[:0]
	for _, t := range l.tracks {
		if samePath(t.Path, track.Path) {
			continue
		}
		kept = append(kept, t)
	}
	l.tracks = kept
	l.deleted = append(l.deleted, *track)
	return nil
}

// FailSave makes every subsequent SaveTrack call return err.
func (l *MockAudioLibrary) FailSave(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.saveErr = err
}

// FailDelete makes every subsequent DeleteTrack call return err.
func (l *MockAudioLibrary) FailDelete(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.deleteErr = err
}

// Saved returns tracks passed to successful SaveTrack calls.
func (l *MockAudioLibrary) Saved() []Track {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Track(nil), l.saved...)
}

// Deleted returns tracks passed to successful DeleteTrack calls.
func (l *MockAudioLibrary) Deleted() []Track {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Track(nil), l.deleted...)
}

// SaveCalls returns how many times SaveTrack was called.
func (l *MockAudioLibrary) SaveCalls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.saveCallCount
}

// DeleteCalls returns how many times DeleteTrack was called.
func (l *MockAudioLibrary) DeleteCalls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.deleteCallCount
}

func samePath(a, b string) bool {
	return a == b
}
