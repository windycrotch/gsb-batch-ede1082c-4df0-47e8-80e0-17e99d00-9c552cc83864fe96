package sfu

import (
	"strconv"
	"sync"
	"testing"
	"time"

	"atomirex.com/umbrella/razor"
)

// testSfu builds an SFU backed by the fake factory with a fast reap interval so
// convergence does not make the suite slow.
func testSfu(t *testing.T, ff *fakeFactory) *Sfu {
	t.Helper()

	logger := razor.NewLogger(razor.LoggingLevelOff, false)
	s := NewSfu(
		logger,
		40000, 40100, nil,
		withRemoteClientFactory(ff),
		withReapInterval(20*time.Millisecond),
	)

	t.Cleanup(func() {
		s.Close()
	})

	return s
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}

	t.Fatalf("condition not met within %s", timeout)
}

func makeTrack(umbrellaID string, owner RemoteClient) *incomingTrack {
	return &incomingTrack{
		descriptor: &TrackDescriptor{UmbrellaId: umbrellaID, Kind: TrackKind_Video},
		owner:      owner,
	}
}

// registeredClient is a thin helper to register a watching client synchronously
// through the real SFU command path and wait until it is present.
func registerClient(t *testing.T, s *Sfu, f *fakeClient) {
	t.Helper()

	s.handler.Send(sfuAddClient, &sfuCommandMessage{client: f})
	waitFor(t, time.Second, func() bool {
		for _, c := range s.inspectServers().clients {
			if c == f {
				return true
			}
		}
		return false
	})
}

func unregisterClient(t *testing.T, s *Sfu, f *fakeClient) {
	t.Helper()

	s.handler.Send(sfuRemoveClient, &sfuCommandMessage{client: f})
	waitFor(t, time.Second, func() bool {
		for _, c := range s.inspectServers().clients {
			if c == f {
				return false
			}
		}
		return true
	})
}

func serverState(s *Sfu, url string) (serverLifecycle, bool) {
	snap := s.inspectServers()
	st, ok := snap.serverStates[url]
	return st, ok
}

func contains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Relay server lifecycle
// ---------------------------------------------------------------------------

func TestServerSet_AddReportsOnlyReadyConnections(t *testing.T) {
	ff := newFakeFactory()
	s := testSfu(t, ff)
	url := "wss://relay.example/wsb"

	// Before any readiness notification the connection is still connecting and
	// must not be reported as a running server.
	s.SetCurrentServers(&CurrentServers{Servers: []string{url}})

	waitFor(t, time.Second, func() bool { return ff.totalCreated(url) == 1 })

	if got := s.GetCurrentServers().Servers; len(got) != 0 {
		t.Fatalf("connecting server must not be reported, got %v", got)
	}

	// Once the client reports its transport is ready it becomes observable.
	f := ff.instances(url)[0]
	s.notifyServerReady(url, f)
	waitFor(t, time.Second, func() bool {
		return contains(s.GetCurrentServers().Servers, url)
	})
}

func TestServerSet_DuplicateSubmissionDoesNotReconnect(t *testing.T) {
	ff := newFakeFactory()
	s := testSfu(t, ff)
	url := "wss://relay.example/wsb"

	for i := 0; i < 5; i++ {
		s.SetCurrentServers(&CurrentServers{Servers: []string{url}})
	}

	waitFor(t, time.Second, func() bool { return ff.totalCreated(url) == 1 })

	// Give the reaper a few cycles to prove it never creates a second connection.
	time.Sleep(100 * time.Millisecond)

	if got := ff.totalCreated(url); got != 1 {
		t.Fatalf("expected exactly one connection, got %d", got)
	}
}

func TestServerSet_RemovedServerClosesAndDisappears(t *testing.T) {
	ff := newFakeFactory()
	url := "wss://relay.example/wsb"
	ff.asyncStopURL(url) // closing takes time, like a real connection
	s := testSfu(t, ff)

	s.SetCurrentServers(&CurrentServers{Servers: []string{url}})
	waitFor(t, time.Second, func() bool { return ff.totalCreated(url) == 1 })
	f := ff.instances(url)[0]
	s.notifyServerReady(url, f)
	waitFor(t, time.Second, func() bool {
		return contains(s.GetCurrentServers().Servers, url)
	})

	// Submit an empty intended set: the connection must be asked to stop and
	// disappear from the observable list even before its loop fully terminates.
	s.SetCurrentServers(&CurrentServers{Servers: []string{}})

	waitFor(t, time.Second, func() bool { return f.stopCount >= 1 })
	waitFor(t, time.Second, func() bool {
		return !contains(s.GetCurrentServers().Servers, url)
	})

	// The entry is still present internally in the stopping state (the loop has
	// not reported termination), guarding against a duplicate connection.
	waitFor(t, time.Second, func() bool {
		st, ok := serverState(s, url)
		return ok && st == serverStopping
	})

	// Re-adding the url while the old connection is still closing must not create
	// a second connection.
	s.SetCurrentServers(&CurrentServers{Servers: []string{url}})
	time.Sleep(80 * time.Millisecond)
	if got := ff.totalCreated(url); got != 1 {
		t.Fatalf("stopping entry must block a duplicate connection, got %d creates", got)
	}

	// Only once the old connection reports full termination is it replaced by a
	// fresh connection for the still-intended url.
	f.finishStop()
	s.notifyServerTerminated(url, f)
	waitFor(t, time.Second, func() bool { return ff.totalCreated(url) == 2 })
	if ff.instances(url)[1] == f {
		t.Fatal("replacement must be a new client instance")
	}
}

func TestServerSet_TerminationOfIntendedServerReconnects(t *testing.T) {
	ff := newFakeFactory()
	s := testSfu(t, ff)
	url := "wss://relay.example/wsb"

	s.SetCurrentServers(&CurrentServers{Servers: []string{url}})
	waitFor(t, time.Second, func() bool { return ff.totalCreated(url) == 1 })
	first := ff.instances(url)[0]
	s.notifyServerReady(url, first)
	waitFor(t, time.Second, func() bool {
		return contains(s.GetCurrentServers().Servers, url)
	})

	// The relay dies on its own while still intended: a new connection must be
	// created and the dead one must no longer be reported.
	s.notifyServerTerminated(url, first)

	waitFor(t, time.Second, func() bool { return ff.totalCreated(url) == 2 })
	second := ff.instances(url)[1]
	if second == first {
		t.Fatal("reconnection must create a new client instance")
	}

	// Dead server must be absent until the replacement becomes ready.
	waitFor(t, time.Second, func() bool {
		return !contains(s.GetCurrentServers().Servers, url)
	})

	s.notifyServerReady(url, second)
	waitFor(t, time.Second, func() bool {
		return contains(s.GetCurrentServers().Servers, url)
	})
}

func TestServerSet_StaleTerminationForReusedURLIgnored(t *testing.T) {
	ff := newFakeFactory()
	s := testSfu(t, ff)
	url := "wss://relay.example/wsb"

	s.SetCurrentServers(&CurrentServers{Servers: []string{url}})
	waitFor(t, time.Second, func() bool { return ff.totalCreated(url) == 1 })
	first := ff.instances(url)[0]
	s.notifyServerTerminated(url, first)
	waitFor(t, time.Second, func() bool { return ff.totalCreated(url) == 2 })
	second := ff.instances(url)[1]
	s.notifyServerReady(url, second)
	waitFor(t, time.Second, func() bool {
		return contains(s.GetCurrentServers().Servers, url)
	})

	// A late termination from the dead first generation must not tear down the
	// current second generation.
	s.notifyServerTerminated(url, first)
	time.Sleep(50 * time.Millisecond)

	if got := ff.totalCreated(url); got != 2 {
		t.Fatalf("stale termination must not trigger another reconnect, got %d", got)
	}
	if !contains(s.GetCurrentServers().Servers, url) {
		t.Fatal("current generation must remain running after stale termination")
	}
}

func TestServerSet_FailedConnectNeverReportedAndRetried(t *testing.T) {
	ff := newFakeFactory()
	url := "wss://relay.example/fail"
	ff.failURL(url)
	s := testSfu(t, ff)

	s.SetCurrentServers(&CurrentServers{Servers: []string{url}})
	waitFor(t, time.Second, func() bool { return ff.totalCreated(url) >= 1 })

	// The failed (aborted) connecting entry must never appear in /servers, and the
	// periodic reaper must drop the dead entry then keep retrying because the url
	// remains intended.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if contains(s.GetCurrentServers().Servers, url) {
			t.Fatal("failed connection must never be reported as running")
		}
		if contains(s.GetStatus().Servers, url) {
			t.Fatal("failed connection must never appear in /status servers")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if ff.totalCreated(url) < 2 {
		t.Fatalf("expected reaper retries for a still-intended failed server, got %d", ff.totalCreated(url))
	}
}

// ---------------------------------------------------------------------------
// Track lifecycle
// ---------------------------------------------------------------------------

func TestTrack_AddThenRemoveConverges(t *testing.T) {
	ff := newFakeFactory()
	s := testSfu(t, ff)

	a := newFakeClient("a")
	b := newFakeClient("b")
	registerClient(t, s, a)
	registerClient(t, s, b)

	track := makeTrack("UMB-1", nil)
	s.handler.Send(sfuAddOutgoingTracksForIncomingTrack, &sfuCommandMessage{intrack: track})

	waitFor(t, time.Second, func() bool {
		return a.hasOutgoing("UMB-1") && b.hasOutgoing("UMB-1")
	})

	waitFor(t, time.Second, func() bool {
		st := s.GetStatus()
		return len(st.RelayingTracks) == 1 && st.RelayingTracks[0].UmbrellaId == "UMB-1"
	})

	// Stop the track: it must leave the relay set and every client must drop it.
	s.removeOutgoingTracksForIncomingTrack(track)
	waitFor(t, time.Second, func() bool { return len(s.GetStatus().RelayingTracks) == 0 })
	waitFor(t, time.Second, func() bool {
		return a.outgoingCount() == 0 && b.outgoingCount() == 0
	})
}

func TestTrack_DuplicateAddCountedOnce(t *testing.T) {
	ff := newFakeFactory()
	s := testSfu(t, ff)
	a := newFakeClient("a")
	registerClient(t, s, a)

	track := makeTrack("UMB-DUP", nil)
	for i := 0; i < 10; i++ {
		s.handler.Send(sfuAddOutgoingTracksForIncomingTrack, &sfuCommandMessage{intrack: track})
	}

	waitFor(t, time.Second, func() bool { return len(s.GetStatus().RelayingTracks) == 1 })
	time.Sleep(50 * time.Millisecond)

	if len(s.GetStatus().RelayingTracks) != 1 {
		t.Fatal("same track instance must be counted once")
	}
	if a.addCount != 1 {
		t.Fatalf("client should receive one add, got %d", a.addCount)
	}
}

func TestTrack_LateRemoveOfOldInstanceDoesNotRemoveNew(t *testing.T) {
	ff := newFakeFactory()
	s := testSfu(t, ff)
	a := newFakeClient("a")
	registerClient(t, s, a)

	id := "UMB-REUSE"
	old := makeTrack(id, nil)
	newTrack := makeTrack(id, nil)

	s.handler.Send(sfuAddOutgoingTracksForIncomingTrack, &sfuCommandMessage{intrack: old})
	waitFor(t, time.Second, func() bool { return len(s.GetStatus().RelayingTracks) == 1 })

	// New session reuses the umbrella id.
	s.handler.Send(sfuAddOutgoingTracksForIncomingTrack, &sfuCommandMessage{intrack: newTrack})
	waitFor(t, time.Second, func() bool {
		cur, ok := s.trackInstance(id)
		return ok && cur == newTrack
	})

	// A stale remove for the old instance must be a no-op.
	s.removeOutgoingTracksForIncomingTrack(old)
	time.Sleep(50 * time.Millisecond)
	if _, ok := s.trackInstance(id); !ok {
		t.Fatal("stale remove of superseded track instance must not remove the new track")
	}
	if !a.hasOutgoing(id) {
		t.Fatal("newer track must still be forwarded")
	}

	// Removing the current instance works.
	s.removeOutgoingTracksForIncomingTrack(newTrack)
	waitFor(t, time.Second, func() bool { return len(s.GetStatus().RelayingTracks) == 0 })
}

// ---------------------------------------------------------------------------
// Client lifecycle
// ---------------------------------------------------------------------------

func TestClient_DisconnectWithdrawsItsTracks(t *testing.T) {
	ff := newFakeFactory()
	s := testSfu(t, ff)

	publisher := newFakeClient("publisher")
	watcher := newFakeClient("watcher")
	registerClient(t, s, publisher)
	registerClient(t, s, watcher)

	track := makeTrack("UMB-C1", publisher)
	s.handler.Send(sfuAddOutgoingTracksForIncomingTrack, &sfuCommandMessage{intrack: track})
	waitFor(t, time.Second, func() bool { return watcher.hasOutgoing("UMB-C1") })

	// Publisher leaves: its track must leave the relay set and stop being
	// forwarded to remaining watchers.
	unregisterClient(t, s, publisher)

	waitFor(t, time.Second, func() bool { return len(s.GetStatus().RelayingTracks) == 0 })
	waitFor(t, time.Second, func() bool { return !watcher.hasOutgoing("UMB-C1") })

	// The publisher must no longer be enumerated.
	for _, c := range s.GetStatus().Clients {
		if c.Label == "publisher" {
			t.Fatal("disconnected client still enumerated in status")
		}
	}
}

func TestClient_RemoveIsIdempotent(t *testing.T) {
	ff := newFakeFactory()
	s := testSfu(t, ff)
	a := newFakeClient("a")
	registerClient(t, s, a)

	track := makeTrack("UMB-IDEM", a)
	s.handler.Send(sfuAddOutgoingTracksForIncomingTrack, &sfuCommandMessage{intrack: track})
	waitFor(t, time.Second, func() bool { return len(s.GetStatus().RelayingTracks) == 1 })

	for i := 0; i < 5; i++ {
		s.handler.Send(sfuRemoveClient, &sfuCommandMessage{client: a})
	}
	waitFor(t, time.Second, func() bool { return s.clientCount() == 0 })
	time.Sleep(50 * time.Millisecond)

	if len(s.GetStatus().RelayingTracks) != 0 {
		t.Fatal("idempotent remove must still withdraw the client's tracks once")
	}
	if s.clientCount() != 0 {
		t.Fatal("client must be removed exactly once")
	}
}

func TestClient_ReconnectIsFreshSession(t *testing.T) {
	ff := newFakeFactory()
	s := testSfu(t, ff)

	// First session publishes a track then disconnects.
	first := newFakeClient("reconnect")
	registerClient(t, s, first)
	oldTrack := makeTrack("UMB-OLD", first)
	s.handler.Send(sfuAddOutgoingTracksForIncomingTrack, &sfuCommandMessage{intrack: oldTrack})
	waitFor(t, time.Second, func() bool { return len(s.GetStatus().RelayingTracks) == 1 })
	unregisterClient(t, s, first)
	waitFor(t, time.Second, func() bool { return len(s.GetStatus().RelayingTracks) == 0 })

	// A new session (new instance) reconnects and must start with an empty relay
	// set; the old session's tracks must not be resurrected.
	second := newFakeClient("reconnect")
	registerClient(t, s, second)
	time.Sleep(50 * time.Millisecond)

	if len(s.GetStatus().RelayingTracks) != 0 {
		t.Fatal("new session must not inherit the old session's relay state")
	}
	if second.outgoingCount() != 0 {
		t.Fatal("new session should have no outgoing tracks until one is published")
	}

	// A late removal from the old session cannot affect current state.
	s.removeOutgoingTracksForIncomingTrack(oldTrack)
	time.Sleep(50 * time.Millisecond)
	if s.clientCount() != 1 || s.inspectServers().clients[0] != second {
		t.Fatal("only the new session should be registered")
	}
}

// ---------------------------------------------------------------------------
// Concurrency: interleave clients, tracks, and server changes
// ---------------------------------------------------------------------------

func TestConcurrent_InterleavedLifecycleConverges(t *testing.T) {
	ff := newFakeFactory()
	urls := []string{"wss://a/wsb", "wss://b/wsb", "wss://c/wsb"}
	for _, u := range urls {
		ff.asyncStopURL(u) // closing takes time, like a real connection
	}
	s := testSfu(t, ff)

	const n = 25
	var wg sync.WaitGroup

	// Many watching clients joining and leaving concurrently.
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := newFakeClient("c" + strconv.Itoa(i))
			s.handler.Send(sfuAddClient, &sfuCommandMessage{client: c})
			time.Sleep(time.Duration(i%5) * time.Millisecond)
			s.handler.Send(sfuRemoveClient, &sfuCommandMessage{client: c})
		}(i)
	}

	// Tracks being added and stopped concurrently. Each track gets a unique
	// umbrella id so its add/remove pair is unambiguous; reusing ids across
	// independent lifetimes is covered separately by TestTrack_LateRemoveOfOld...
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := "UMB-" + strconv.Itoa(i)
			owner := newFakeClient("owner" + strconv.Itoa(i))
			track := makeTrack(id, owner)
			s.handler.Send(sfuAddOutgoingTracksForIncomingTrack, &sfuCommandMessage{intrack: track})
			time.Sleep(time.Duration(i%7) * time.Millisecond)
			s.handler.Send(sfuRemoveAllOutgoingTracksForIncomingTrack, &sfuCommandMessage{intrack: track})
		}(i)
	}

	// Server list churning concurrently between two fixed sets. Because the final
	// intended set is explicitly submitted afterwards, its result is deterministic
	// regardless of interleaving.
	fullSet := urls
	partialSet := urls[:2]
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				s.SetCurrentServers(&CurrentServers{Servers: fullSet})
			} else {
				s.SetCurrentServers(&CurrentServers{Servers: partialSet})
			}
		}(i)
	}

	wg.Wait()

	// After all operations settle, every track was removed by its owner.
	waitFor(t, 2*time.Second, func() bool { return len(s.GetStatus().RelayingTracks) == 0 })

	// No registered watching clients remain (all were removed).
	waitFor(t, 2*time.Second, func() bool { return s.clientCount() == 0 })

	// Commit a deterministic final intended set and wait for exactly one live entry
	// per url. A stopping entry still counts (it exists but is not reported running).
	s.SetCurrentServers(&CurrentServers{Servers: urls})
	waitFor(t, 2*time.Second, func() bool {
		return len(s.inspectServers().serverClients) == len(urls)
	})

	snap := s.inspectServers()
	for _, url := range urls {
		entry, ok := snap.serverClients[url]
		if !ok {
			t.Fatalf("intended url %s missing from live server set", url)
		}
		if entry == nil {
			t.Fatalf("nil server entry for %s", url)
		}
		if got := ff.totalCreated(url); got < 1 {
			t.Fatalf("expected at least one connection for intended %s", url)
		}
	}
}

func TestConcurrent_TrackAndServerStressNoGhosts(t *testing.T) {
	ff := newFakeFactory()
	url := "wss://stress/wsb"
	ff.asyncStopURL(url)
	s := testSfu(t, ff)

	s.SetCurrentServers(&CurrentServers{Servers: []string{url}})
	waitFor(t, time.Second, func() bool { return ff.totalCreated(url) == 1 })

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Repeatedly add/remove the relay while a track churns.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				s.SetCurrentServers(&CurrentServers{Servers: []string{url}})
				s.SetCurrentServers(&CurrentServers{Servers: []string{}})
				// Throttle alongside the track churner to keep within the bounded
				// command queue capacity.
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		owner := newFakeClient("stress-owner")
		s.handler.Send(sfuAddClient, &sfuCommandMessage{client: owner})
		for {
			select {
			case <-stop:
				s.handler.Send(sfuRemoveClient, &sfuCommandMessage{client: owner})
				return
			default:
				track := makeTrack("UMB-STRESS", owner)
				s.handler.Send(sfuAddOutgoingTracksForIncomingTrack, &sfuCommandMessage{intrack: track})
				s.handler.Send(sfuRemoveAllOutgoingTracksForIncomingTrack, &sfuCommandMessage{intrack: track})
				// Throttle so the bounded command queue (1024) cannot be flooded
				// faster than the SFU goroutine drains it.
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()

	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()

	// Everything must converge: no relaying tracks and no watching clients.
	s.SetCurrentServers(&CurrentServers{Servers: []string{}})
	waitFor(t, 2*time.Second, func() bool { return len(s.GetStatus().RelayingTracks) == 0 })
	waitFor(t, 2*time.Second, func() bool { return s.clientCount() == 0 })

	// Finish every lingering stopping connection, then confirm the observable
	// server list and internal set are fully empty and never report a closing entry.
	for _, f := range ff.instances(url) {
		if !f.IsAborted() {
			f.finishStop()
		}
		s.notifyServerTerminated(url, f)
	}
	waitFor(t, 2*time.Second, func() bool { return len(s.GetCurrentServers().Servers) == 0 })
	waitFor(t, 2*time.Second, func() bool { return len(s.inspectServers().serverClients) == 0 })
}
