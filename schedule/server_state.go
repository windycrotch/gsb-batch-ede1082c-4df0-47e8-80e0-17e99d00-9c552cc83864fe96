package schedule

import (
	"github.com/LogicalOverflow/music-sync/comm"
	"github.com/LogicalOverflow/music-sync/metadata"
	"github.com/LogicalOverflow/music-sync/playback"
	"github.com/LogicalOverflow/music-sync/timing"
	"sync"
	"time"
)

type serverState struct {
	sender comm.MessageSender

	lyricsProvider   metadata.LyricsProvider
	metadataProvider metadata.Provider

	playlist *playback.Playlist
	volume   float64

	newestSong *comm.NewSongInfo

	pauses []*comm.PauseInfo
	// pausesMutex guards pauses, newestSong and volume. It ensures the state,
	// which is resent to newly subscribed clients, is always consistent with
	// the current playback position.
	pausesMutex sync.RWMutex
}

// sendVolume resends the current volume to s. ss.pausesMutex must be held.
func (ss *serverState) sendVolume(s comm.MessageSender) {
	s.SendMessage(&comm.SetVolumeRequest{Volume: ss.volume})
}

// sendNewestSong resends the newest song to s. ss.pausesMutex must be held.
func (ss *serverState) sendNewestSong(s comm.MessageSender) {
	if ss.newestSong != nil {
		s.SendMessage(ss.newestSong)
	}
}

// sendPauses resends all pauses, which still affect playback, to s.
// ss.pausesMutex must be held.
func (ss *serverState) sendPauses(s comm.MessageSender) {
	for _, p := range ss.pauses {
		s.SendMessage(p)
	}
}

func (ss *serverState) createClientHandler() func(comm.Channel, comm.MessageSender) {
	return func(c comm.Channel, s comm.MessageSender) {
		// hold the lock while resending, so the client receives one consistent
		// snapshot: first the volume, then the current song, last the pauses
		ss.pausesMutex.RLock()
		defer ss.pausesMutex.RUnlock()
		switch c {
		case comm.Channel_AUDIO:
			ss.sendVolume(s)
		case comm.Channel_META:
			ss.sendVolume(s)
			ss.sendNewestSong(s)
			ss.sendPauses(s)
		}
	}
}

func toWireLyrics(lyrics []metadata.LyricsLine) []*comm.NewSongInfo_SongLyricsLine {
	wireLyrics := make([]*comm.NewSongInfo_SongLyricsLine, len(lyrics))
	for i, l := range lyrics {
		wireLine := make([]*comm.NewSongInfo_SongLyricsAtom, len(l))
		for j, a := range l {
			wireLine[j] = &comm.NewSongInfo_SongLyricsAtom{
				Timestamp: a.Timestamp,
				Caption:   a.Caption,
			}
		}
		wireLyrics[i] = &comm.NewSongInfo_SongLyricsLine{Atoms: wireLine}
	}
	return wireLyrics
}

func (ss *serverState) createNewSongHandler() func(uint64, string, int64) {
	return func(startSampleIndex uint64, filename string, songLength int64) {
		lyrics := ss.lyricsProvider.CollectLyrics(filename)
		wireLyrics := toWireLyrics(lyrics)

		md := ss.metadataProvider.CollectMetadata(filename)

		song := &comm.NewSongInfo{
			FirstSampleOfSongIndex: startSampleIndex,
			SongFileName:           filename,
			SongLength:             songLength,
			Lyrics:                 wireLyrics,
			Metadata: &comm.NewSongInfo_SongMetadata{
				Title:  md.Title,
				Artist: md.Artist,
				Album:  md.Album,
			},
		}

		ss.pausesMutex.Lock()
		defer ss.pausesMutex.Unlock()

		ss.newestSong = song
		// drop all pauses the jump to this song made irrelevant, so they are
		// never resent to clients subscribing from now on
		ss.removeOldPausesLocked()

		if err := ss.sender.SendMessage(ss.newestSong); err != nil {
			logger.Warnf("failed to send new song info to all clients: %v", err)
		}
	}
}

func (ss *serverState) createPauseToggleHandler() func(bool, uint64) {
	return func(playing bool, sample uint64) {
		pause := &comm.PauseInfo{
			Playing:           playing,
			ToggleSampleIndex: sample,
		}

		ss.pausesMutex.Lock()
		defer ss.pausesMutex.Unlock()

		ss.insertPauseLocked(pause)
		ss.removeOldPausesLocked()

		if err := ss.sender.SendMessage(pause); err != nil {
			logger.Warnf("failed to send pause info to all clients: %v", err)
		}
	}
}

// insertPauseLocked inserts pause into ss.pauses, keeping the pauses ordered by
// their toggle sample index, even if pause toggles arrive out of order.
// ss.pausesMutex must be held.
func (ss *serverState) insertPauseLocked(pause *comm.PauseInfo) {
	index := len(ss.pauses)
	for 0 < index && pause.ToggleSampleIndex < ss.pauses[index-1].ToggleSampleIndex {
		index--
	}
	ss.pauses = append(ss.pauses, nil)
	copy(ss.pauses[index+1:], ss.pauses[index:])
	ss.pauses[index] = pause
}

func (ss *serverState) removablePauses() int {
	ss.pausesMutex.Lock()
	defer ss.pausesMutex.Unlock()
	return ss.removablePausesLocked()
}

// removablePausesLocked returns the number of pauses at the start of ss.pauses,
// which no longer affect the current or any future playback.
// ss.pausesMutex must be held.
func (ss *serverState) removablePausesLocked() int {
	if ss.newestSong == nil {
		return 0
	}

	passed := 0
	for i, p := range ss.pauses {
		inPast := ss.newestSong.FirstSampleOfSongIndex < p.ToggleSampleIndex
		if !inPast && p.Playing {
			passed = i
		} else if inPast {
			break
		}
	}
	return passed
}

func (ss *serverState) removeOldPauses() {
	ss.pausesMutex.Lock()
	defer ss.pausesMutex.Unlock()
	ss.removeOldPausesLocked()
}

// removeOldPausesLocked removes all pauses, which no longer affect the current
// or any future playback. ss.pausesMutex must be held.
func (ss *serverState) removeOldPausesLocked() {
	removable := ss.removablePausesLocked()
	if 0 < removable {
		remaining := make([]*comm.PauseInfo, len(ss.pauses)-removable)
		copy(remaining, ss.pauses[removable:])
		ss.pauses = remaining
	}
}

func (ss *serverState) streamMusic() {
	time.Sleep(StreamStartDelay)
	start := timing.GetSyncedTime() + int64(StreamDelay/time.Nanosecond)
	index := int64(0)
	for range time.Tick(StreamChunkTime) {
		low := make([]float64, StreamChunkSize)
		high := make([]float64, StreamChunkSize)

		firstSampleIndex := ss.playlist.Fill(low, high)

		go ss.sender.SendMessage(&comm.QueueChunkRequest{
			StartTime:        start + int64(index)*int64(StreamChunkTime/time.Nanosecond),
			ChunkId:          index,
			SampleLow:        low,
			SampleHigh:       high,
			FirstSampleIndex: firstSampleIndex,
		})
		go ss.sender.SendMessage(&comm.ChunkInfo{
			StartTime:        start + int64(index)*int64(StreamChunkTime/time.Nanosecond),
			FirstSampleIndex: firstSampleIndex,
			ChunkSize:        uint64(StreamChunkSize),
		})
		index++
	}
}
