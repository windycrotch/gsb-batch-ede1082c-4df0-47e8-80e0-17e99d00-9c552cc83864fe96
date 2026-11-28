package ui

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/dhulihan/grump/library"
	"github.com/dhulihan/grump/player"
	"github.com/rivo/tview"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

type TrackPageSuite struct {
	suite.Suite
	page  *TrackPage
	shelf *library.MockAudioLibrary
	pl    *player.MockAudioPlayer
}

func (s *TrackPageSuite) SetupTest() {
	ctx := context.Background()
	s.pl = player.NewMockAudioPlayer()
	s.shelf = library.NewMockAudioLibrary(s.mockTracks())
	s.page = NewTrackPage(ctx, s.shelf, s.pl)
}

func (s *TrackPageSuite) mockTracks() []library.Track {
	tracks := make([]library.Track, 5)

	for i := 1; i <= 5; i++ {
		tracks[i-1] = library.Track{
			Title:  fmt.Sprintf("Mock Track %d", i),
			Path:   fmt.Sprintf("mock-track-path-%d", i),
			Rating: 0,
		}
	}
	return tracks
}

// currentPlayback returns a locked snapshot of the page's playback state.
func (s *TrackPageSuite) currentPlayback() (row int, track library.Track, ctrl player.AudioController, ok bool) {
	s.page.mu.Lock()
	defer s.page.mu.Unlock()

	if s.page.current == nil {
		return 0, library.Track{}, nil, false
	}
	return s.page.currentRowLocked(), s.page.current.track, s.page.current.controller, true
}

// assertConsistent enforces the core invariant: the highlighted row, the
// playing controller, and the track the page believes is playing are all the
// same track, and there is never more than one live controller.
func (s *TrackPageSuite) assertConsistent() {
	s.page.mu.Lock()
	defer s.page.mu.Unlock()

	live := s.pl.LiveControllers()

	if s.page.current == nil {
		s.Empty(live, "no live controllers may exist when nothing is playing")
		return
	}

	row := s.page.currentRowLocked()
	require.NotZero(s.T(), row, "playing track must resolve to a row")

	if row < 1 || row > len(s.page.tracks) {
		s.FailNowf("row out of range", "row %d, tracks %d", row, len(s.page.tracks))
	}

	cached := s.page.tracks[row-1]
	s.Require().Equal(cached.Path, s.page.current.track.Path, "highlighted row must hold the playing track")
	s.Require().Len(live, 1, "exactly one controller may be alive while playing")
	s.Require().Same(s.page.current.controller, live[0], "live controller must be the current one")

	// the status column carries the highlight; it must not be blank
	status := s.page.trackList.GetCell(row, columnStatus).Text
	s.Require().NotEqual(trackIconEmptyText, status, "highlighted row must be marked")

	// table shape stays in step with the cache
	s.Require().Equal(len(s.page.tracks)+1, s.page.trackList.GetRowCount(), "table rows must mirror the cache")
}

func (s *TrackPageSuite) TestPlaySingleTrack() {
	s.page.cellChosen(2, 0)

	row, track, ctrl, ok := s.currentPlayback()
	s.Require().True(ok)
	s.Equal(2, row)
	s.Equal("mock-track-path-2", track.Path)
	s.Require().NotNil(ctrl)
	s.Equal([]string{"mock-track-path-2"}, s.pl.PlayedPaths())
	s.assertConsistent()

	// the play-state panel describes the same track
	s.Equal("Mock Track 2", s.page.playStateBox.GetCell(0, 1).Text)
}

func (s *TrackPageSuite) TestPauseToggleKeepsRowAndTrack() {
	s.page.cellChosen(3, 0)
	s.page.pauseToggle()

	row, track, ctrl, ok := s.currentPlayback()
	s.Require().True(ok)
	s.Equal(3, row)
	s.Equal("mock-track-path-3", track.Path)
	s.True(ctrl.Paused())
	s.Equal(trackIconPausedText, s.page.trackList.GetCell(3, columnStatus).Text)
	s.assertConsistent()

	s.page.pauseToggle()
	_, _, ctrl, _ = s.currentPlayback()
	s.False(ctrl.Paused())
	s.Equal(trackIconPlayingText, s.page.trackList.GetCell(3, columnStatus).Text)
}

func (s *TrackPageSuite) TestRapidSkipKeepsHighlightInSync() {
	s.page.cellChosen(1, 0)

	for i := 0; i < 40; i++ {
		count := 1
		if i%3 == 0 {
			count = -1
		}
		s.page.skip(count)
		s.assertConsistent()
	}

	// skipping is bounded: a very large forward jump wraps instead of overrunning
	for i := 0; i < 10; i++ {
		s.page.skip(1)
	}
	s.assertConsistent()
	_, _, _, ok := s.currentPlayback()
	s.True(ok, "the list must still be playing after repeated skips")
}

func (s *TrackPageSuite) TestSkipFromNoSelectionStartsFirstTrack() {
	s.page.skip(1)

	row, track, _, ok := s.currentPlayback()
	s.Require().True(ok)
	s.Equal(1, row)
	s.Equal("mock-track-path-1", track.Path)
	s.assertConsistent()
}

func (s *TrackPageSuite) TestDeleteCurrentAdvancesToNext() {
	s.page.cellChosen(2, 0)
	oldCtrl := s.pl.LastController()

	err := s.page.deleteTrack(context.Background())
	s.Require().NoError(err)

	row, track, _, ok := s.currentPlayback()
	s.Require().True(ok, "playback must continue after deleting the current track")
	s.Equal(2, row)
	s.Equal("mock-track-path-3", track.Path, "the track after the deleted one must take over")
	s.Equal([]library.Track{{Path: "mock-track-path-2", Title: "Mock Track 2"}}, stripRating(s.shelf.Deleted()))
	s.Len(s.page.tracks, 4)
	s.Equal(5, s.page.trackList.GetRowCount())

	// the deleted track's controller is gone, not left audible
	s.True(oldCtrl.Stopped(), "the deleted track's controller must be stopped")
	s.assertConsistent()

	// a later skip must not point at the deleted entry
	s.page.skip(1)
	s.assertConsistent()
	_, track, _, _ = s.currentPlayback()
	s.Equal("mock-track-path-4", track.Path)
}

func (s *TrackPageSuite) TestDeleteLastTrackWrapsToFirst() {
	s.page.cellChosen(5, 0)

	err := s.page.deleteTrack(context.Background())
	s.Require().NoError(err)

	row, track, _, ok := s.currentPlayback()
	s.Require().True(ok, "deleting the last track must wrap to the first")
	s.Equal(1, row)
	s.Equal("mock-track-path-1", track.Path)
	s.assertConsistent()
}

func (s *TrackPageSuite) TestDeleteAllTracksStopsCleanly() {
	for i := 0; i < 5; i++ {
		s.page.cellChosen(1, 0)
		s.Require().NoError(s.page.deleteTrack(context.Background()))
	}

	s.Empty(s.page.tracks)
	s.Equal(1, s.page.trackList.GetRowCount(), "only the header row should remain")
	s.Empty(s.pl.LiveControllers(), "no controller may survive deleting every track")
	s.assertConsistent()

	// skipping on an empty list is a no-op, not a panic or out-of-range access
	s.page.skip(1)
	s.page.skip(-1)
	s.assertConsistent()
}

func (s *TrackPageSuite) TestDeleteFailureResumesPlayback() {
	s.page.cellChosen(2, 0)
	s.shelf.FailDelete(errors.New("read-only filesystem"))

	err := s.page.deleteTrack(context.Background())
	s.Require().Error(err)

	// list is unchanged and playback resumed on the same track
	s.Len(s.page.tracks, 5)
	s.Equal(6, s.page.trackList.GetRowCount())
	row, track, _, ok := s.currentPlayback()
	s.Require().True(ok, "a failed delete must leave a track playing")
	s.Equal(2, row)
	s.Equal("mock-track-path-2", track.Path)
	s.assertConsistent()
}

func (s *TrackPageSuite) TestPlayFailureLeavesNoGhostController() {
	s.page.cellChosen(2, 0)
	s.pl.FailWith(errors.New("cannot decode"))

	// selecting the same row again: old controller stops, new Play fails
	s.page.cellChosen(3, 0)

	_, _, _, ok := s.currentPlayback()
	s.False(ok, "a failed Play must not leave a current playback")
	s.Empty(s.pl.LiveControllers(), "the previous controller must be stopped even when Play fails")
	s.Equal(trackIconEmptyText, s.page.trackList.GetCell(3, columnStatus).Text)
}

func (s *TrackPageSuite) TestScoreWriteSuccessUpdatesUiAndDisk() {
	s.page.cellChosen(2, 0)

	s.Require().NoError(s.page.setScore(Score50))

	row, track, _, ok := s.currentPlayback()
	s.Require().True(ok)
	s.Equal(2, row)
	s.Equal(uint8(Rating50), track.Rating)
	s.Equal(uint8(Rating50), s.page.tracks[1].Rating)
	s.Equal(Score50, s.page.trackList.GetCell(2, columnRating).Text)
	s.Require().Len(s.shelf.Saved(), 1)
	s.Equal(uint8(Rating50), s.shelf.Saved()[0].Rating)
	s.Equal(trackIconPlayingText, s.page.trackList.GetCell(2, columnStatus).Text)
	s.assertConsistent()
}

func (s *TrackPageSuite) TestScoreWriteFailureKeepsUiEqualToDisk() {
	s.page.cellChosen(2, 0)
	s.shelf.FailSave(errors.New("permission denied"))

	originalUI := s.page.trackList.GetCell(2, columnRating).Text
	originalDisk := s.shelf.Tracks()[1].Rating

	err := s.page.setScore(Score50)
	s.Require().Error(err)

	// the shown rating is still the one on disk; nothing was optimistically changed
	s.Equal(originalUI, s.page.trackList.GetCell(2, columnRating).Text)
	s.Equal(Score(originalDisk), s.page.trackList.GetCell(2, columnRating).Text)
	s.Equal(originalDisk, s.shelf.Tracks()[1].Rating)

	_, track, _, _ := s.currentPlayback()
	s.Equal(originalDisk, track.Rating, "in-memory playback rating must match disk")
	s.Equal(originalDisk, s.page.tracks[1].Rating)
	s.Equal(trackIconPlayingText, s.page.trackList.GetCell(2, columnStatus).Text)
	s.assertConsistent()
}

func (s *TrackPageSuite) TestNaturalEndAdvancesToNext() {
	s.page.cellChosen(2, 0)
	finished := s.pl.LastController()

	finished.SetFinished(true)
	s.page.checkCurrentlyPlaying()

	row, track, _, ok := s.currentPlayback()
	s.Require().True(ok, "natural end must auto-advance")
	s.Equal(3, row)
	s.Equal("mock-track-path-3", track.Path)
	s.True(finished.Stopped(), "the finished controller must be released")
	s.assertConsistent()
}

func (s *TrackPageSuite) TestNaturalEndOfLastTrackWraps() {
	s.page.cellChosen(5, 0)
	s.pl.LastController().SetFinished(true)

	s.page.checkCurrentlyPlaying()

	row, track, _, ok := s.currentPlayback()
	s.Require().True(ok)
	s.Equal(1, row)
	s.Equal("mock-track-path-1", track.Path)
	s.assertConsistent()
}

// TestStaleNaturalEndIgnored models the race where the progress goroutine
// observed the end of track N, but the user skipped before it could act. The
// stale completion must not start a second controller or move the highlight.
func (s *TrackPageSuite) TestStaleNaturalEndIgnored() {
	s.page.cellChosen(2, 0)
	_, _, staleGen, ok := s.page.snapshot()
	s.Require().True(ok)

	// user skips to track 3 before the completion handler runs
	s.page.skip(1)
	_, afterSkip, _, _ := s.currentPlayback()
	s.Equal("mock-track-path-3", afterSkip.Path)
	liveAfterSkip := len(s.pl.LiveControllers())

	// the delayed completion for the old generation arrives
	s.page.finishPlayback(staleGen)

	row, track, _, ok := s.currentPlayback()
	s.Require().True(ok)
	s.Equal(3, row)
	s.Equal("mock-track-path-3", track.Path, "a stale completion must not change the track")
	s.Equal(liveAfterSkip, len(s.pl.LiveControllers()), "a stale completion must not spawn a controller")
	s.assertConsistent()
}

// TestNaturalEndAndManualSkipRace hammers the finish/skip interleaving from
// two goroutines and asserts the single-controller invariant holds throughout.
func (s *TrackPageSuite) TestNaturalEndAndManualSkipRace() {
	s.page.cellChosen(1, 0)

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			s.page.skip(1)
		}
	}()

	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			_, _, gen, ok := s.page.snapshot()
			if !ok {
				continue
			}
			s.page.finishPlayback(gen)
		}
	}()

	wg.Wait()
	s.assertConsistent()
}

// TestConcurrentOperations exercises every user-facing operation at once under
// the race detector and checks the invariants once the dust settles.
func (s *TrackPageSuite) TestConcurrentOperations() {
	s.page.cellChosen(1, 0)

	var wg sync.WaitGroup
	run := func(fn func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				fn(i)
			}
		}()
	}

	run(func(i int) { s.page.skip(1) })
	run(func(i int) { s.page.skip(-1) })
	run(func(i int) { s.page.pauseToggle() })
	run(func(i int) { _ = s.page.setScore(Score50) })
	run(func(i int) {
		row := (i % len(s.page.tracks)) + 1
		s.page.cellChosen(row, 0)
	})
	run(func(i int) { s.page.checkCurrentlyPlaying() })

	wg.Wait()
	s.assertConsistent()
}

func (s *TrackPageSuite) TestStopClearsEverything() {
	s.page.cellChosen(2, 0)
	ctrl := s.pl.LastController()

	s.page.stopCurrentlyPlaying()

	_, _, _, ok := s.currentPlayback()
	s.False(ok)
	s.True(ctrl.Stopped())
	s.Empty(s.pl.LiveControllers())
	s.Equal(trackIconEmptyText, s.page.trackList.GetCell(2, columnStatus).Text)
	s.assertConsistent()
}

// stripRating zeroes ratings so deleted-track comparisons ignore incidental
// rating values.
func stripRating(tracks []library.Track) []library.Track {
	out := make([]library.Track, len(tracks))
	for i, t := range tracks {
		t.Rating = 0
		out[i] = t
	}
	return out
}

// buildEditForm installs the edit form with a score dropdown so save() can be// exercised without the live application.
func (s *TrackPageSuite) buildEditForm(title string, scoreIndex int) {
	f := tview.NewForm().
		AddFormItem(newInputField("Title", title, nil)).
		AddFormItem(newInputField("Album", "", nil)).
		AddFormItem(newInputField("Artist", "", nil)).
		AddFormItem(newDropDown("Score", Scores, scoreIndex))
	editForm = f
	s.page.editForm = f
}

func (s *TrackPageSuite) TestSaveUpdatesPlayingTrackAndRow() {
	s.page.cellChosen(2, 0)
	s.buildEditForm("Renamed Track", indexOf(Scores, Score50))

	s.page.save()

	row, track, _, ok := s.currentPlayback()
	s.Require().True(ok)
	s.Equal(2, row)
	s.Equal("Renamed Track", track.Title, "the playing track must carry the edited title")
	s.Equal(uint8(Rating50), track.Rating)
	s.Equal("Renamed Track", s.page.tracks[1].Title, "the cached row must carry the edit")
	s.Equal("Renamed Track", s.page.trackList.GetCell(2, columnTrack).Text)
	s.Equal("Renamed Track", s.page.playStateBox.GetCell(0, 1).Text)
	s.Require().Len(s.shelf.Saved(), 1)
	s.assertConsistent()
}

func (s *TrackPageSuite) TestSaveFailureLeavesRowUnchanged() {
	s.page.cellChosen(2, 0)
	before := s.page.trackList.GetCell(2, columnTrack).Text
	s.shelf.FailSave(errors.New("disk full"))
	s.buildEditForm("Renamed Track", indexOf(Scores, Score50))

	s.page.save()

	// row, cache and playing track are untouched because the write failed
	s.Equal(before, s.page.trackList.GetCell(2, columnTrack).Text)
	s.Equal("Mock Track 2", s.page.tracks[1].Title)
	_, track, _, _ := s.currentPlayback()
	s.Equal("Mock Track 2", track.Title)
	s.Equal(before, s.page.playStateBox.GetCell(0, 1).Text)
	s.assertConsistent()
}

// In order for 'go test' to run this suite, we need to create
// a normal test function and pass our suite to suite.Run
func TestTrackPageSuite(t *testing.T) {
	suite.Run(t, new(TrackPageSuite))
}
