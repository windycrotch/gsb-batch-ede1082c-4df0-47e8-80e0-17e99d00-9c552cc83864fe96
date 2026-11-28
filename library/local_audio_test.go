package library_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/dhulihan/grump/library"
)

// TestSaveTrackFailureLeavesFileUnchanged verifies that a rating write to a
// missing file returns an error and does not fabricate a successful result,
// which is what lets the UI keep its displayed rating in step with disk.
func TestSaveTrackFailureLeavesFileUnchanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "missing.mp3")

	shelf, err := library.NewLocalAudioShelf(dir)
	if err != nil {
		t.Fatalf("new shelf: %v", err)
	}

	track := library.Track{Path: path, Rating: 200}
	_, err = shelf.SaveTrack(context.Background(), nil, &track)
	if err == nil {
		t.Fatal("expected an error saving a track whose file does not exist")
	}

	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("save must not create the file, stat err = %v", statErr)
	}
}

// TestDeleteTrackRemovesFile checks the happy path still works end to end.
func TestDeleteTrackRemovesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "track.mp3")
	if err := os.WriteFile(path, []byte("not really audio"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	shelf, err := library.NewLocalAudioShelf(dir)
	if err != nil {
		t.Fatalf("new shelf: %v", err)
	}

	track := library.Track{Path: path}
	if err := shelf.DeleteTrack(context.Background(), &track); err != nil {
		t.Fatalf("delete: %v", err)
	}

	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("file should be gone, stat err = %v", statErr)
	}
}

// TestDeleteTrackWithoutPathIsRejected makes sure we never call os.Remove("").
func TestDeleteTrackWithoutPathIsRejected(t *testing.T) {
	shelf, err := library.NewLocalAudioShelf(t.TempDir())
	if err != nil {
		t.Fatalf("new shelf: %v", err)
	}

	if err := shelf.DeleteTrack(context.Background(), &library.Track{}); err == nil {
		t.Fatal("expected an error deleting a track with no path")
	}
}
