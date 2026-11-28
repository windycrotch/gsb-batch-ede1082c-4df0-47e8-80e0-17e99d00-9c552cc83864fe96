package ui

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"time"

	"github.com/dhulihan/grump/library"
	"github.com/dhulihan/grump/player"
	"github.com/gdamore/tcell"
	"github.com/rivo/tview"
	log "github.com/sirupsen/logrus"
)

func init() {
	rand.Seed(time.Now().UTC().UnixNano())
}

type trackTarget int

const (
	columnStatus = iota
	columnArtist
	columnAlbum
	columnTrack
	columnRating

	// check audio progess at this interval
	checkAudioMillis = 500

	// track target types
	playing trackTarget = iota
	hovered
	next
	prev
)

// playback is the single source of truth for "what is playing right now".
//
// controller, track and row are always updated together while TrackPage.mu is
// held. Keeping the track by value (instead of a pointer into the cache slice)
// means a later cache shrink can not leave the playback pointing at a deleted
// or re-indexed entry. gen stamps this particular playback; a completion
// watcher may only advance the playlist if the stamp still matches, which is
// how a natural end and a manual skip can not both advance.
type playback struct {
	controller player.AudioController
	track      library.Track
	row        int
	gen        uint64
}

// TrackPage is a page that displays playable audio tracks
type TrackPage struct {
	// mu guards tracks, current, gen and shuffle. Every state transition that
	// ties playback to a row or to cached metadata happens under it, so a key
	// press, a natural end of track and a delete can never interleave halfway.
	mu sync.Mutex

	// TODO: extract this to a something ui-agnostic
	shelf   library.AudioShelf
	tracks  []library.Track
	player  player.AudioPlayer
	current *playback
	gen     uint64
	ctx     context.Context
	shuffle bool

	// layout
	left         *tview.List
	center       *tview.Flex
	logBox       *tview.TextView
	trackList    *tview.Table
	playStateBox *tview.Table
	statusBox    *tview.Table
	editForm     *tview.Form
}

// NewTrackPage generates the track page
func NewTrackPage(ctx context.Context, shelf library.AudioShelf, pl player.AudioPlayer) *TrackPage {
	if theme == nil {
		theme = defaultTheme()
	}

	// Create the basic objects.
	trackList := tview.NewTable().SetBorders(true).SetBordersColor(theme.BorderColor)

	playStateBox := tview.NewTable()
	playStateBox.SetBorder(true).SetBorderColor(theme.BorderColor)

	// copy the shelf's slice so later cache edits never mutate library state
	tracks := append([]library.Track(nil), shelf.Tracks()...)

	p := &TrackPage{
		shelf:        shelf,
		tracks:       tracks,
		player:       pl,
		ctx:          ctx,
		logBox:       statusBar,
		trackList:    trackList,
		playStateBox: playStateBox,
		statusBox:    tview.NewTable(),
	}

	// Populate the table here (rather than in Page) so the list and the cache
	// are in sync from the moment the page exists.
	p.trackColumns(p.trackList)
	for i, track := range p.tracks {
		// incr by one to pass table headers
		p.trackCell(p.trackList, i+1, track)
	}

	return p
}

// Page populates the layout for the track page
func (t *TrackPage) Page(ctx context.Context) tview.Primitive {
	t.trackList.
		// fired on Escape, Tab, or Backtab key
		SetDoneFunc(func(key tcell.Key) {
			log.Debugf("done func firing, key [%v]", key)
		}).
		SetSelectable(true, false).SetSelectedFunc(t.cellChosen).SetSelectedStyle(theme.SecondaryTextColor, theme.PrimitiveBackgroundColor, tcell.AttrNone)
	//t.trackList.SetSelectedStyle(theme.TertiaryTextColor, theme.PrimitiveBackgroundColor, tcell.AttrNone)

	t.trackList.SetInputCapture(t.inputCapture)

	editForm.SetCancelFunc(t.editCancel)

	main := tview.NewFlex().SetDirection(tview.FlexRow).
		AddItem(t.trackList, 0, 3, true).
		AddItem(t.playStateBox, 5, 1, false).
		AddItem(t.statusBox, 1, 1, false).
		AddItem(t.logBox, 1, 1, false)

	// Create the layout.
	flex := tview.NewFlex().
		AddItem(main, 0, 3, true)

	t.welcome()

	// one outstanding goroutine that tracks audio progress
	go t.audioPlaying(ctx)

	return flex
}

// main key input handler for this page
func (t *TrackPage) inputCapture(event *tcell.EventKey) *tcell.EventKey {
	// placeholder nil check for convenience
	log.Tracef("input capture firing, name [%s] key [%d] rune [%s]", event.Name(), event.Key(), string(event.Rune()))

	globalInputCapture(event)

	switch event.Key() {
	case tcell.KeyRune:
		// attempt to use rune as string
		s := string(event.Rune())
		switch s {
		case "D":
			t.describe(hovered)
		}
	}

	// something is currently playing, handle that
	if t.isPlaying() {
		return t.currentlyPlayingInputCapture(event)
	}

	return event
}

// isPlaying reports whether a track is currently owned by the page.
func (t *TrackPage) isPlaying() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.current != nil
}

// track fetches a copy of a track plus the 1-based row it occupies.
func (t *TrackPage) track(target trackTarget) (*library.Track, int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	switch target {
	case playing:
		if t.current == nil {
			return nil, 0, fmt.Errorf("no track currently playing")
		}

		track := t.current.track
		row := t.currentRowLocked()
		return &track, row, nil
	case hovered:
		row, column := t.trackList.GetSelection()
		log.WithFields(log.Fields{"row": row, "column": column}).Debug("currently hovered track")

		if row < 1 || row > len(t.tracks) {
			return nil, 0, fmt.Errorf("no hovered track at row %d", row)
		}

		track := t.tracks[row-1]
		return &track, row, nil
	default:
		return nil, 0, fmt.Errorf("trackTarget not supported: %v", target)
	}
}

func (t *TrackPage) describe(target trackTarget) {
	track, _, err := t.track(target)
	if err != nil {
		log.WithError(err).Error("could not target track")
		return
	}

	log.WithFields(log.Fields{
		"title":       track.Title,
		"album":       track.Album,
		"artist":      track.Artist,
		"rating":      track.Rating,
		"ratingEmail": track.RatingEmail,
		"score":       Score(track.Rating),
		"playCount":   track.PlayCount,
	}).Info("describing track")
}

// inputDone is used to enhance to form input movement
func (t *TrackPage) inputDone(key tcell.Key) {
	log.Tracef("modal input capture firing, key [%d] %s", key, tcell.KeyNames[key])
	// perform this asynchronously to avoid weird focus state where the
	// InputField holds on to focus
	go func() {
		app.QueueUpdateDraw(func() {
			switch key {
			case tcell.KeyEnter:
				t.save()
				pages.HidePage("edit")
				editForm.Blur()
			case tcell.KeyEscape:
				pages.HidePage("edit")
				editForm.Blur()
			case tcell.KeyUp:
				fi, _ := editForm.GetFocusedItemIndex()
				index := fi - 1
				editForm.SetFocus(index)
				app.SetFocus(editForm)
			case tcell.KeyDown:
				fi, _ := editForm.GetFocusedItemIndex()
				index := fi + 1
				editForm.SetFocus(index)
				app.SetFocus(editForm)
			}
		})
	}()
}

func (t *TrackPage) editCancel() {
	pages.SwitchToPage("tracks")

	// unpause, if something is still held paused by the editor
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.current != nil && t.current.controller != nil && t.current.controller.Paused() {
		t.pauseToggleLocked()
	}
}

func (t *TrackPage) edit(target trackTarget) {
	log.Debug("editing track")

	track, _, err := t.track(target)
	if err != nil {
		log.WithError(err).Error("could not target track")
		return
	}

	// pause, but never dereference a missing controller (e.g. nothing playing)
	t.mu.Lock()
	if t.current != nil && t.current.controller != nil && !t.current.controller.Paused() {
		t.pauseToggleLocked()
	}
	t.mu.Unlock()

	// if blank, use previous album/artist
	if track.Album == "" {
		track.Album = getFormInputText(editForm, "Album")
	}

	if track.Artist == "" {
		track.Artist = getFormInputText(editForm, "Artist")
	}

	editForm.Clear(true).
		AddFormItem(newInputField("Title", track.Title, t.inputDone)).
		AddFormItem(newInputField("Album", track.Album, t.inputDone)).
		AddFormItem(newInputField("Artist", track.Artist, t.inputDone)).
		AddFormItem(newDropDown("Score", Scores, indexOf(Scores, Score(track.Rating)))).
		AddButton("Save", t.save).
		AddButton("Cancel", t.editCancel)

	editForm.SetBorder(true).SetTitle("Edit Track").SetTitleAlign(tview.AlignLeft)
	pages.ShowPage("edit")
	app.SetFocus(editForm)
}

// save writes the edit form back to the shelf. Cache and table are only
// updated after the shelf accepted the change, so a failed write can not leave
// the list showing metadata that never made it to the file.
func (t *TrackPage) save() {
	log.Debug("saving track")
	ctx := context.Background()

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.current == nil {
		log.Error("could not save track: nothing is playing")
		return
	}

	prev := t.current.track
	updated := prev
	row := t.currentRowLocked()

	_, score := t.dropDown("Score").GetCurrentOption()

	if f := inputField(editForm, "Title"); f != nil {
		updated.Title = f.GetText()
	}
	if f := inputField(editForm, "Album"); f != nil {
		updated.Album = f.GetText()
	}
	if f := inputField(editForm, "Artist"); f != nil {
		updated.Artist = f.GetText()
	}
	updated.Rating = Rating(score)

	log.WithFields(log.Fields{
		"title":  updated.Title,
		"album":  updated.Album,
		"artist": updated.Artist,
		"rating": updated.Rating,
		"row":    row,
	}).Debug("collected track data from form")

	if _, err := t.shelf.SaveTrack(ctx, &prev, &updated); err != nil {
		log.WithField("track", updated).WithError(err).Error("could not save track")
		t.notify("could not save track %q: %s", trackLabel(updated), err)
		return
	}

	t.current.track = updated
	t.showNowPlaying(updated)
	if row > 0 {
		t.tracks[row-1] = updated
		t.trackCell(t.trackList, row, updated)
		t.setTrackRowStyle(row, theme.TertiaryTextColor, trackIconPlayingText)
		if t.current.controller != nil && t.current.controller.Paused() {
			t.pauseToggleLocked()
		}
	}

	// switch back to tracks page
	if pages != nil {
		pages.SwitchToPage("tracks")
	}
}

func (t *TrackPage) confirmDelete(ctx context.Context, target trackTarget) {
	track, _, err := t.track(target)
	if err != nil {
		log.WithError(err).Error("could not target track")
		return
	}

	// pause the preview while the user decides
	t.mu.Lock()
	if t.current != nil && t.current.controller != nil && !t.current.controller.Paused() {
		t.pauseToggleLocked()
	}
	t.mu.Unlock()

	msg := fmt.Sprintf(`
	Delete?

	Title: %s
	Album: %s
	Artist: %s

	%s`,
		track.Title,
		track.Album,
		track.Artist,
		track.Path,
	)

	deleteModal = tview.NewModal().
		SetText(msg).
		AddButtons([]string{"Delete", "Cancel"}).
		SetDoneFunc(func(buttonIndex int, buttonLabel string) {
			if buttonLabel == "Delete" {
				if err := t.deleteTrack(ctx); err != nil {
					log.WithError(err).Error("could not delete track")
				}
			} else {
				// resume whatever we paused for the prompt
				t.mu.Lock()
				if t.current != nil && t.current.controller != nil && t.current.controller.Paused() {
					t.pauseToggleLocked()
				}
				t.mu.Unlock()
			}
			app.SetRoot(pages, true).SetFocus(t.trackList)
		})

	app.SetRoot(deleteModal, false).SetFocus(deleteModal)
}

// deleteTrack removes the currently playing track, shrinks the list and cache
// together, and continues with the following track (wrapping at the end).
func (t *TrackPage) deleteTrack(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.current == nil {
		return fmt.Errorf("no track currently playing")
	}

	track := t.current.track
	row := t.currentRowLocked()
	if row < 1 {
		return fmt.Errorf("track %q is no longer in the list", track.Path)
	}
	log.WithField("track", track).Debug("deleting track")

	// stop playback before removing the file: the decoder may still hold a
	// handle on it (notably on windows).
	t.stopLocked()

	deleteErr := t.shelf.DeleteTrack(ctx, &track)
	if deleteErr != nil {
		// The file is still on disk; put playback back so a failed delete does
		// not silently stop the UI, keeping list and playback consistent.
		if resumeErr := t.selectRowLocked(row); resumeErr != nil {
			log.WithError(resumeErr).Error("could not resume playback after failed delete")
		}
		t.notify("could not delete track %q: %s", trackLabel(track), deleteErr)
		return deleteErr
	}

	// shrink cache and table by exactly the same entry
	t.tracks = append(t.tracks[:row-1], t.tracks[row:]...)
	t.trackList.RemoveRow(row)

	log.WithFields(log.Fields{"track": track}).Info("deleted track")

	if len(t.tracks) == 0 {
		t.welcome()
		return nil
	}

	// the track that followed the deleted one now sits on the same row
	nextRow := row
	if nextRow > len(t.tracks) {
		nextRow = 1
	}

	return t.selectRowLocked(nextRow)
}

// handle key input while a track is playing
func (t *TrackPage) currentlyPlayingInputCapture(event *tcell.EventKey) *tcell.EventKey {
	ctx := context.Background()

	switch event.Key() {
	case tcell.KeyESC:
		t.stopCurrentlyPlaying()
		t.welcome()
	case tcell.KeyLeft:
		t.useController(func(c player.AudioController) {
			if err := c.SeekBackward(); err != nil {
				log.WithError(err).Error("problem seeking backward")
			}
		})
	case tcell.KeyRight:
		t.useController(func(c player.AudioController) {
			if err := c.SeekForward(); err != nil {
				log.WithError(err).Error("problem seeking forward")
			}
		})
	case tcell.KeyDelete:
		t.confirmDelete(ctx, playing)
		return event
	case tcell.KeyRune:
		// attempt to use rune as string
		s := string(event.Rune())
		switch s {
		// key - playing
		// shift+key - hovered
		case "0":
			t.SetScore(Score00)
		case ")":
			t.SetScore(Score05)
		case "1":
			t.SetScore(Score10)
		case "!":
			t.SetScore(Score15)
		case "2":
			t.SetScore(Score20)
		case "@":
			t.SetScore(Score25)
		case "3":
			t.SetScore(Score30)
		case "#":
			t.SetScore(Score35)
		case "4":
			t.SetScore(Score40)
		case "$":
			t.SetScore(Score45)
		case "5":
			t.SetScore(Score50)
		case "d":
			t.describe(playing)
		case "e":
			t.edit(playing)
		case " ":
			t.pauseToggle()
		case "=":
			// IDEA: flash the label
			t.useController(func(c player.AudioController) { c.VolumeUp() })
		case "-":
			t.useController(func(c player.AudioController) { c.VolumeDown() })
		case "S":
			t.shuffleToggle()
		case "+":
			t.useController(func(c player.AudioController) { c.SpeedUp() })
		case "_":
			t.useController(func(c player.AudioController) { c.SpeedDown() })
		case "]":
			t.skip(1)
		case "[":
			t.skip(-1)
		case "?":
			log.Trace("switching to help page")
			pages.SwitchToPage("help")
		case "q":
			app.Stop()
		}
	}
	return event
}

func (t *TrackPage) shuffleToggle() {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.shuffle = !t.shuffle
	log.WithField("enabled", t.shuffle).Debug("toggling shuffle")

	if t.shuffle {
		t.statusBox.SetCell(0, 0, tview.NewTableCell(shuffleIconOn+" Shuffle: On"))
	} else {
		t.statusBox.SetCellSimple(0, 0, "")
	}
}

func (t *TrackPage) pauseToggle() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pauseToggleLocked()
}

func (t *TrackPage) pauseToggleLocked() {
	if t.current == nil || t.current.controller == nil {
		log.Debug("cannot pause, nothing currently playing")
		return
	}

	log.Debug("toggling pause on currently playing track")
	t.current.controller.PauseToggle()

	row := t.currentRowLocked()
	if row <= 0 {
		log.Debug("nothing currently playing, done toggling pause")
		return
	}

	if t.current.controller.Paused() {
		t.setTrackRowStyle(row, theme.SecondaryTextColor, trackIconPausedText)
	} else {
		t.setTrackRowStyle(row, theme.TertiaryTextColor, trackIconPlayingText)
	}
}

// useController runs fn against the current controller, if there is one.
func (t *TrackPage) useController(fn func(player.AudioController)) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.current == nil || t.current.controller == nil {
		return
	}
	fn(t.current.controller)
}

// cellConfirmed is called when a user presses enter on a selected cell.
func (t *TrackPage) cellChosen(row, column int) {
	// clear any lingering log messages.
	// TODO: maybe fire this off at an interval later
	if t.logBox != nil {
		t.logBox.Clear()
	}

	if row == 0 {
		log.Info("please select a track")
		return
	}

	log.Tracef("selecting row %d column %d", row, column)

	t.mu.Lock()
	defer t.mu.Unlock()

	if err := t.selectRowLocked(row); err != nil {
		log.WithError(err).Warn("could not play selected row")
	}
}

// selectRow starts playback of the 1-based table row. The previous track is
// always stopped and released first.
func (t *TrackPage) selectRow(row int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.selectRowLocked(row)
}

func (t *TrackPage) selectRowLocked(row int) error {
	if row < 1 || row > len(t.tracks) {
		return fmt.Errorf("row out of range %d, length %d", row, len(t.tracks))
	}

	track := t.tracks[row-1]

	// Stop and release whatever was playing before anything new starts, so two
	// controllers can never be audible at the same time.
	t.stopLocked()

	t.gen++
	gen := t.gen
	t.current = &playback{track: track, row: row, gen: gen}

	// set currently playing row style
	t.setTrackRowStyle(row, theme.TertiaryTextColor, trackIconPlayingText)
	t.showNowPlaying(track)

	controller, err := t.player.Play(track, false)
	if err != nil {
		log.WithError(err).WithField("track", track).Error("could not play track")
		t.current = nil
		t.setTrackRowStyle(row, theme.PrimaryTextColor, trackIconEmptyText)
		if t.playStateBox != nil {
			t.playStateBox.Clear()
		}
		t.notify("could not play track %q: %s", trackLabel(track), err)
		return err
	}

	t.current.controller = controller
	t.trackList.Select(row, 0)

	return nil
}

// setTrackRowStyle sets the style of a track row. Used for selection, pausing,
// unpausing, etc.
func (t *TrackPage) setTrackRowStyle(row int, color tcell.Color, statusColumnText string) {
	if row <= 0 || t.trackList == nil {
		return
	}

	t.trackList.GetCell(row, columnStatus).SetText(statusColumnText)
	t.trackList.GetCell(row, columnArtist).SetTextColor(color)
	t.trackList.GetCell(row, columnAlbum).SetTextColor(color)
	t.trackList.GetCell(row, columnTrack).SetTextColor(color)
}

// playTrack plays a specific track by locating it in the cache. Callers must
// not already hold t.mu.
func (t *TrackPage) playTrack(track *library.Track) {
	t.mu.Lock()
	defer t.mu.Unlock()

	row := t.rowForPathLocked(track.Path)
	if row < 1 {
		log.WithField("track", track).Warn("could not locate track to play")
		return
	}
	if err := t.selectRowLocked(row); err != nil {
		log.WithError(err).Error("could not play track")
	}
}

// audioPlaying is a loop that checks on currently playing track
// progress
func (t *TrackPage) audioPlaying(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			log.Debug("context done")
			return
		default:
			t.checkCurrentlyPlaying()
			time.Sleep(checkAudioMillis * time.Millisecond)
		}
	}
}

// snapshot returns the controller and identity of the current playback.
func (t *TrackPage) snapshot() (player.AudioController, library.Track, uint64, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.current == nil || t.current.controller == nil {
		return nil, library.Track{}, 0, false
	}
	return t.current.controller, t.current.track, t.current.gen, true
}

func (t *TrackPage) stopCurrentlyPlaying() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopLocked()
}

// stopLocked clears the current playback and releases its controller. The
// generation is bumped so any completion watcher that was watching the stopped
// playback is now stale and may not advance the list.
func (t *TrackPage) stopLocked() {
	if t.current == nil {
		return
	}

	cur := t.current
	t.current = nil
	t.gen++

	log.WithField("row", cur.row).Debug("stopping currently playing track")

	if cur.controller != nil {
		cur.controller.Stop()
	}

	t.setTrackRowStyle(cur.row, theme.PrimaryTextColor, trackIconEmptyText)
}

// if audio is playing, update status, if stopped, clear
func (t *TrackPage) checkCurrentlyPlaying() {
	controller, track, gen, ok := t.snapshot()
	if !ok {
		return
	}

	ps, err := controller.PlayState()
	if err != nil {
		log.WithError(err).Error("could not get audio play state")
		return
	}

	// Apply the update and any natural-end transition under the same lock and
	// only if this exact playback is still current. A skip that happened while
	// we were reading the play state therefore wins, and only one of the two
	// (this completion or the skip) can ever move the playlist.
	fn := func() {
		t.mu.Lock()
		defer t.mu.Unlock()

		if t.current == nil || t.current.gen != gen {
			log.WithField("gen", gen).Debug("ignoring stale play state update")
			return
		}

		t.updatePlayState(ps, &track)

		if ps.Finished {
			log.WithField("gen", gen).Debug("track has finished playing")
			t.finishPlaybackLocked(gen)
		}
	}

	t.dispatch(fn)
}

// dispatch runs fn on the tview UI goroutine when an application is running.
// It is only used from the background progress goroutine; UI-originated
// handlers call their state transitions directly.
func (t *TrackPage) dispatch(fn func()) {
	if app == nil {
		fn()
		return
	}
	app.QueueUpdateDraw(fn)
}

// finishPlayback handles a natural end of track. gen identifies which playback
// finished; if the user already skipped or stopped in the meantime the stamp no
// longer matches and this becomes a no-op.
func (t *TrackPage) finishPlayback(gen uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.finishPlaybackLocked(gen)
}

func (t *TrackPage) finishPlaybackLocked(gen uint64) {
	if t.current == nil || t.current.gen != gen {
		log.WithField("gen", gen).Debug("ignoring stale track completion")
		return
	}

	if err := t.skipLocked(1); err != nil {
		log.WithError(err).Error("could not advance to next track after completion")
		t.stopLocked()
	}
}

// skip skips forward/backward on the playlist. count can be negative to go backward.
func (t *TrackPage) skip(count int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.skipLocked(count); err != nil {
		log.WithError(err).Error("could not skip track")
	}
}

func (t *TrackPage) skipLocked(count int) error {
	if len(t.tracks) == 0 {
		t.stopLocked()
		return nil
	}

	base := 0
	if t.current != nil {
		base = t.currentRowLocked()
	}

	var nextRow int
	// if shuffling, choose one at random
	if t.shuffle {
		nextRow = rand.Intn(len(t.tracks)) + 1
	} else {
		nextRow = base + count
		// wrap around in both directions, keeping the row inside the list
		if nextRow <= 0 {
			nextRow = len(t.tracks)
		}
		if nextRow > len(t.tracks) {
			nextRow = 1
		}
	}

	log.WithFields(log.Fields{
		"currentlyPlayingRow": base,
		"nextRow":             nextRow,
		"totalTracks":         len(t.tracks),
		"skip":                count,
	}).Debug("skipping to next track")

	return t.selectRowLocked(nextRow)
}

func (t *TrackPage) updatePlayState(ps player.PlayState, track *library.Track) {
	percentageComplete := int(ps.Progress * 100)

	log.WithFields(log.Fields{
		"progress": ps.Progress,
		"position": ps.Position,
		"volume":   ps.Volume,
		"speed":    ps.Speed,
		"track":    track.Title,
	}).Trace("play state update")

	// keep the identity columns in step with the track (e.g. after an edit)
	t.showNowPlaying(*track)

	t.playStateBox.SetCell(0, 2, tview.NewTableCell("Progress"))
	t.playStateBox.SetCell(0, 3, &tview.TableCell{Text: fmt.Sprintf("%s %d%%", ps.Position, percentageComplete), Color: theme.TertiaryTextColor})
	t.playStateBox.SetCell(1, 2, tview.NewTableCell("Volume"))
	t.playStateBox.SetCell(1, 3, &tview.TableCell{Text: ps.Volume, Color: theme.TertiaryTextColor})
	t.playStateBox.SetCell(2, 2, tview.NewTableCell("Speed"))
	t.playStateBox.SetCell(2, 3, &tview.TableCell{Text: ps.Speed, Color: theme.TertiaryTextColor})
}

// showNowPlaying fills the track columns immediately when a track is selected,
// so the panel always names the same track as the highlighted row even before
// the first progress tick arrives.
func (t *TrackPage) showNowPlaying(track library.Track) {
	if t.playStateBox == nil {
		return
	}
	t.playStateBox.SetCell(0, 0, tview.NewTableCell("Title"))
	t.playStateBox.SetCell(0, 1, &tview.TableCell{Text: track.Title, Color: theme.TertiaryTextColor})
	t.playStateBox.SetCell(1, 0, tview.NewTableCell("Album"))
	t.playStateBox.SetCell(1, 1, &tview.TableCell{Text: track.Album, Color: theme.TertiaryTextColor})
	t.playStateBox.SetCell(2, 0, tview.NewTableCell("Artist"))
	t.playStateBox.SetCell(2, 1, &tview.TableCell{Text: track.Artist, Color: theme.TertiaryTextColor})
}

func (t *TrackPage) welcome() {
	t.playStateBox.Clear().
		SetCell(0, 0, tview.NewTableCell("grump")).
		SetCell(0, 1, &tview.TableCell{Text: fmt.Sprintf("%s", build.Version), Color: theme.TitleColor, NotSelectable: true}).
		SetCell(1, 0, tview.NewTableCell("files scanned")).
		SetCell(1, 1, &tview.TableCell{Text: fmt.Sprintf("%d", len(t.tracks)), Color: theme.SecondaryTextColor, NotSelectable: true}).
		SetCell(2, 0, tview.NewTableCell("for help, press")).
		SetCell(2, 1, &tview.TableCell{Text: "?", Color: theme.TertiaryTextColor, NotSelectable: true})
}

func (t *TrackPage) trackColumns(table *tview.Table) {
	table.
		SetCell(0, columnStatus, &tview.TableCell{Text: trackIconEmptyText, Color: theme.TitleColor, NotSelectable: true}).
		SetCell(0, columnArtist, &tview.TableCell{Text: "Artist", Color: theme.TitleColor, NotSelectable: true}).
		SetCell(0, columnAlbum, &tview.TableCell{Text: "Album", Color: theme.TitleColor, NotSelectable: true}).
		SetCell(0, columnTrack, &tview.TableCell{Text: "Title", Color: theme.TitleColor, NotSelectable: true}).
		SetCell(0, columnRating, &tview.TableCell{Text: "Rating", Color: theme.TitleColor, NotSelectable: true})
}

// SetScore writes the rating of the currently playing track back to the shelf.
// The UI and in-memory cache are only changed once the shelf accepted the
// write; on failure the displayed rating stays equal to what is on disk.
func (t *TrackPage) SetScore(score string) {
	if err := t.setScore(score); err != nil {
		log.WithError(err).Error("could not set score")
	}
}

func (t *TrackPage) setScore(score string) error {
	ctx := context.Background()

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.current == nil {
		return fmt.Errorf("no track currently playing")
	}

	log.WithFields(log.Fields{"score": score}).Debug("setting score")

	prev := t.current.track
	updated := prev
	updated.Rating = Rating(score)
	row := t.currentRowLocked()

	if _, err := t.shelf.SaveTrack(ctx, &prev, &updated); err != nil {
		// Do not touch the cache or the row: what the list shows must match
		// what is still on disk.
		t.notify("could not set rating for %q: %s", trackLabel(prev), err)
		return err
	}

	t.current.track = updated
	if row > 0 {
		t.tracks[row-1] = updated
		t.trackCell(t.trackList, row, updated)
		t.setTrackRowStyle(row, theme.TertiaryTextColor, trackIconPlayingText)
	}

	return nil
}

// currentRowLocked resolves the row currently occupied by the playing track.
// Deletions shift rows, so the stored row is verified against the cache first.
func (t *TrackPage) currentRowLocked() int {
	if t.current == nil {
		return 0
	}

	if row := t.current.row; row >= 1 && row <= len(t.tracks) && sameTrack(t.tracks[row-1], t.current.track) {
		return row
	}

	row := t.rowForPathLocked(t.current.track.Path)
	if row > 0 {
		t.current.row = row
	}
	return row
}

func (t *TrackPage) rowForPathLocked(path string) int {
	for i, track := range t.tracks {
		if sameTrack(track, library.Track{Path: path}) {
			return i + 1
		}
	}
	return 0
}

// sameTrack compares identity of two tracks without relying on row numbers.
func sameTrack(a, b library.Track) bool {
	if a.Path != "" || b.Path != "" {
		return a.Path == b.Path
	}
	return a.Title == b.Title && a.Album == b.Album && a.Artist == b.Artist
}

func trackLabel(track library.Track) string {
	if track.Title != "" {
		return track.Title
	}
	return track.Path
}

func (t *TrackPage) notify(format string, args ...interface{}) {
	// logrus is wired to the status bar (see ui.setupLoggers), so a warning is
	// both recorded and visible to the user.
	log.Warnf(format, args...)
}

func (t *TrackPage) trackCell(table *tview.Table, row int, track library.Track) {
	title := track.Title

	// use path if title is empty
	if track.Title == "" {
		title = track.Path
	}

	scoreText := Score(track.Rating)
	scoreColor := ScoreColor(scoreText)

	table.
		SetCell(row, columnStatus, &tview.TableCell{Text: trackIconEmptyText, Color: theme.PrimaryTextColor}).
		SetCell(row, columnArtist, &tview.TableCell{Text: track.Artist, Color: theme.PrimaryTextColor, Expansion: 4, MaxWidth: 8}).
		SetCell(row, columnAlbum, &tview.TableCell{Text: track.Album, Color: theme.PrimaryTextColor, Expansion: 4, MaxWidth: 8}).
		SetCell(row, columnTrack, &tview.TableCell{Text: title, Color: theme.PrimaryTextColor, Expansion: 10, MaxWidth: 8}).
		SetCell(row, columnRating, &tview.TableCell{Text: scoreText, Color: scoreColor})
}
