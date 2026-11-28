package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/arixbit/xiaomu-desktop/internal/httpx"
)

const (
	// refreshTimeout bounds one address refresh so a stuck callback cannot
	// block every waiting segment request.
	refreshTimeout = 15 * time.Second
)

// refreshCooldown keeps an upstream that rejects even the freshly issued
// address from triggering a new refresh on every segment; requests fail
// explicitly during the cooldown and a later retry refreshes again. It is a
// variable so tests can shorten it.
var refreshCooldown = 2 * time.Second

// errSessionRemoved makes a removed playback session fail its remaining body
// writes instead of feeding stale bytes to a player that already switched away.
var errSessionRemoved = errors.New("proxy: playback session removed")

// SessionConfig configures an isolated loopback stream endpoint (/s/<id>/<filename>)
// with its own headers, optional range-prefetch acceleration and URL refresh callback.
type SessionConfig struct {
	URL      string
	Headers  map[string]string
	Filename string
	Prefetch bool
	Refresh  func(ctx context.Context) (string, map[string]string, error)
}

type sessionHeadersKey struct{}

// refreshCall is one in-flight address refresh shared by every request of the
// session that hits an auth failure at the same time. Its fields are written
// once before done is closed, so waiters read them without holding the lock.
type refreshCall struct {
	done    chan struct{}
	ok      bool
	target  string
	headers map[string]string
}

type proxySession struct {
	mu        sync.RWMutex
	targetURL string
	headers   map[string]string
	filename  string
	prefetch  bool
	refresh   func(ctx context.Context) (string, map[string]string, error)

	// onRefresh runs after a successful address refresh, outside mu, so the
	// cached playlists of this session are dropped before the next request can
	// read them.
	onRefresh func()

	// refreshing is the refresh call currently in flight, if any. Concurrent
	// requests wait on it instead of hitting the refresh callback again.
	refreshing *refreshCall
	// lastRefreshAttempt throttles repeated refreshes while upstream keeps
	// rejecting, so a fresh address that is still refused fails fast.
	lastRefreshAttempt time.Time

	ctx     context.Context
	cancel  context.CancelFunc
	removed atomic.Bool
}

// RegisterSession mounts a dedicated local route that keeps its own headers and
// preserves the filename extension.
func (p *Proxy) RegisterSession(cfg SessionConfig) (id, localURL string) {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	id = hex.EncodeToString(raw[:])

	name := sanitizeFilename(cfg.Filename, cfg.URL)
	s := &proxySession{
		targetURL: strings.TrimSpace(cfg.URL),
		headers:   clone(cfg.Headers),
		filename:  name,
		prefetch:  cfg.Prefetch,
		refresh:   cfg.Refresh,
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.onRefresh = func() {
		p.mu.Lock()
		p.invalidatePlaylistsLocked("s:" + id + "|")
		p.invalidatePlaylistsLocked("u:" + id + "|")
		p.mu.Unlock()
	}
	p.mu.Lock()
	if p.sessions == nil {
		p.sessions = map[string]*proxySession{}
	}
	p.sessions[id] = s
	p.mu.Unlock()
	return id, p.base + "/s/" + id + "/" + url.PathEscape(name)
}

// RemoveSession unmounts a registered session and stops everything it still
// has in flight upstream.
func (p *Proxy) RemoveSession(id string) {
	if id == "" {
		return
	}
	p.mu.Lock()
	s := p.sessions[id]
	delete(p.sessions, id)
	p.invalidatePlaylistsLocked("s:" + id + "|")
	p.invalidatePlaylistsLocked("u:" + id + "|")
	p.mu.Unlock()
	if s != nil {
		s.close()
	}
}

func (s *proxySession) close() {
	s.removed.Store(true)
	s.cancel()
}

func (p *Proxy) session(id string) (*proxySession, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	s, ok := p.sessions[id]
	return s, ok
}

func (s *proxySession) active() bool {
	return !s.removed.Load()
}

// snapshot returns the URL and headers as one consistent pair. A refresh
// replaces both under the same write lock, so no request can observe a new
// address combined with the headers of the old one.
func (s *proxySession) snapshot() (target string, headers map[string]string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.targetURL, clone(s.headers)
}

// bind derives a request context that is also canceled when the session is
// removed, so in-flight upstream reads stop as soon as playback switches away.
func (s *proxySession) bind(ctx context.Context) (context.Context, func()) {
	merged, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	return merged, func() {
		stop()
		cancel()
	}
}

// sessionWriter refuses body bytes once the session has been removed, so data
// that was already fetched is never handed to an invalidated playback.
type sessionWriter struct {
	http.ResponseWriter
	sess *proxySession
}

func (w sessionWriter) Write(b []byte) (int, error) {
	if !w.sess.active() {
		return 0, errSessionRemoved
	}
	return w.ResponseWriter.Write(b)
}

func (w sessionWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func isAuthStatus(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}

// tryRefresh replaces the session address and headers after upstream rejects
// staleTarget with 401/403. Requests that were sent with an address another
// request already replaced reuse the new pair without refreshing again, and a
// refresh already in flight is shared by every concurrent caller.
func (s *proxySession) tryRefresh(ctx context.Context, staleTarget string) (string, map[string]string, bool) {
	if s.refresh == nil || !s.active() {
		return "", nil, false
	}
	s.mu.Lock()
	if !s.active() {
		s.mu.Unlock()
		return "", nil, false
	}
	if cur := s.targetURL; cur != staleTarget {
		t, h := cur, clone(s.headers)
		s.mu.Unlock()
		return t, h, true
	}
	if call := s.refreshing; call != nil {
		s.mu.Unlock()
		return s.waitRefresh(ctx, call)
	}
	if !s.lastRefreshAttempt.IsZero() && time.Since(s.lastRefreshAttempt) < refreshCooldown {
		// Upstream keeps rejecting even after a refresh; fail this request
		// explicitly instead of issuing another refresh per segment.
		s.mu.Unlock()
		return "", nil, false
	}
	call := &refreshCall{done: make(chan struct{})}
	s.refreshing = call
	refresh := s.refresh
	s.mu.Unlock()

	// Run the callback on the session lifetime, not on the first caller's
	// request, so one canceled segment never fails the refresh for everyone.
	// The starter waits on the result like every other caller, so a player
	// that disconnects mid-refresh does not leak a blocked goroutine.
	go s.runRefresh(call, refresh)
	return s.waitRefresh(ctx, call)
}

// waitRefresh blocks until the shared refresh call settles or this caller's
// request (or the whole session) goes away.
func (s *proxySession) waitRefresh(ctx context.Context, call *refreshCall) (string, map[string]string, bool) {
	select {
	case <-call.done:
	case <-ctx.Done():
		return "", nil, false
	case <-s.ctx.Done():
		return "", nil, false
	}
	if !call.ok {
		return "", nil, false
	}
	return call.target, clone(call.headers), true
}

func (s *proxySession) runRefresh(call *refreshCall, refresh func(context.Context) (string, map[string]string, error)) {
	refreshCtx, cancelRefresh := context.WithTimeout(s.ctx, refreshTimeout)
	newURL, newHeaders, err := refresh(refreshCtx)
	cancelRefresh()

	s.mu.Lock()
	ok := err == nil && strings.TrimSpace(newURL) != ""
	if ok {
		s.targetURL = strings.TrimSpace(newURL)
		if newHeaders != nil {
			s.headers = clone(newHeaders)
		}
		call.target = s.targetURL
		call.headers = clone(s.headers)
	}
	call.ok = ok
	s.refreshing = nil
	// The cooldown runs from the end of the attempt, so a slow refresh does
	// not let the next rejected segment start a second one immediately.
	s.lastRefreshAttempt = time.Now()
	s.mu.Unlock()

	if ok && s.onRefresh != nil {
		// Drop this session's cached playlists before any waiter is released,
		// so no request can still be handed the old segment addresses.
		s.onRefresh()
	}
	close(call.done)
}

func (p *Proxy) serveSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	// Path format: /s/<id>/<filename> or /s/<id>/sub?url=<encoded>
	rest := strings.TrimPrefix(r.URL.Path, "/s/")
	id, tail, ok := strings.Cut(rest, "/")
	if !ok || id == "" {
		http.NotFound(w, r)
		return
	}
	sess, found := p.session(id)
	if !found || !sess.active() {
		http.NotFound(w, r)
		return
	}
	ctx, release := sess.bind(r.Context())
	defer release()
	w = sessionWriter{ResponseWriter: w, sess: sess}

	target, headers := sess.snapshot()
	isSub := tail == "sub"
	if isSub {
		target = r.URL.Query().Get("url")
	}
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		http.Error(w, "url must be http or https", http.StatusBadRequest)
		return
	}

	isPreview := isPreviewRequest(r)
	reqLimit := time.Duration(0)
	if isPreview {
		reqLimit = previewIdleTimeout
	}
	cacheKey := "s:" + id + "|" + target
	if r.Method == http.MethodGet {
		if cached, ok := p.cachedPlaylist(cacheKey); ok {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, cached)
			return
		}
	}

	isHLSPath := playlist("", u.Path) || playlist("", sess.filename)
	if r.Method == http.MethodGet && sess.prefetch && !isSub && !isHLSPath && !isPreview {
		if p.servePrefetch(w, r, sess, ctx, target, headers) {
			return
		}
		// Prefetch may have refreshed the address before falling back; the
		// direct path must use whatever pair the session holds now.
		if !sess.active() {
			http.NotFound(w, r)
			return
		}
		target, headers = sess.snapshot()
	}

	resp, err := p.doSessionRequestWithTimeout(ctx, r.Method, target, headers, r.Header.Get("Range"), isHLSPath, reqLimit)
	if err != nil {
		if !sess.active() {
			http.NotFound(w, r)
			return
		}
		if errors.Is(err, context.Canceled) {
			return
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if !isSub && isAuthStatus(resp.StatusCode) {
		if newURL, newHdr, refreshed := sess.tryRefresh(ctx, target); refreshed && sess.active() {
			httpx.DrainAndClose(resp.Body)
			if !sess.active() {
				http.NotFound(w, r)
				return
			}
			resp, err = p.doSessionRequestWithTimeout(ctx, r.Method, newURL, newHdr, r.Header.Get("Range"), isHLSPath, reqLimit)
			if err != nil {
				if !sess.active() {
					http.NotFound(w, r)
					return
				}
				if errors.Is(err, context.Canceled) {
					return
				}
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			headers = newHdr
			target = newURL
			cacheKey = "s:" + id + "|" + newURL
		} else if !sess.active() {
			httpx.DrainAndClose(resp.Body)
			http.NotFound(w, r)
			return
		}
	}
	defer httpx.DrainAndClose(resp.Body)
	if !sess.active() {
		http.NotFound(w, r)
		return
	}

	base := u
	if resp.Request != nil && resp.Request.URL != nil {
		base = resp.Request.URL
	}
	if r.Method == http.MethodHead {
		copyMediaHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		copyMediaHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return
	}
	wrapSub := func(raw string) string {
		return p.base + "/s/" + id + "/sub?url=" + url.QueryEscape(raw)
	}
	if playlist(resp.Header.Get("Content-Type"), base.Path) {
		p.writeSessionPlaylist(w, resp, base.String(), cacheKey, headers, wrapSub, ctx, reqLimit)
		return
	}
	buf := make([]byte, 64)
	n, readErr := io.ReadFull(resp.Body, buf)
	if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		http.Error(w, readErr.Error(), http.StatusBadGateway)
		return
	}
	if n > 0 && bytes.HasPrefix(bytes.TrimSpace(buf[:n]), []byte("#EXTM3U")) {
		if resp.StatusCode == http.StatusPartialContent {
			p.writeSessionPlaylist(w, resp, base.String(), cacheKey, headers, wrapSub, ctx, reqLimit)
			return
		}
		restBody, _, err := httpx.ReadLimit(resp.Body, resp.ContentLength, playlistLimit)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		body := append(append([]byte{}, buf[:n]...), restBody...)
		p.writeRewrittenWith(w, base.String(), cacheKey, body, wrapSub)
		return
	}
	copyMediaHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if n > 0 {
		_, _ = w.Write(buf[:n])
	}
	rc := http.NewResponseController(w)
	if resp.Header.Get("Content-Length") == "" && rc.Flush() == nil {
		copyFlushing(w, resp.Body, rc)
		return
	}
	_, _ = io.Copy(w, resp.Body)
}

func (p *Proxy) doSessionRequest(ctx context.Context, method, target string, headers map[string]string, rangeHdr string, isHLS bool) (*http.Response, error) {
	return p.doSessionRequestWithTimeout(ctx, method, target, headers, rangeHdr, isHLS, 0)
}

func (p *Proxy) doSessionRequestWithTimeout(ctx context.Context, method, target string, headers map[string]string, rangeHdr string, isHLS bool, timeoutLimit time.Duration) (*http.Response, error) {
	reqCtx := context.WithValue(ctx, sessionHeadersKey{}, headers)
	req, err := http.NewRequestWithContext(reqCtx, method, target, nil)
	if err != nil {
		return nil, err
	}
	applyMap(req, headers)
	if rangeHdr != "" && !isHLS {
		req.Header.Set("Range", rangeHdr)
	}
	return p.doWithTimeout(req, timeoutLimit)
}

func (p *Proxy) writeSessionPlaylist(w http.ResponseWriter, resp *http.Response, playlistURL, cacheKey string, headers map[string]string, wrap func(string) string, ctx context.Context, timeoutLimit time.Duration) {
	if resp.StatusCode == http.StatusPartialContent {
		reqCtx := context.WithValue(ctx, sessionHeadersKey{}, headers)
		req := resp.Request.Clone(reqCtx)
		req.Header.Del("Range")
		applyMap(req, headers)
		httpx.DrainAndClose(resp.Body)
		full, err := p.doWithTimeout(req, timeoutLimit)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer httpx.DrainAndClose(full.Body)
		if full.StatusCode != http.StatusOK {
			http.Error(w, "upstream did not return a complete playlist", http.StatusBadGateway)
			return
		}
		resp = full
		playlistURL = full.Request.URL.String()
	}
	body, _, err := httpx.ReadLimit(resp.Body, resp.ContentLength, playlistLimit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	p.writeRewrittenWith(w, playlistURL, cacheKey, body, wrap)
}

func (p *Proxy) writeRewrittenWith(w http.ResponseWriter, playlistURL, cacheKey string, body []byte, wrap func(string) string) {
	if !bytes.HasPrefix(bytes.TrimSpace(body), []byte("#EXTM3U")) {
		http.Error(w, "upstream returned a page instead of an HLS playlist", http.StatusBadGateway)
		return
	}
	out := rewriteM3U8(string(body), playlistURL, wrap)
	p.storePlaylist(cacheKey, out, body)
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, out)
}

func applyMap(req *http.Request, headers map[string]string) {
	for k, v := range headers {
		if v == "" || strings.EqualFold(k, "Host") {
			continue
		}
		req.Header.Set(k, v)
	}
}

func sanitizeFilename(filename, rawURL string) string {
	name := strings.TrimSpace(filename)
	if name == "" {
		if u, err := url.Parse(rawURL); err == nil {
			name = path.Base(u.Path)
		}
	}
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == "/" {
		return "stream.mp4"
	}
	return name
}
