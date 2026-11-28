/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package limiter

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	kbps2bpsMultiplier = 125 // kbps * 125 = bytes/s
	defaultBurstLimit  = 16 * 1024

	// tokenWaitSlice bounds how long a single wait for rate-limiter tokens
	// lasts before the upload window and cancellation state are re-checked.
	tokenWaitSlice = 100 * time.Millisecond
)

// LimitTransport is an http.RoundTripper that rate limits upload requests and
// tracks upload progress.
//
// All mutable state (progress counters and the token bucket) is scoped to a
// single upload and to this transport instance; there is no package-level
// state, so separate transports never interfere. Within one transport, a new
// upload (detected from the request headers) automatically starts from a clean
// state, and Reset can be called explicitly.
type LimitTransport struct {
	transport  http.RoundTripper
	limitRange LimitRange
	filesize   int64
	rateLimit  int

	mu         sync.Mutex
	now        func() time.Time
	state      *uploadState
	readerInit bool
}

// LimitRange describes a daily time window in which rate limiting applies.
//
// The window is interpreted against local wall-clock time. When end occurs
// before start the window spans midnight, e.g. 23:50-00:10. A zero LimitRange
// (either bound unset) means "no window": rate limiting, when configured,
// applies all the time.
type LimitRange struct {
	start time.Time
	end   time.Time
}

// IsZero reports whether the LimitRange does not describe a window.
func (lr LimitRange) IsZero() bool {
	return lr.start.IsZero() || lr.end.IsZero()
}

// Contains reports whether t falls inside the daily window. The comparison is
// made on wall-clock time in the location of the range's start bound (normally
// time.Local), so it is unaffected by the date on which t falls and therefore
// handles windows that span midnight. The start bound is inclusive and the end
// bound is exclusive.
func (lr LimitRange) Contains(t time.Time) bool {
	if lr.IsZero() {
		return false
	}

	loc := lr.start.Location()
	start := nanosOfDay(lr.start)
	end := nanosOfDay(lr.end)
	now := nanosOfDay(t.In(loc))

	if start == end {
		// A full-day window.
		return true
	}
	if start < end {
		return now >= start && now < end
	}
	// Window spans midnight, e.g. 23:50-00:10.
	return now >= start || now < end
}

// nanosOfDay returns the wall-clock time of day in nanoseconds.
func nanosOfDay(t time.Time) int64 {
	return (int64(t.Hour())*3600+int64(t.Minute())*60+int64(t.Second()))*int64(time.Second) +
		int64(t.Nanosecond())
}

type Status struct {
	AvgRate    int // Bytes per second
	Bytes      int64
	TotalBytes int64

	Progress string

	Start   time.Time
	TimeRem time.Duration
}

// uploadState is the mutable state of a single upload. It is shared by all the
// request bodies belonging to that upload (a resumable upload consists of one
// request per chunk) and is replaced wholesale whenever a new upload starts.
type uploadState struct {
	mu sync.Mutex

	limiter    *rate.Limiter
	status     Status
	rateLimit  int
	limitRange LimitRange
	burstLimit int
	started    bool
	cancelled  bool

	now func() time.Time
}

// limitedReader wraps a single request body. It paces the body according to the
// transport's rate limit and reports progress to the shared upload state.
type limitedReader struct {
	body  io.ReadCloser
	state *uploadState
	ctx   context.Context

	// base is the absolute upload offset of the first byte in this body,
	// derived from the Content-Range header. It is -1 when unknown (e.g. a
	// single multipart request), in which case progress is accumulated.
	base int64
	read int64
}

func (r *limitedReader) Read(p []byte) (int, error) {
	// When rate limiting applies, cap the read size at the burst limit so a
	// single reservation never exceeds the token bucket. Outside the window
	// reads are left untouched so unlimited uploads are not slowed down.
	if limited, burst := r.state.limitingAt(r.state.clockNow()); limited && len(p) > burst {
		p = p[:burst]
	}

	n, err := r.body.Read(p)
	if n > 0 {
		if terr := r.throttle(n); terr != nil {
			// The upload was cancelled (or otherwise aborted) while waiting
			// for rate-limiter tokens. Return immediately rather than blocking
			// until the bucket refills.
			return 0, terr
		}
		r.read += int64(n)
		r.state.record(r.base, r.read, int64(n))
	}
	return n, err
}

func (r *limitedReader) Close() error {
	return r.body.Close()
}

// throttle waits for rate-limiter tokens covering n bytes read from the source.
// It waits in small slices so that a window closing (or a context cancellation)
// is observed promptly even for very low rates.
func (r *limitedReader) throttle(n int) error {
	for n > 0 {
		if err := r.ctx.Err(); err != nil {
			r.state.cancel()
			return err
		}

		now := r.state.clockNow()

		r.state.mu.Lock()
		if r.state.cancelled {
			r.state.mu.Unlock()
			return context.Canceled
		}
		lim, burst := r.state.limiterFor(now)
		r.state.mu.Unlock()

		if lim == nil {
			// Outside the rate-limit window (or no rate limit configured):
			// do not consume tokens and do not block.
			return nil
		}

		step := n
		if step > burst {
			step = burst
		}

		res := lim.ReserveN(now, step)
		if !res.OK() {
			// Unreachable: step is capped at the burst size.
			return nil
		}

		if err := r.waitReservation(res, lim, now); err != nil {
			return err
		}

		n -= step
	}

	return nil
}

// waitReservation waits for a reservation while periodically re-checking the
// cancellation context and the rate-limit window.
func (r *limitedReader) waitReservation(res *rate.Reservation, lim *rate.Limiter, now time.Time) error {
	delay := res.DelayFrom(now)

	for delay > 0 {
		slice := delay
		if slice > tokenWaitSlice {
			slice = tokenWaitSlice
		}

		timer := time.NewTimer(slice)
		select {
		case <-r.ctx.Done():
			timer.Stop()
			res.CancelAt(r.state.clockNow())
			r.state.cancel()
			return r.ctx.Err()
		case <-timer.C:
		}

		delay -= slice

		// If the rate-limit window has closed (or the limiter has been
		// replaced, e.g. by Reset), stop pacing this read.
		cur := r.state.clockNow()
		r.state.mu.Lock()
		stillLimited := r.state.limiter == lim && r.state.windowActive(cur)
		r.state.mu.Unlock()
		if !stillLimited {
			res.CancelAt(cur)
			return nil
		}
	}

	return nil
}

// clockNow returns the configured time. The clock function is fixed when the
// upload state is created, so no lock is needed (and this is safe to call while
// holding s.mu, e.g. from record).
func (s *uploadState) clockNow() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// limiterFor returns the limiter to use at time now, creating a fresh token
// bucket when the window becomes active and dropping it when the window closes.
// A fresh bucket is created on every window entry so that tokens left over from
// a previous window (or a previous upload) can neither leak outside the window
// nor stall the start of a new window. It must be called with s.mu held.
func (s *uploadState) limiterFor(now time.Time) (*rate.Limiter, int) {
	if s.rateLimit <= 0 {
		s.limiter = nil
		return nil, s.burstLimit
	}

	if !s.windowActive(now) {
		// Outside the window: discard the bucket so stale tokens can never
		// throttle traffic that should not be limited.
		s.limiter = nil
		return nil, s.burstLimit
	}

	if s.limiter == nil {
		slog.Debug("limiter: creating limiter", "burstlimit", s.burstLimit, "ratelimit", s.rateLimit)
		// The token bucket starts full and is refilled at the configured rate.
		// Reads are capped at the burst size in Read().
		s.limiter = rate.NewLimiter(rate.Limit(s.rateLimit*kbps2bpsMultiplier), s.burstLimit)
	}

	return s.limiter, s.burstLimit
}

// limitingAt reports whether rate limiting applies at now and returns the
// burst size to use.
func (s *uploadState) limitingAt(now time.Time) (bool, int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.rateLimit <= 0 || s.cancelled {
		return false, s.burstLimit
	}
	if !s.windowActive(now) {
		return false, s.burstLimit
	}
	return true, s.burstLimit
}

// windowActive reports whether rate limiting applies at now.
func (s *uploadState) windowActive(now time.Time) bool {
	return s.limitRange.IsZero() || s.limitRange.Contains(now)
}

// record updates progress for bytes handed to the upload. base is the absolute
// offset of the body (from Content-Range) or -1; read is the number of bytes
// read from that body; n is the number read in this call.
func (s *uploadState) record(base, read, n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cancelled {
		return
	}

	if !s.started {
		s.started = true
		s.status.Start = s.clockNow()
	}

	if base >= 0 {
		// Absolute accounting: a retried chunk overwrites the progress for its
		// range instead of double counting.
		s.status.Bytes = base + read
	} else {
		s.status.Bytes += n
	}

	if s.status.TotalBytes > 0 && s.status.Bytes > s.status.TotalBytes {
		// Bytes read may be greater than filesize due to MIME multipart
		// headers in the body. Reset to filesize.
		s.status.Bytes = s.status.TotalBytes
	}

	s.updateProgressLocked()
}

// cancel discards progress for an aborted upload so that no stale byte count is
// reported after cancellation.
func (s *uploadState) cancel() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.cancelled = true
	s.limiter = nil
	s.status.Bytes = 0
	s.status.AvgRate = 0
	s.status.Progress = ""
	s.status.TimeRem = 0
	s.status.Start = time.Time{}
}

func (s *uploadState) updateProgressLocked() {
	if s.status.TotalBytes > 0 {
		s.status.Progress = fmt.Sprintf("%.1f%%", float64(s.status.Bytes)/float64(s.status.TotalBytes)*100)
	} else {
		s.status.Progress = "n/a"
	}

	elapsed := s.clockNow().Sub(s.status.Start).Seconds()
	if elapsed <= 0 {
		s.status.AvgRate = 0
		s.status.TimeRem = 0
		return
	}

	s.status.AvgRate = int(float64(s.status.Bytes) / elapsed)

	remaining := s.status.TotalBytes - s.status.Bytes
	if remaining <= 0 || s.status.AvgRate <= 0 {
		s.status.TimeRem = 0
		return
	}
	s.status.TimeRem = time.Duration(float64(remaining) / float64(s.status.AvgRate) * float64(time.Second))
}

func newUploadState(lr LimitRange, rateLimit int, filesize int64, now func() time.Time) *uploadState {
	if now == nil {
		now = time.Now
	}
	return &uploadState{
		status:     Status{TotalBytes: filesize},
		rateLimit:  rateLimit,
		limitRange: lr,
		burstLimit: defaultBurstLimit,
		now:        now,
	}
}

// ParseLimitBetween parses a time range such as "10:00-14:00". Times are
// interpreted in the local time zone. A range whose end precedes its start
// spans midnight (e.g. "23:50-00:10").
func ParseLimitBetween(between, inputTimeLayout string) (LimitRange, error) {
	return ParseLimitBetweenAt(between, inputTimeLayout, time.Now())
}

// ParseLimitBetweenAt is like ParseLimitBetween but anchors the returned range
// to now. Membership is based on wall-clock time of day (see LimitRange.Contains),
// so the anchor only affects the absolute start/end values.
func ParseLimitBetweenAt(between, inputTimeLayout string, now time.Time) (LimitRange, error) {
	var lr LimitRange

	parts := strings.Split(between, "-")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return lr, fmt.Errorf("limitBetween should have 2 parts separated by a hyphen")
	}

	startClock, err := time.ParseInLocation(inputTimeLayout, strings.TrimSpace(parts[0]), time.Local)
	if err != nil {
		return lr, fmt.Errorf("limitBetween start time was invalid: %v", err)
	}

	endClock, err := time.ParseInLocation(inputTimeLayout, strings.TrimSpace(parts[1]), time.Local)
	if err != nil {
		return lr, fmt.Errorf("limitBetween end time was invalid: %v", err)
	}

	now = now.In(time.Local)
	year, month, day := now.Date()

	lr.start = time.Date(year, month, day, startClock.Hour(), startClock.Minute(), startClock.Second(), startClock.Nanosecond(), time.Local)
	lr.end = time.Date(year, month, day, endClock.Hour(), endClock.Minute(), endClock.Second(), endClock.Nanosecond(), time.Local)

	if lr.end.Before(lr.start) {
		// The window spans midnight. Anchor to the occurrence that contains
		// now: if we are in the post-midnight part, the window began
		// yesterday; otherwise it ends tomorrow.
		if now.Before(lr.end) {
			lr.start = lr.start.AddDate(0, 0, -1)
		} else {
			lr.end = lr.end.AddDate(0, 0, 1)
		}
	} else if lr.end.Equal(lr.start) {
		// A start equal to the end is a full-day window.
		lr.end = lr.end.AddDate(0, 0, 1)
	}

	return lr, nil
}

func NewLimitTransport(rt http.RoundTripper, lr LimitRange, filesize int64, ratelimit int) (*LimitTransport, error) {
	if rt == nil {
		return nil, fmt.Errorf("roundtripper can't be nil")
	}

	lt := &LimitTransport{
		transport:  rt,
		limitRange: lr,
		filesize:   filesize,
		rateLimit:  ratelimit,
		now:        time.Now,
	}

	lt.Reset()

	return lt, nil
}

// SetClock overrides the time source used for rate-limit window checks and
// progress timing. It should be called before the upload starts (it applies to
// subsequently created upload state); passing nil restores time.Now.
func (t *LimitTransport) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	t.now = now
}

// clockLocked returns the configured clock. The caller must hold t.mu.
func (t *LimitTransport) clockLocked() func() time.Time {
	if t.now == nil {
		return time.Now
	}
	return t.now
}

// Reset discards all progress and rate-limiter state, returning the transport
// to a clean initial state for a new upload. It must be called before each new
// upload that reuses a transport (e.g. a retry after a cancelled upload).
func (t *LimitTransport) Reset() {
	t.mu.Lock()
	old := t.state
	t.state = newUploadState(t.limitRange, t.rateLimit, t.filesize, t.clockLocked())
	t.readerInit = false
	t.mu.Unlock()

	// Unblock any read still waiting on the previous upload's tokens.
	if old != nil {
		old.cancel()
	}
}

// HasStarted returns whether the LimitTransport has seen use for the current
// upload.
func (t *LimitTransport) HasStarted() bool {
	t.mu.Lock()
	state := t.state
	init := t.readerInit
	t.mu.Unlock()

	if init {
		return true
	}
	if state == nil {
		return false
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	return state.started
}

// isUploadRequest reports whether r is part of a media upload. FIXME: this is
// messy. Need a better way to detect roundtrip associated with video upload.
func isUploadRequest(r *http.Request) bool {
	contentType := r.Header.Get("Content-Type")
	return strings.HasPrefix(contentType, "multipart/related") ||
		strings.HasPrefix(contentType, "video") ||
		strings.HasPrefix(contentType, "application/octet-stream") ||
		r.Header.Get("X-Upload-Content-Type") == "application/octet-stream"
}

// contentRangeStart extracts the first byte offset from a Content-Range header
// such as "bytes 16384-32767/*". The second return value reports whether the
// header carried a byte range at all (as opposed to "bytes */N").
func contentRangeStart(contentRange string) (int64, bool) {
	contentRange = strings.TrimSpace(contentRange)
	if !strings.HasPrefix(contentRange, "bytes ") {
		return -1, false
	}

	rest := strings.TrimPrefix(contentRange, "bytes ")
	if strings.HasPrefix(rest, "*") {
		return -1, false
	}

	dash := strings.IndexByte(rest, '-')
	if dash <= 0 {
		return -1, false
	}

	offset, err := strconv.ParseInt(strings.TrimSpace(rest[:dash]), 10, 64)
	if err != nil || offset < 0 {
		return -1, false
	}

	return offset, true
}

// startsNewUpload reports whether r begins a fresh upload rather than
// continuing an existing (resumable) one. A request with no Content-Range is a
// single-shot upload; a Content-Range starting at byte 0 restarts an upload.
func startsNewUpload(r *http.Request) (int64, bool) {
	contentRange := r.Header.Get("Content-Range")
	if contentRange == "" {
		return -1, true
	}

	offset, hasRange := contentRangeStart(contentRange)
	if !hasRange {
		// e.g. "bytes */N" probe, part of an in-flight upload.
		return -1, false
	}

	return offset, offset == 0
}

// stateForRequest returns the upload state that r belongs to, resetting state
// if r starts a new upload.
func (t *LimitTransport) stateForRequest(r *http.Request) (*uploadState, int64) {
	base, fresh := startsNewUpload(r)

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.state == nil {
		t.state = newUploadState(t.limitRange, t.rateLimit, t.filesize, t.clockLocked())
	}

	if fresh && (t.readerInit || t.state.started || t.state.cancelled) {
		// A new upload is starting on a transport that has already been used:
		// discard the previous upload's progress and tokens.
		t.state = newUploadState(t.limitRange, t.rateLimit, t.filesize, t.clockLocked())
	}

	t.readerInit = true

	return t.state, base
}

func (t *LimitTransport) RoundTrip(r *http.Request) (*http.Response, error) {

	contentType := r.Header.Get("Content-Type")

	if isUploadRequest(r) {
		state, base := t.stateForRequest(r)

		if r.Body != nil {
			// Each request gets its own wrapper so that concurrent requests
			// cannot corrupt each other's bodies. Progress state is shared per
			// upload through state.
			r.Body = &limitedReader{
				body:  r.Body,
				state: state,
				ctx:   r.Context(),
				base:  base,
			}
		}
	}

	if contentType != "" {
		slog.Debug("content-Type header", "value", contentType)
	}
	slog.Debug("requesting URL", "url", r.URL)

	resp, err := t.transport.RoundTrip(r)
	if err == nil {
		slog.Debug("response status", "code", resp.StatusCode)
		if resp.Body != nil {
			respBytes, err := httputil.DumpResponse(resp, true)
			if err != nil {
				slog.Debug("error reading response", "err", err)
			} else {
				slog.Debug("response dump", "response", respBytes)
			}
		}
	}

	return resp, err
}

// GetMonitorStatus returns a snapshot of the current upload's progress. If the
// upload was cancelled or no upload has started, it returns a zero Status.
func (t *LimitTransport) GetMonitorStatus() Status {
	t.mu.Lock()
	state := t.state
	t.mu.Unlock()

	if state == nil {
		return Status{}
	}

	state.mu.Lock()
	defer state.mu.Unlock()

	if state.cancelled {
		return Status{}
	}

	return state.status
}
