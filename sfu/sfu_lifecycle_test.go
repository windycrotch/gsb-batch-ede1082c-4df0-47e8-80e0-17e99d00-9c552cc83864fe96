package sfu

import (
	"strconv"
	"sync"

	"atomirex.com/umbrella/razor"
)

// fakeClient is a controllable RemoteClient used to exercise SFU lifecycle
// logic without bringing up real WebRTC peer connections. Every mutating call is
// recorded behind a mutex so tests can assert on forwarding state from other
// goroutines.
type fakeClient struct {
	BaseClient

	mu sync.Mutex

	aborted bool

	// umbrella ids of incoming tracks currently being forwarded *to* this client
	outgoing map[string]bool

	addCount  int
	stopCount int

	// failOnCreate, when set, makes the client abort immediately after the SFU
	// creates it, simulating a relay that fails to establish its connection.
	failOnCreate bool

	// asyncStop makes stop() non-terminal: it records the request but leaves
	// IsAborted() false until finishStop() is called, mirroring a real client whose
	// processing loop takes time to drain after being asked to stop.
	asyncStop bool
}

func newFakeClient(label string) *fakeClient {
	return &fakeClient{
		BaseClient: BaseClient{label: label, logger: razor.NewLogger(razor.LoggingLevelOff, false)},
		outgoing:   make(map[string]bool),
	}
}

func (f *fakeClient) IsAborted() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.aborted
}

// finishStop completes an asynchronous stop, as a real client's loop would once
// it has drained and closed its transports.
func (f *fakeClient) finishStop() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.aborted = true
}

func (f *fakeClient) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.stopCount++
	if !f.asyncStop {
		f.aborted = true
	}
}

func (f *fakeClient) AddOutgoingTracksForIncomingTrack(t *incomingTrack) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.aborted {
		return
	}

	// Record the raw add even if already present, mirroring how the production
	// client handler keys its outgoing map (a duplicate is a no-op there too).
	if !f.outgoing[t.UmbrellaID()] {
		f.outgoing[t.UmbrellaID()] = true
	}
	f.addCount++
}

func (f *fakeClient) RemoveOutgoingTracksForIncomingTrack(t *incomingTrack) {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(f.outgoing, t.UmbrellaID())
}

func (f *fakeClient) RequestEvalState() {
	// No state to record for the lifecycle assertions; the interface requires it.
}

func (f *fakeClient) getStatus() *SFUStatusClient {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]*TrackDescriptor, 0, len(f.outgoing))
	for id := range f.outgoing {
		out = append(out, &TrackDescriptor{UmbrellaId: id})
	}

	return &SFUStatusClient{Label: f.label, OutgoingTracks: out}
}

// --- inspection helpers (tests only) ---

func (f *fakeClient) hasOutgoing(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.outgoing[id]
}

func (f *fakeClient) outgoingCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.outgoing)
}

// fakeFactory hands out scripted fake relay clients keyed by trunk url. It keeps
// every instance it creates in creation order so tests can drive connection
// failures and observe reconnection creating a fresh instance.
type fakeFactory struct {
	mu sync.Mutex

	byURL       map[string][]*fakeClient
	failURLs    map[string]bool
	asyncURLs   map[string]bool
	createCount map[string]int
}

func newFakeFactory() *fakeFactory {
	return &fakeFactory{
		byURL:       make(map[string][]*fakeClient),
		failURLs:    make(map[string]bool),
		asyncURLs:   make(map[string]bool),
		createCount: make(map[string]int),
	}
}

func (ff *fakeFactory) failURL(url string) {
	ff.mu.Lock()
	defer ff.mu.Unlock()

	ff.failURLs[url] = true
}

// asyncStopURL makes every client created for url stop asynchronously, so it
// remains in the stopping state until the test explicitly finishes it.
func (ff *fakeFactory) asyncStopURL(url string) {
	ff.mu.Lock()
	defer ff.mu.Unlock()

	ff.asyncURLs[url] = true
}

func (ff *fakeFactory) instances(url string) []*fakeClient {
	ff.mu.Lock()
	defer ff.mu.Unlock()

	cp := make([]*fakeClient, len(ff.byURL[url]))
	copy(cp, ff.byURL[url])
	return cp
}

func (ff *fakeFactory) totalCreated(url string) int {
	ff.mu.Lock()
	defer ff.mu.Unlock()

	return ff.createCount[url]
}

func (ff *fakeFactory) NewClient(params *RemoteClientParameters) RemoteClient {
	ff.mu.Lock()
	url := params.trunkurl
	fail := ff.failURLs[url]
	async := ff.asyncURLs[url]
	ff.createCount[url]++
	idx := ff.createCount[url]
	ff.mu.Unlock()

	f := newFakeClient("fake-" + url + "-" + strconv.Itoa(idx))
	f.failOnCreate = fail
	f.asyncStop = async
	if fail {
		// Simulate an immediate connection/establishment failure.
		f.aborted = true
	}

	ff.mu.Lock()
	ff.byURL[url] = append(ff.byURL[url], f)
	ff.mu.Unlock()

	return f
}
