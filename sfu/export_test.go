package sfu

// This file bridges package-internal SFU state to the white-box tests in the
// same package. It is only compiled during `go test` (the _test.go suffix), so
// none of these accessors are part of the production build.

// testSnapshot is the test-facing view of an internal SFU state snapshot.
type testSnapshot struct {
	serverStates  map[string]serverLifecycle
	serverClients map[string]RemoteClient
	clients       []RemoteClient
	tracks        map[string]*incomingTrack
}

func (s *Sfu) inspectServers() *testSnapshot {
	snap := s.internalSnapshot()
	return &testSnapshot{
		serverStates:  snap.serverStates,
		serverClients: snap.serverClients,
		clients:       snap.clients,
		tracks:        snap.tracks,
	}
}

func (s *Sfu) clientCount() int {
	return len(s.internalSnapshot().clients)
}

func (s *Sfu) trackInstance(umbrellaID string) (*incomingTrack, bool) {
	t, ok := s.internalSnapshot().tracks[umbrellaID]
	return t, ok
}
