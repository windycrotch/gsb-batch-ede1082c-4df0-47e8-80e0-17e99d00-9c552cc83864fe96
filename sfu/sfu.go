package sfu

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"atomirex.com/umbrella/razor"
	"github.com/atomirex/mdns"
	"github.com/gorilla/websocket"
	"github.com/pion/interceptor"
	"github.com/pion/logging"
	"github.com/pion/webrtc/v4"
)

var (
	upgrader = websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}
)

type sfuCommand int

const (
	sfuAddOutgoingTracksForIncomingTrack sfuCommand = iota
	sfuRemoveAllOutgoingTracksForIncomingTrack
	sfuSignalClients
	sfuAddClient
	sfuRemoveClient

	sfuGetCurrentServers
	sfuSetCurrentServers

	sfuGetStatus

	// sfuServerTerminated is sent by a relay (trunking/rtsp) client when its own
	// processing loop has fully stopped, so the SFU can drop the dead connection
	// from its live set and reconcile against the intended server set.
	sfuServerTerminated

	// sfuServerReady is sent by a relay client once its underlying transport has
	// actually connected, which is the point at which it becomes observable as a
	// running server.
	sfuServerReady

	// sfuReapServers is the periodic reconciliation sweep which makes sure the
	// live server set always converges on the intended set even if a termination
	// notification is lost or a connection is still closing.
	sfuReapServers

	// sfuTakeSnapshot is a synchronous point-in-time copy of internal state. It is
	// routed through the SFU goroutine like every other access so callers can
	// observe internals without a data race.
	sfuTakeSnapshot
)

type sfuCommandMessage struct {
	intrack           *incomingTrack
	client            RemoteClient
	SetCurrentServers *CurrentServers

	// serverURL identifies which relay server entry a termination refers to.
	serverURL string
	// serverClient is the exact client instance that terminated, used to ignore
	// stale notifications after a url has been reconnected.
	serverClient RemoteClient

	result *sfuCommandResult
}

type sfuCommandResult struct {
	servers chan *CurrentServers
	status  chan *SFUStatus

	// internal state snapshot.
	snapshot chan *sfuSnapshot
}

// sfuSnapshot is a point-in-time copy of internal SFU state.
type sfuSnapshot struct {
	serverStates  map[string]serverLifecycle
	serverClients map[string]RemoteClient
	clients       []RemoteClient
	tracks        map[string]*incomingTrack
}

// serverLifecycle is the state of a relay connection relative to the SFU.
type serverLifecycle int

const (
	// serverConnecting has been created and is establishing its connection.
	serverConnecting serverLifecycle = iota
	// serverRunning is an established, live connection.
	serverRunning
	// serverStopping has been asked to close and must not be reported as live or
	// reused until its processing loop has actually terminated.
	serverStopping
)

func (l serverLifecycle) String() string {
	switch l {
	case serverConnecting:
		return "connecting"
	case serverRunning:
		return "running"
	case serverStopping:
		return "stopping"
	default:
		return "unknown"
	}
}

// serverEntry tracks one relay connection together with its lifecycle. The SFU
// keeps an entry until the underlying client has genuinely stopped, which keeps
// the observable /servers and /status output honest about what is actually alive.
type serverEntry struct {
	client RemoteClient
	state  serverLifecycle
}

type Sfu struct {
	clients     []RemoteClient
	sfuCommands chan sfuCommandMessage

	peerConnectionFactory PeerConnectionFactory
	remoteClientFactory   RemoteClientFactory

	// UmbrellaID -> track
	localTracks map[string]*incomingTrack // Set of all incoming tracks which are being relayed

	handler *razor.MessageHandler[sfuCommand, sfuCommandMessage]

	intendedServers map[string]bool // This works because strings completely define the spec of the server right now

	// servers only ever holds connections that exist (connecting, running or
	// stopping). It is the source of truth for the observable server list, so it
	// deliberately never represents a purely "intended" server.
	servers map[string]*serverEntry

	// reapInterval is how often the relay set is reconciled against the intended
	// set. Exposed as an option for tests.
	reapInterval time.Duration

	logger *razor.Logger

	loggerPion logging.LeveledLogger

	mdnsConn *mdns.Conn
}

func (s *Sfu) GetStatus() *SFUStatus {
	msg := sfuCommandMessage{result: &sfuCommandResult{
		status: make(chan *SFUStatus, 1),
	}}

	s.handler.Send(sfuGetStatus, &msg)

	return <-msg.result.status
}

func (s *Sfu) GetCurrentServers() *CurrentServers {
	msg := sfuCommandMessage{result: &sfuCommandResult{
		servers: make(chan *CurrentServers, 1),
	}}

	s.handler.Send(sfuGetCurrentServers, &msg)

	return <-msg.result.servers
}

func (s *Sfu) SetCurrentServers(update *CurrentServers) *CurrentServers {
	msg := sfuCommandMessage{
		SetCurrentServers: update,
		result: &sfuCommandResult{
			servers: make(chan *CurrentServers, 1),
		},
	}

	s.handler.Send(sfuSetCurrentServers, &msg)

	return <-msg.result.servers
}

// sfuOption customises an Sfu, primarily so tests can substitute factories and
// speed up the periodic server reconciliation sweep without changing the
// production message handling model.
type sfuOption func(*Sfu)

func withRemoteClientFactory(factory RemoteClientFactory) sfuOption {
	return func(s *Sfu) {
		s.remoteClientFactory = factory
	}
}

func withPeerConnectionFactory(factory PeerConnectionFactory) sfuOption {
	return func(s *Sfu) {
		s.peerConnectionFactory = factory
	}
}

func withReapInterval(interval time.Duration) sfuOption {
	return func(s *Sfu) {
		s.reapInterval = interval
	}
}

func NewSfu(logger *razor.Logger, minPort uint16, maxPort uint16, ip *string, options ...sfuOption) *Sfu {
	loggerPion := logging.NewDefaultLoggerFactory().NewLogger("sfu-ws")
	loggerPion.(*logging.DefaultLeveledLogger).SetLevel(logging.LogLevelError)

	settingEngine := webrtc.SettingEngine{}

	settingEngine.SetEphemeralUDPPortRange(minPort, maxPort)

	if ip != nil {
		settingEngine.SetNAT1To1IPs([]string{*ip}, webrtc.ICECandidateTypeHost)
	}

	m := &webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		panic("Error setting default codecs")
	}

	// Now we know what this is and why . . . . facepalm
	// This is the "default" nack, sr, rr etc. handling for rtcp
	// We can come back to it when it's a problem
	interceptorRegistry := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(m, interceptorRegistry); err != nil {
		panic("Panic setting interceptors")
	}

	webrtcApi := webrtc.NewAPI(webrtc.WithSettingEngine(settingEngine), webrtc.WithMediaEngine(m))

	s := &Sfu{
		sfuCommands:         make(chan sfuCommandMessage, 256),
		remoteClientFactory: &DefaultRemoteClientFactory{},
		peerConnectionFactory: &PionPeerConnectionFactory{
			pcConfig: &webrtc.Configuration{
				ICEServers: []webrtc.ICEServer{
					{
						URLs: []string{"stun:stun.l.google.com:19302"},
					},
				},
			},
			webrtcApi: webrtcApi,
			logger:    logger,
		},
		localTracks:     make(map[string]*incomingTrack),
		intendedServers: make(map[string]bool),
		servers:         make(map[string]*serverEntry),
		reapInterval:    5 * time.Second,
		logger:          logger,
		loggerPion:      loggerPion,
	}

	for _, option := range options {
		option(s)
	}

	s.handler = razor.NewMessageHandler(logger, "sfu", 1024, func(what sfuCommand, payload *sfuCommandMessage) bool {
		shouldSignalClients := false

		switch what {
		case sfuAddClient:
			s.addClient(payload.client)
			shouldSignalClients = true
		case sfuRemoveClient:
			s.removeClient(payload.client)
			shouldSignalClients = true
		case sfuAddOutgoingTracksForIncomingTrack:
			shouldSignalClients = s.addIncomingTrack(payload.intrack)
		case sfuRemoveAllOutgoingTracksForIncomingTrack:
			shouldSignalClients = s.removeIncomingTrack(payload.intrack)
		case sfuServerTerminated:
			s.handleServerTerminated(payload.serverURL, payload.serverClient)
		case sfuServerReady:
			s.handleServerReady(payload.serverURL, payload.serverClient)
		case sfuReapServers:
			// Re-arm the periodic sweep before reconciling so a long reconcile can
			// never leave the SFU without a safety net.
			s.handler.Timeout(sfuReapServers, nil, s.reapInterval)
			s.evaluateServers()
		case sfuSignalClients:
			shouldSignalClients = true
		case sfuGetStatus:
			payload.result.status <- s.buildStatus()
		case sfuTakeSnapshot:
			snap := &sfuSnapshot{
				serverStates:  make(map[string]serverLifecycle, len(s.servers)),
				serverClients: make(map[string]RemoteClient, len(s.servers)),
				tracks:        make(map[string]*incomingTrack, len(s.localTracks)),
			}
			for url, entry := range s.servers {
				snap.serverStates[url] = entry.state
				snap.serverClients[url] = entry.client
			}
			snap.clients = append(snap.clients, s.clients...)
			for id, t := range s.localTracks {
				snap.tracks[id] = t
			}
			payload.result.snapshot <- snap
		case sfuGetCurrentServers:
			payload.result.servers <- s.currentServers()
		case sfuSetCurrentServers:
			// "intended" servers model, then regularly evaluate, so setup/teardown repeatedly is ok
			mentioned := make(map[string]bool)
			for _, t := range payload.SetCurrentServers.Servers {
				mentioned[t] = true
			}

			// Overwrite the intended set with exactly what the client sent, then
			// reconcile. Idempotent: resubmitting the same list changes nothing and
			// never creates duplicate connections.
			s.intendedServers = mentioned

			s.evaluateServers()

			shouldSignalClients = true

			// Report the connections that actually exist and are live, never the
			// intended set, so a failed connect/close cannot be mistaken for success.
			payload.result.servers <- s.currentServers()
		}

		if shouldSignalClients {
			s.signalClients()
		}

		return true
	})

	s.handler.Loop(func() {
		// The loop only ends when Close() aborts the handler (e.g. tests or an
		// orderly process shutdown). Log rather than panic so shutdown is clean.
		logger.Info("sfu", "SFU message handler terminated")
	})

	// Periodic reconciliation backstop. All real state transitions are driven by
	// explicit messages; this only guarantees convergence if one is lost or a
	// connection is still in the process of closing.
	s.handler.Timeout(sfuReapServers, nil, s.reapInterval)

	return s
}

// Close stops the SFU's processing loop. It is primarily used by tests and
// orderly shutdown; production currently runs for the lifetime of the process.
// Safe to call more than once because the underlying handler ignores work once
// aborted.
func (s *Sfu) Close() {
	s.handler.Abort()
}

// internalSnapshot gathers a point-in-time copy of internal SFU state on the SFU
// goroutine, so any caller (including tests) can observe it without racing the
// single goroutine that owns these structures.
func (s *Sfu) internalSnapshot() *sfuSnapshot {
	ch := make(chan *sfuSnapshot, 1)
	msg := sfuCommandMessage{result: &sfuCommandResult{snapshot: ch}}

	if !s.handler.Send(sfuTakeSnapshot, &msg) {
		return &sfuSnapshot{
			serverStates:  map[string]serverLifecycle{},
			serverClients: map[string]RemoteClient{},
			tracks:        map[string]*incomingTrack{},
		}
	}

	return <-ch
}

// addClient registers a watching client once. Repeated registrations of the same
// client instance (which can happen as the websocket handshake races shutdown)
// are ignored, so a client is never counted twice.
func (s *Sfu) addClient(c RemoteClient) {
	for _, existing := range s.clients {
		if existing == c {
			return
		}
	}

	s.clients = append(s.clients, c)

	// Hand the new client every track currently being relayed.
	for _, t := range s.localTracks {
		c.AddOutgoingTracksForIncomingTrack(t)
	}
}

// removeClient unregisters a client and withdraws every track it contributed.
// Idempotent: removing an already-removed (or never-registered) client is a
// no-op, which makes client/websocket teardown order irrelevant.
func (s *Sfu) removeClient(target RemoteClient) {
	index := -1
	for i, c := range s.clients {
		if c == target {
			index = i
			break
		}
	}

	if index < 0 {
		return
	}

	s.clients = append(s.clients[:index], s.clients[index+1:]...)

	// Withdraw this client's inbound tracks from the relay set. The per-track
	// removal fans out to every remaining client, so they all stop receiving and
	// tear their senders down. Ownership is matched by pointer so a stale remove
	// for a track instance that has already been replaced can do no damage.
	for umbrellaID, t := range s.localTracks {
		if t.owner == target {
			delete(s.localTracks, umbrellaID)
			for _, c := range s.clients {
				c.RemoveOutgoingTracksForIncomingTrack(t)
			}
		}
	}
}

// addIncomingTrack registers a track for relay and offers it to every watching
// client. It returns whether clients need to be signalled. The map assignment is
// keyed by umbrella id so the same logical track can never be counted twice.
func (s *Sfu) addIncomingTrack(intrack *incomingTrack) bool {
	if intrack == nil {
		return false
	}

	s.logger.Info("sfu", "adding track: "+intrack.String())

	if existing := s.localTracks[intrack.UmbrellaID()]; existing == intrack {
		// Exact same instance already registered; nothing to do.
		return false
	}

	s.localTracks[intrack.UmbrellaID()] = intrack

	for _, c := range s.clients {
		c.AddOutgoingTracksForIncomingTrack(intrack)
	}

	return true
}

// removeIncomingTrack drops a track from the relay set and tells every client to
// stop forwarding it. It returns whether clients need to be signalled. Removal is
// guarded by pointer identity: only the exact registered instance is removed, so
// a late removal from an old session can never remove a newer track that reused
// the same umbrella id.
func (s *Sfu) removeIncomingTrack(intrack *incomingTrack) bool {
	if intrack == nil {
		return false
	}

	registered, ok := s.localTracks[intrack.UmbrellaID()]
	if !ok || registered != intrack {
		// Already removed, or superseded by a newer track instance. Nothing to do.
		return false
	}

	s.logger.Info("sfu", "removing all outgoing tracks for track: "+intrack.String())

	delete(s.localTracks, intrack.UmbrellaID())

	for _, c := range s.clients {
		c.RemoveOutgoingTracksForIncomingTrack(intrack)
	}

	return true
}

// signalClients asks every live client to re-evaluate its state. Clients that
// have already aborted are skipped so we never block on or enqueue work for a
// connection that is shutting down.
func (s *Sfu) signalClients() {
	s.logger.Verbose("sfu", "SFU should signaling clients")
	s.handler.Cancel(sfuSignalClients)

	for _, c := range s.clients {
		if c.IsAborted() {
			continue
		}

		s.logger.Verbose("sfu", "SFU signaling client "+c.Label())
		c.RequestEvalState()
	}

	s.logger.Verbose("sfu", "SFU finished signaling clients")
}

// currentServers returns the relay connections that actually exist and are not
// merely shutting down or still connecting. Until a connection is established it
// must not be reported as a running server.
func (s *Sfu) currentServers() *CurrentServers {
	result := &CurrentServers{Servers: make([]string, 0)}

	for url, entry := range s.servers {
		if entry.state == serverRunning {
			result.Servers = append(result.Servers, url)
		}
	}

	return result
}

// buildStatus gathers the observable SFU snapshot. Only live relay servers are
// reported, matching /servers, and only currently registered, live clients are
// enumerated, so nothing removed can linger in the output.
func (s *Sfu) buildStatus() *SFUStatus {
	s.logger.Info("sfu", "SFU getting status servers")
	servers := make([]string, 0)
	for url, entry := range s.servers {
		if entry.state == serverRunning {
			servers = append(servers, url)
		}
	}

	s.logger.Info("sfu", "SFU getting status relaying")
	relaying := make([]*TrackDescriptor, 0, len(s.localTracks))
	for _, t := range s.localTracks {
		relaying = append(relaying, t.descriptor)
	}

	s.logger.Info("sfu", "SFU getting status clients")
	clients := make([]*SFUStatusClient, 0, len(s.clients))
	for _, c := range s.clients {
		if c.IsAborted() {
			continue
		}

		s.logger.Info("sfu", "SFU getting status for client "+c.Label())
		clients = append(clients, c.getStatus())
		s.logger.Info("sfu", "SFU received status for client "+c.Label())
	}

	s.logger.Info("sfu", "SFU getting status returning")

	return &SFUStatus{
		RelayingTracks: relaying,
		Servers:        servers,
		Clients:        clients,
	}
}

// handleServerTerminated processes a relay client reporting that its processing
// loop has fully stopped. The entry is dropped only once the connection is
// genuinely gone, after which reconciliation recreates it if the url is still in
// the intended set. A stale notification (url reused by a newer connection) is
// ignored via pointer identity.
func (s *Sfu) handleServerTerminated(url string, terminated RemoteClient) {
	entry, ok := s.servers[url]
	if !ok || entry.client != terminated {
		// Superseded by a newer connection for the same url, or already removed.
		return
	}

	s.logger.Info("sfu", "Relay connection terminated: "+url)
	delete(s.servers, url)

	// If the url is still intended this immediately reconnects; otherwise it
	// stays gone. Either way the observable set converges on reality.
	s.evaluateServers()
}

// handleServerReady marks a relay connection as running once its transport has
// connected. Pointer identity ensures a stale readiness callback from an old
// connection can never promote a newer entry for the same url.
func (s *Sfu) handleServerReady(url string, ready RemoteClient) {
	entry, ok := s.servers[url]
	if !ok || entry.client != ready {
		return
	}

	if entry.state == serverConnecting {
		entry.state = serverRunning
		s.logger.Info("sfu", "Relay connection established: "+url)
	}
}

// evaluateServers reconciles the live relay set (s.servers) against the intended
// set. It is idempotent and safe to call repeatedly:
//   - entries whose client has fully terminated are removed;
//   - entries that dropped out of the intended set are asked to stop and moved to
//     the stopping state rather than being deleted outright, so a closing
//     connection is never reported as running and cannot be duplicated;
//   - intended urls with no entry at all are created once and tracked through
//     connecting -> running, so duplicate submissions never make duplicate
//     connections.
func (s *Sfu) evaluateServers() {
	// Garbage collect fully stopped entries and tear down entries that are no
	// longer intended.
	for url, entry := range s.servers {
		if entry.client.IsAborted() {
			s.logger.Info("sfu", "Reaping fully stopped relay: "+url)
			delete(s.servers, url)
			continue
		}

		if s.intendedServers[url] {
			continue
		}

		if entry.state != serverStopping {
			s.logger.Info("sfu", "Stopping relay removed from intended set: "+url)
			entry.state = serverStopping
			entry.client.stop()
		}
	}

	// Create connections for intended urls that have no entry. An entry in any
	// state (including one still closing) blocks creation, which guarantees a
	// single connection per url and prevents duplicate connects.
	for url := range s.intendedServers {
		if _, exists := s.servers[url]; exists {
			continue
		}

		s.logger.Info("sfu", "Creating relay connection: "+url)

		server := s.remoteClientFactory.NewClient(&RemoteClientParameters{
			logger:   s.logger,
			trunkurl: url,
			s:        s,
		})

		s.servers[url] = &serverEntry{client: server, state: serverConnecting}
	}

	// Connections are promoted connecting -> running only when the client itself
	// reports its transport is ready (handleServerReady). A client that fails to
	// establish aborts and is reaped above on the next sweep, or removed directly
	// by its termination message, so a failed connect can never appear running.
}

// notifyServerReady is called by a relay client from its own goroutine once its
// transport has connected. Safe to call repeatedly or after reconnection, since
// the SFU matches on the exact client instance.
func (s *Sfu) notifyServerReady(url string, client RemoteClient) {
	s.handler.Send(sfuServerReady, &sfuCommandMessage{
		serverURL:    url,
		serverClient: client,
	})
}

// notifyServerTerminated is called by relay clients (trunking websocket and
// rtsp) from their own teardown goroutine once their processing loop has fully
// stopped. It is safe to call more than once and after the url has been
// reconnected, because the SFU matches on the exact client instance.
func (s *Sfu) notifyServerTerminated(url string, client RemoteClient) {
	s.handler.Send(sfuServerTerminated, &sfuCommandMessage{
		serverURL:    url,
		serverClient: client,
	})
}

func (s *Sfu) addTrack(intrack *incomingTrack) {
	s.handler.Send(sfuAddOutgoingTracksForIncomingTrack, &sfuCommandMessage{intrack: intrack})
}

func (s *Sfu) removeOutgoingTracksForIncomingTrack(t *incomingTrack) {
	s.handler.Send(sfuRemoveAllOutgoingTracksForIncomingTrack, &sfuCommandMessage{intrack: t})
}

func (s *Sfu) WebsocketHandler(w http.ResponseWriter, r *http.Request) {
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.logger.Error("sfu", "Failed to upgrade HTTP to Websocket: "+err.Error())
		return
	}

	s.remoteClientFactory.NewClient(&RemoteClientParameters{logger: s.logger, ws: ws, s: s})
}

func (s *Sfu) SetMdnsConn(mdnsConn *mdns.Conn) {
	s.mdnsConn = mdnsConn
}

// Use our own mdns for resolving .local addresses to work around compatibility problems
// If we are in cloud mode this will return an error
// If the host is not found this will return an error
// If the host is found the string returned will contain the IP as a string . . .
func (s *Sfu) mdnsLookup(hostname string) (string, error) {
	if s.mdnsConn == nil {
		return "", fmt.Errorf("attempting to resolve local subnet host while mdns not in use")
	}

	ctx, _ := context.WithTimeout(context.Background(), 1*time.Second)
	_, addr, err := s.mdnsConn.QueryAddr(ctx, hostname)
	if err != nil {
		return "", err
	} else {
		return addr.String(), nil
	}
}
