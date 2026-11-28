package schedule

import (
	"github.com/LogicalOverflow/music-sync/comm"
	"github.com/LogicalOverflow/music-sync/metadata"
	"github.com/LogicalOverflow/music-sync/testutil"
	"github.com/golang/protobuf/proto"
	"github.com/stretchr/testify/assert"
	"sync"
	"testing"
)

type fakeMessageSender struct {
	messages      []proto.Message
	messagesMutex sync.RWMutex
}

func (fms *fakeMessageSender) SendMessage(message proto.Message) error {
	fms.messagesMutex.Lock()
	defer fms.messagesMutex.Unlock()
	if fms.messages == nil {
		fms.messages = []proto.Message{message}
	} else {
		fms.messages = append(fms.messages, message)
	}
	return nil
}

func (fms *fakeMessageSender) Messages() []proto.Message {
	fms.messagesMutex.RLock()
	defer fms.messagesMutex.RUnlock()
	return testutil.CloneMessages(fms.messages)
}

func assertFakeMessageSenderMessages(t *testing.T, fms *fakeMessageSender, expected []proto.Message, name string) {
	actual := fms.Messages()
	assert.Equal(t, expected, actual, "serverState %s send the wrong messages", name)
}

func TestServerState_sendVolume(t *testing.T) {
	for i := 0; i < 16; i++ {
		fms := new(fakeMessageSender)
		ss := &serverState{volume: float64(i)}
		ss.sendVolume(fms)

		assertFakeMessageSenderMessages(t, fms, []proto.Message{&comm.SetVolumeRequest{Volume: float64(i)}}, "sendVolume")
	}
}

func TestServerState_sendNewestSong(t *testing.T) {
	for _, sm := range testSongMessages {
		ss := &serverState{newestSong: sm}
		fms := new(fakeMessageSender)
		ss.sendNewestSong(fms)

		assertFakeMessageSenderMessages(t, fms, []proto.Message{sm}, "sendNewestSong")
	}

	ss := &serverState{}
	fms := new(fakeMessageSender)
	ss.sendNewestSong(fms)
	messages := fms.Messages()
	assert.Zero(t, len(messages), "serverState sendNewest song send a message without newest song being set: %v", messages)
}

func TestServerState_sendPauses(t *testing.T) {
	for _, pms := range testPauseMessages {
		ss := &serverState{pauses: pms}
		fms := new(fakeMessageSender)
		ss.sendPauses(fms)

		expected := make([]proto.Message, len(pms))
		for i, pm := range pms {
			expected[i] = pm
		}

		assertFakeMessageSenderMessages(t, fms, expected, "sendPauses")
	}
}

func TestServerState_removablePauses(t *testing.T) {
	for _, c := range removePauseCases {
		ss := &serverState{pauses: c.pauses, newestSong: &comm.NewSongInfo{FirstSampleOfSongIndex: c.songStartSample}}
		assert.Equal(t, c.removable, ss.removablePauses(), "serverState removablePauses returned incorrect number of removable pauses for case %v", c)
	}
}

func TestServerState_removeOldPauses(t *testing.T) {
	for _, c := range removePauseCases {
		ss := &serverState{pauses: c.pauses, newestSong: &comm.NewSongInfo{FirstSampleOfSongIndex: c.songStartSample}}
		ss.removeOldPauses()
		assert.Equal(t, c.result, ss.pauses, "serverState removeOldPauses resulted with the wrong pauses for case %v", c)
	}
}

func TestToWireLyrics(t *testing.T) {
	for _, c := range toWireLyricsCases {
		actual := toWireLyrics(c.lyrics)
		assert.Equal(t, c.result, actual, "toWireLyrics returned the wrong wire lyrics")
	}
}

func TestServerState_createClientHandler(t *testing.T) {
	volume := 0.25
	song := &comm.NewSongInfo{FirstSampleOfSongIndex: 128, SongFileName: "a-song", SongLength: 64}
	pauses := []*comm.PauseInfo{{Playing: false, ToggleSampleIndex: 132}, {Playing: true, ToggleSampleIndex: 140}}

	ss := &serverState{volume: volume, newestSong: song, pauses: pauses}
	handler := ss.createClientHandler()

	// META subscribers receive the volume, then the current song, then the pauses
	expected := []proto.Message{&comm.SetVolumeRequest{Volume: volume}, song, pauses[0], pauses[1]}
	fms := new(fakeMessageSender)
	handler(comm.Channel_META, fms)
	assertFakeMessageSenderMessages(t, fms, expected, "createClientHandler(META)")

	// AUDIO subscribers only receive the volume
	fmsAudio := new(fakeMessageSender)
	handler(comm.Channel_AUDIO, fmsAudio)
	assertFakeMessageSenderMessages(t, fmsAudio, []proto.Message{&comm.SetVolumeRequest{Volume: volume}}, "createClientHandler(AUDIO)")

	// resubscribing clients receive the same converged snapshot again
	fmsAgain := new(fakeMessageSender)
	handler(comm.Channel_META, fmsAgain)
	assertFakeMessageSenderMessages(t, fmsAgain, expected, "createClientHandler(META) resubscribe")
	assert.Equal(t, pauses, ss.pauses, "serverState createClientHandler modified the pauses")
}

func TestServerState_createNewSongHandler(t *testing.T) {
	fms := new(fakeMessageSender)
	ss := &serverState{
		sender:           fms,
		lyricsProvider:   metadata.GetLyricsProvider(),
		metadataProvider: metadata.GetProvider(),
		pauses: []*comm.PauseInfo{
			{Playing: false, ToggleSampleIndex: 8},
			{Playing: true, ToggleSampleIndex: 16},
		},
	}

	handler := ss.createNewSongHandler()
	handler(128, "a-song", 64)

	if assert.NotNil(t, ss.newestSong, "serverState createNewSongHandler did not set the newest song") {
		assert.Equal(t, uint64(128), ss.newestSong.FirstSampleOfSongIndex, "serverState createNewSongHandler set the wrong song start")
		assert.Equal(t, "a-song", ss.newestSong.SongFileName, "serverState createNewSongHandler set the wrong song filename")
		assert.Equal(t, int64(64), ss.newestSong.SongLength, "serverState createNewSongHandler set the wrong song length")
	}
	assert.Equal(t, []*comm.PauseInfo{{Playing: true, ToggleSampleIndex: 16}}, ss.pauses,
		"serverState createNewSongHandler did not remove the pauses the song jump made irrelevant")
	assertFakeMessageSenderMessages(t, fms, []proto.Message{ss.newestSong}, "createNewSongHandler")
}

func TestServerState_createPauseToggleHandler(t *testing.T) {
	fms := new(fakeMessageSender)
	ss := &serverState{sender: fms, pauses: make([]*comm.PauseInfo, 0)}
	handler := ss.createPauseToggleHandler()

	handler(false, 100)
	handler(true, 200)

	expected := []*comm.PauseInfo{{Playing: false, ToggleSampleIndex: 100}, {Playing: true, ToggleSampleIndex: 200}}
	assert.Equal(t, expected, ss.pauses, "serverState createPauseToggleHandler did not record the pauses")
	assertFakeMessageSenderMessages(t, fms, []proto.Message{expected[0], expected[1]}, "createPauseToggleHandler")

	// a subscriber immediately sees the just toggled pause
	sub := new(fakeMessageSender)
	ss.createClientHandler()(comm.Channel_META, sub)
	assertFakeMessageSenderMessages(t, sub, []proto.Message{
		&comm.SetVolumeRequest{Volume: 0}, expected[0], expected[1],
	}, "createPauseToggleHandler snapshot")
}

func TestServerState_createPauseToggleHandler_outOfOrder(t *testing.T) {
	ss := &serverState{sender: new(fakeMessageSender), pauses: make([]*comm.PauseInfo, 0)}
	handler := ss.createPauseToggleHandler()

	// toggles arriving out of order must still be stored ordered by toggle sample
	handler(true, 200)
	handler(false, 100)

	assert.Equal(t, []*comm.PauseInfo{{Playing: false, ToggleSampleIndex: 100}, {Playing: true, ToggleSampleIndex: 200}}, ss.pauses,
		"serverState createPauseToggleHandler did not order the pauses by toggle sample")
}

func TestServerState_concurrentStateUpdates(t *testing.T) {
	ss := &serverState{
		sender:           new(fakeMessageSender),
		lyricsProvider:   metadata.GetLyricsProvider(),
		metadataProvider: metadata.GetProvider(),
		volume:           0.5,
		pauses:           make([]*comm.PauseInfo, 0),
	}
	pauseHandler := ss.createPauseToggleHandler()
	songHandler := ss.createNewSongHandler()
	clientHandler := ss.createClientHandler()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		i := i
		wg.Add(3)
		go func() { defer wg.Done(); pauseHandler(i%2 == 0, uint64(100+i)) }()
		go func() { defer wg.Done(); songHandler(uint64(1000*(i+1)), "a-song", 64) }()
		go func() { defer wg.Done(); clientHandler(comm.Channel_META, new(fakeMessageSender)) }()
	}
	wg.Wait()

	// after all updates settled, new subscribers receive a consistent snapshot:
	// first the volume, then the newest song, then the pauses ordered by toggle sample
	assertSnapshotConsistent := func(messages []proto.Message) {
		if !assert.NotEmpty(t, messages, "serverState snapshot is empty") {
			return
		}
		assert.Equal(t, &comm.SetVolumeRequest{Volume: 0.5}, messages[0], "serverState snapshot does not start with the volume")
		if !assert.IsType(t, &comm.NewSongInfo{}, messages[1], "serverState snapshot does not continue with the newest song") {
			return
		}
		var lastToggle uint64
		for _, m := range messages[2:] {
			if !assert.IsType(t, &comm.PauseInfo{}, m, "serverState snapshot contains a non-pause message after the song") {
				return
			}
			pause := m.(*comm.PauseInfo)
			assert.LessOrEqual(t, lastToggle, pause.ToggleSampleIndex, "serverState snapshot pauses are not ordered")
			lastToggle = pause.ToggleSampleIndex
		}
	}

	first := new(fakeMessageSender)
	clientHandler(comm.Channel_META, first)
	assertSnapshotConsistent(first.Messages())

	// the state converged: no pauses remain, which a song jump made irrelevant
	assert.Zero(t, ss.removablePauses(), "serverState still has pauses the current song made irrelevant")

	// resubscribing converges to the same snapshot and does not grow the pauses
	pauseCount := len(ss.pauses)
	second := new(fakeMessageSender)
	clientHandler(comm.Channel_META, second)
	assertFakeMessageSenderMessages(t, second, first.Messages(), "createClientHandler(META) reconverged snapshot")
	assert.Equal(t, pauseCount, len(ss.pauses), "serverState pauses grew after resubscribing")
}
