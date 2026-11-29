package player

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/greed/cadence/internal/audio"
	"github.com/greed/cadence/internal/codec"
	"github.com/greed/cadence/internal/source"
)

// gateBody is a fake audio stream whose failure the test controls. It serves
// an optional prefix of real PCM and then blocks until the test trips it or
// the stream's context is cancelled (which is how Deck.Close unblocks it).
type gateBody struct {
	ctx    context.Context
	prefix *bytes.Reader
	fail   chan error
	once   sync.Once
}

func newGateBody(ctx context.Context, prefix []byte) *gateBody {
	g := &gateBody{ctx: ctx, fail: make(chan error, 1)}
	if len(prefix) > 0 {
		g.prefix = bytes.NewReader(prefix)
	}
	return g
}

func (g *gateBody) Read(p []byte) (int, error) {
	if g.prefix != nil {
		n, _ := g.prefix.Read(p)
		if g.prefix.Len() == 0 {
			g.prefix = nil
		}
		if n > 0 {
			return n, nil
		}
	}
	select {
	case err := <-g.fail:
		return 0, err
	case <-g.ctx.Done():
		return 0, g.ctx.Err()
	}
}

func (g *gateBody) Close() error { return nil }

func (g *gateBody) trip(err error) {
	g.once.Do(func() { g.fail <- err })
}

// fakeSource builds tracks locally: tones that play to completion, gated
// streams that block until tripped, and tracks whose open fails outright.
type fakeSource struct {
	mu      sync.Mutex
	tones   map[string]float64
	gated   map[string]float64 // identifier -> seconds of PCM before the gate
	openErr map[string]error
	bodies  map[string]*gateBody
}

func (f *fakeSource) open(ctx context.Context, t source.Track, _ int64) (source.Stream, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := t.Identifier
	if err, ok := f.openErr[id]; ok {
		return source.Stream{}, err
	}
	if secs, ok := f.gated[id]; ok {
		var prefix []byte
		if secs > 0 {
			prefix = tone(secs, 440)
		}
		g := newGateBody(ctx, prefix)
		if f.bodies == nil {
			f.bodies = map[string]*gateBody{}
		}
		f.bodies[id] = g
		return source.Stream{Body: g, Format: codec.FormatPCM48}, nil
	}
	if secs, ok := f.tones[id]; ok {
		return source.Stream{Body: io.NopCloser(bytes.NewReader(tone(secs, 440))), Format: codec.FormatPCM48}, nil
	}
	return source.Stream{}, errors.New("boom")
}

func (f *fakeSource) awaitBody(t *testing.T, id string) *gateBody {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		g := f.bodies[id]
		f.mu.Unlock()
		if g != nil {
			return g
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("no stream opened for %s", id)
	return nil
}

func newFakePlayer(f *fakeSource) (*Player, *recorder) {
	rec := &recorder{}
	p := New(Config{GuildID: "1", BufferFrames: 200, Open: f.open, Resolve: identity{}, OnEvent: rec.add, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	return p, rec
}

type resolverFunc func(context.Context, source.Track) (source.Track, error)

func (f resolverFunc) Playable(ctx context.Context, t source.Track) (source.Track, error) {
	return f(ctx, t)
}

func snapshot(rec *recorder) []Event {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]Event(nil), rec.events...)
}

func countFor(rec *recorder, typ EventType, inst uint64) int {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	n := 0
	for _, e := range rec.events {
		if e.Type == typ && e.Instance == inst {
			n++
		}
	}
	return n
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func assertConsistentEventLog(t *testing.T, rec *recorder) {
	t.Helper()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	ended := map[uint64]bool{}
	for _, e := range rec.events {
		switch e.Type {
		case EventTrackEnd:
			if ended[e.Instance] {
				t.Fatalf("instance %d ended twice", e.Instance)
			}
			ended[e.Instance] = true
		case EventTrackStart, EventTrackAudible:
			if ended[e.Instance] {
				t.Fatalf("instance %d produced %s after its end", e.Instance, e.Type)
			}
		}
	}
}

func TestFailedCuedDeckDropsOnlyThePreload(t *testing.T) {
	f := &fakeSource{
		tones:   map[string]float64{"a": 5},
		openErr: map[string]error{"b": errors.New("decode boom")},
	}
	p, rec := newFakePlayer(f)
	defer p.Destroy()
	aInst := p.Play(track("a"), 0, false)
	rec.wait(t, EventTrackStart)
	p.SetVolume(80)
	bInst, err := p.LoadDeckB(track("b"), 0)
	if err != nil {
		t.Fatalf("deck b open fails asynchronously, not here: %v", err)
	}
	var out audio.Frame
	before := frame(t, p, &out)
	drop := rec.wait(t, EventMixDropped)
	if drop.Instance != bInst || drop.Track == nil || drop.Track.Identifier != "b" {
		t.Fatalf("drop %+v, want deck b instance %d", drop, bInst)
	}
	p.CancelPending() // a repeated cancel must not report the drop again
	var last FrameInfo
	for i := 0; i < 20; i++ {
		last = frame(t, p, &out)
	}
	if before.Instance != aInst || last.Instance != aInst {
		t.Fatalf("current track instance changed: %d -> %d, want %d", before.Instance, last.Instance, aInst)
	}
	if last.PositionMs <= before.PositionMs {
		t.Fatalf("current track stalled at %v while its preload failed", last.PositionMs)
	}
	if out.Peak() == 0 {
		t.Fatal("current track was muted by the failed preload")
	}
	if s := p.State(); s.Instance != aInst || s.Track == nil || s.Track.Identifier != "a" || s.Volume != 80 || s.DeckBLoaded || s.Mixing {
		t.Fatalf("state after the preload failure %+v", s)
	}
	if countFor(rec, EventTrackException, bInst) != 0 || countFor(rec, EventTrackEnd, bInst) != 0 {
		t.Fatal("a preloaded deck that never faded must only be dropped, not ended")
	}
	if countFor(rec, EventTrackEnd, aInst) != 0 || countFor(rec, EventTrackException, aInst) != 0 {
		t.Fatal("the playing track must not see any failure events")
	}
	if count(rec, EventMixDropped) != 1 {
		t.Fatalf("drop reported %d times, want exactly 1", count(rec, EventMixDropped))
	}
}

func TestFailedArmedMixDropsBeforeTheCue(t *testing.T) {
	f := &fakeSource{
		tones: map[string]float64{"a": 5},
		gated: map[string]float64{"b": 0},
	}
	p, rec := newFakePlayer(f)
	defer p.Destroy()
	aInst := p.Play(track("a"), 0, false)
	rec.wait(t, EventTrackStart)
	bInst, err := p.LoadDeckB(track("b"), 0)
	if err != nil {
		t.Fatal(err)
	}
	g := f.awaitBody(t, "b")
	at := int64(200)
	if err := p.StartCrossfade(CrossfadeRequest{DurationMs: 100, Curve: "LINEAR", AtPositionMs: &at}); err != nil {
		t.Fatal(err)
	}
	rec.wait(t, EventMixArmed)
	g.trip(errors.New("decode boom"))
	drop := rec.wait(t, EventMixDropped)
	if drop.Instance != bInst {
		t.Fatalf("drop %+v, want armed instance %d", drop, bInst)
	}
	var out audio.Frame
	for i := 0; i < 30; i++ { // well past the 200ms cue point
		info := frame(t, p, &out)
		if info.Instance != aInst {
			t.Fatalf("frame from instance %d, want the still-playing %d", info.Instance, aInst)
		}
		if info.Mixing {
			t.Fatal("a failed armed mix must never start fading")
		}
	}
	if rec.has(EventMixStarted) {
		t.Fatal("a failed armed mix must never start")
	}
	if s := p.State(); s.MixArmedAtMs != nil || s.Mixing || s.Instance != aInst {
		t.Fatalf("state after the armed failure %+v", s)
	}
	if count(rec, EventMixDropped) != 1 || countFor(rec, EventTrackException, bInst) != 0 {
		t.Fatal("an armed preload that fails must be dropped exactly once, without an exception")
	}
}

func TestIncomingFailureDuringFadeKeepsOldTrackAudible(t *testing.T) {
	f := &fakeSource{
		tones: map[string]float64{"a": 2},
		gated: map[string]float64{"b": 0},
	}
	p, rec := newFakePlayer(f)
	defer p.Destroy()
	aInst := p.Play(track("a"), 0, false)
	rec.wait(t, EventTrackStart)
	bInst, err := p.LoadDeckB(track("b"), 0)
	if err != nil {
		t.Fatal(err)
	}
	g := f.awaitBody(t, "b")
	if err := p.StartCrossfade(CrossfadeRequest{DurationMs: 2000, Curve: "LINEAR"}); err != nil {
		t.Fatal(err)
	}
	rec.wait(t, EventMixStarted)
	var out audio.Frame
	for i := 0; i < 5; i++ {
		if info := frame(t, p, &out); !info.Mixing {
			t.Fatal("the fade should be running")
		}
	}
	g.trip(errors.New("decode boom"))
	exc := rec.wait(t, EventTrackException)
	if exc.Instance != bInst {
		t.Fatalf("exception %+v, want the incoming instance %d", exc, bInst)
	}
	if drop := rec.wait(t, EventMixDropped); drop.Instance != bInst {
		t.Fatalf("drop %+v, want the incoming instance %d", drop, bInst)
	}
	if s := p.State(); s.Instance != aInst || s.Mixing || s.Track == nil || s.Track.Identifier != "a" {
		t.Fatalf("state after the incoming failure %+v", s)
	}
	// The old track stays audible until its natural end.
	for i := 0; i < 300 && !rec.has(EventTrackEnd); i++ {
		info, ok := p.NextFrame(&out)
		if !ok {
			time.Sleep(time.Millisecond)
			continue
		}
		if info.Instance != aInst {
			t.Fatalf("frame from instance %d after the incoming deck failed", info.Instance)
		}
	}
	end := rec.wait(t, EventTrackEnd)
	if end.Instance != aInst || end.Reason != EndFinished {
		t.Fatalf("the old track must end naturally, got %+v", end)
	}
	if countFor(rec, EventTrackStart, bInst) != 0 || countFor(rec, EventTrackEnd, bInst) != 0 {
		t.Fatal("the failed incoming track must never start or end")
	}
	if countFor(rec, EventTrackException, bInst) != 1 || count(rec, EventMixDropped) != 1 {
		t.Fatal("the incoming failure must be reported exactly once")
	}
	assertConsistentEventLog(t, rec)
}

func TestOutgoingFailureDuringFadePromotesIncoming(t *testing.T) {
	f := &fakeSource{
		tones: map[string]float64{"b": 5},
		gated: map[string]float64{"a": 0.3},
	}
	p, rec := newFakePlayer(f)
	defer p.Destroy()
	aInst := p.Play(track("a"), 0, false)
	rec.wait(t, EventTrackStart)
	ga := f.awaitBody(t, "a")
	bInst, err := p.LoadDeckB(track("b"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.StartCrossfade(CrossfadeRequest{DurationMs: 2000, Curve: "LINEAR"}); err != nil {
		t.Fatal(err)
	}
	rec.wait(t, EventMixStarted)
	ga.trip(errors.New("decode boom"))
	// Pump frames so the player drains the outgoing deck's buffer and
	// notices the failure, exactly like a real sender loop would.
	var out audio.Frame
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !rec.has(EventTrackException) {
		p.NextFrame(&out)
		time.Sleep(time.Millisecond)
	}
	exc := rec.wait(t, EventTrackException)
	if exc.Instance != aInst {
		t.Fatalf("exception %+v, want the outgoing instance %d", exc, aInst)
	}
	rec.wait(t, EventMixPromoted)
	end := rec.wait(t, EventTrackEnd)
	if end.Instance != aInst || end.Reason != EndReplaced {
		t.Fatalf("the failed outgoing track must be replaced, got %+v", end)
	}
	waitFor(t, "track start for the promoted deck", func() bool {
		return countFor(rec, EventTrackStart, bInst) == 1
	})
	// The chain never stalls: the promoted track keeps sounding.
	for i := 0; i < 20; i++ {
		info := frame(t, p, &out)
		if info.Instance != bInst {
			t.Fatalf("frame from instance %d after the promotion, want %d", info.Instance, bInst)
		}
	}
	if out.Peak() == 0 {
		t.Fatal("the promoted track is silent")
	}
	if s := p.State(); s.Instance != bInst || s.Mixing || s.Track == nil || s.Track.Identifier != "b" {
		t.Fatalf("state after the promotion %+v", s)
	}
	if countFor(rec, EventTrackException, aInst) != 1 {
		t.Fatal("the outgoing failure must be reported exactly once")
	}
	assertConsistentEventLog(t, rec)
}

func TestCancelPendingIsIdempotentAndBarsPromotion(t *testing.T) {
	p, rec := newTestPlayer(map[string]float64{"a": 5, "b": 5})
	defer p.Destroy()
	aInst := p.Play(track("a"), 0, false)
	rec.wait(t, EventTrackStart)
	bInst, err := p.LoadDeckB(track("b"), 0)
	if err != nil {
		t.Fatal(err)
	}
	at := int64(200)
	if err := p.StartCrossfade(CrossfadeRequest{DurationMs: 100, Curve: "LINEAR", AtPositionMs: &at}); err != nil {
		t.Fatal(err)
	}
	rec.wait(t, EventMixArmed)
	p.CancelPending()
	p.CancelPending()
	var out audio.Frame
	for i := 0; i < 30; i++ { // well past the cue point
		if info := frame(t, p, &out); info.Instance != aInst {
			t.Fatalf("frame from instance %d, want %d", info.Instance, aInst)
		}
	}
	if count(rec, EventMixDropped) != 1 {
		t.Fatalf("cancel reported %d drops, want exactly 1", count(rec, EventMixDropped))
	}
	if rec.has(EventMixStarted) || countFor(rec, EventTrackStart, bInst) != 0 {
		t.Fatal("the cancelled preload was promoted")
	}
}

func TestCancelledCuedDeckCannotStartAFade(t *testing.T) {
	p, rec := newTestPlayer(map[string]float64{"a": 5, "b": 5})
	defer p.Destroy()
	aInst := p.Play(track("a"), 0, false)
	rec.wait(t, EventTrackStart)
	if _, err := p.LoadDeckB(track("b"), 0); err != nil {
		t.Fatal(err)
	}
	p.CancelPending()
	p.CancelPending()
	if err := p.StartCrossfade(CrossfadeRequest{DurationMs: 100, Curve: "LINEAR"}); !errors.Is(err, ErrNoDeckB) {
		t.Fatalf("err %v, want ErrNoDeckB", err)
	}
	waitFor(t, "exactly one drop", func() bool { return count(rec, EventMixDropped) == 1 })
	time.Sleep(50 * time.Millisecond)
	if count(rec, EventMixDropped) != 1 {
		t.Fatalf("cancel reported %d drops, want exactly 1", count(rec, EventMixDropped))
	}
	var out audio.Frame
	if info := frame(t, p, &out); info.Instance != aInst {
		t.Fatalf("frame from instance %d, want %d", info.Instance, aInst)
	}
}

func TestFailedCuedDeckCannotStartAFade(t *testing.T) {
	f := &fakeSource{
		tones:   map[string]float64{"a": 5},
		openErr: map[string]error{"b": errors.New("decode boom")},
	}
	p, rec := newFakePlayer(f)
	defer p.Destroy()
	p.Play(track("a"), 0, false)
	rec.wait(t, EventTrackStart)
	bInst, err := p.LoadDeckB(track("b"), 0)
	if err != nil {
		t.Fatal(err)
	}
	// Wait until the failure is known, however the drop is delivered.
	waitFor(t, "the failed preload to be dropped", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.cued == nil || p.cued.Failure() != nil
	})
	if err := p.StartCrossfade(CrossfadeRequest{DurationMs: 100, Curve: "LINEAR"}); !errors.Is(err, ErrNoDeckB) {
		t.Fatalf("err %v, want ErrNoDeckB", err)
	}
	waitFor(t, "exactly one drop", func() bool { return count(rec, EventMixDropped) == 1 })
	time.Sleep(50 * time.Millisecond)
	if count(rec, EventMixDropped) != 1 || countFor(rec, EventTrackStart, bInst) != 0 {
		t.Fatal("the failed deck must be dropped exactly once and never start")
	}
}

func TestReplacingAPreloadClosesItsDecoder(t *testing.T) {
	f := &fakeSource{
		tones: map[string]float64{"a": 5, "c": 5},
		gated: map[string]float64{"b": 0},
	}
	p, rec := newFakePlayer(f)
	defer p.Destroy()
	p.Play(track("a"), 0, false)
	rec.wait(t, EventTrackStart)
	if _, err := p.LoadDeckB(track("b"), 0); err != nil {
		t.Fatal(err)
	}
	f.awaitBody(t, "b") // b's decoder is now blocked inside the gated stream
	p.mu.Lock()
	old := p.cued
	p.mu.Unlock()
	if _, err := p.LoadDeckB(track("c"), 0); err != nil {
		t.Fatal(err)
	}
	select {
	case <-old.done:
	case <-time.After(2 * time.Second):
		t.Fatal("the replaced preload's decode goroutine leaked")
	}
	if drop := rec.wait(t, EventMixDropped); drop.Track == nil || drop.Track.Identifier != "b" {
		t.Fatalf("drop %+v, want the replaced preload b", drop)
	}
	if err := p.StartCrossfade(CrossfadeRequest{DurationMs: 100, Curve: "LINEAR"}); err != nil {
		t.Fatal(err)
	}
	if started := rec.wait(t, EventMixStarted); started.Into == nil || started.Into.Identifier != "c" {
		t.Fatalf("mix into %+v, want the replacement preload c", started.Into)
	}
}

func TestNewFadeDuringFadeRetiresOldDecks(t *testing.T) {
	p, rec := newTestPlayer(map[string]float64{"a": 5, "b": 5, "c": 5})
	defer p.Destroy()
	p.Play(track("a"), 0, false)
	rec.wait(t, EventTrackStart)
	if _, err := p.LoadDeckB(track("b"), 0); err != nil {
		t.Fatal(err)
	}
	if err := p.StartCrossfade(CrossfadeRequest{DurationMs: 3000, Curve: "LINEAR"}); err != nil {
		t.Fatal(err)
	}
	rec.wait(t, EventMixStarted)
	p.mu.Lock()
	retiring := p.active
	p.mu.Unlock()
	if _, err := p.LoadDeckB(track("c"), 0); err != nil {
		t.Fatal(err)
	}
	if err := p.StartCrossfade(CrossfadeRequest{DurationMs: 3000, Curve: "LINEAR"}); err != nil {
		t.Fatal(err)
	}
	rec.wait(t, EventMixPromoted)
	select {
	case <-retiring.done:
	case <-time.After(2 * time.Second):
		t.Fatal("the outgoing deck's decode goroutine leaked")
	}
	if s := p.State(); s.Track == nil || s.Track.Identifier != "b" || !s.Mixing || s.MixInto == nil || s.MixInto.Identifier != "c" {
		t.Fatalf("state after the second fade %+v", s)
	}
	assertConsistentEventLog(t, rec)
}

func TestDestroyClosesPreloadsAndStopsEvents(t *testing.T) {
	base := runtime.NumGoroutine()
	f := &fakeSource{
		tones: map[string]float64{"a": 30},
		gated: map[string]float64{"b": 0},
	}
	p, rec := newFakePlayer(f)
	p.Play(track("a"), 0, false)
	rec.wait(t, EventTrackStart)
	if _, err := p.LoadDeckB(track("b"), 0); err != nil {
		t.Fatal(err)
	}
	f.awaitBody(t, "b") // b's decoder is blocked inside the gated stream
	at := int64(5000)
	if err := p.StartCrossfade(CrossfadeRequest{DurationMs: 100, Curve: "LINEAR", AtPositionMs: &at}); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	decks := []*Deck{p.active, p.pending.deck}
	p.mu.Unlock()
	p.Destroy()
	for _, d := range decks {
		select {
		case <-d.done:
		case <-time.After(2 * time.Second):
			t.Fatal("a decode goroutine survived Destroy")
		}
	}
	time.Sleep(50 * time.Millisecond) // let Destroy's own events flush
	n := len(snapshot(rec))
	time.Sleep(150 * time.Millisecond)
	if got := len(snapshot(rec)); got != n {
		t.Fatalf("events kept arriving after Destroy: %d -> %d", n, got)
	}
	waitFor(t, "goroutines to settle", func() bool { return runtime.NumGoroutine() <= base })
}

func TestResolveFailureOfPreloadLeavesThePlayerUntouched(t *testing.T) {
	f := &fakeSource{tones: map[string]float64{"a": 5, "b": 5}}
	rec := &recorder{}
	resolve := resolverFunc(func(_ context.Context, t source.Track) (source.Track, error) {
		if t.Identifier == "b" {
			return source.Track{}, errors.New("cannot resolve")
		}
		return t, nil
	})
	p := New(Config{GuildID: "1", BufferFrames: 200, Open: f.open, Resolve: resolve, OnEvent: rec.add, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	defer p.Destroy()
	aInst := p.Play(track("a"), 0, false)
	rec.wait(t, EventTrackStart)
	if _, err := p.LoadDeckB(track("b"), 0); err == nil {
		t.Fatal("expected a resolve error for deck b")
	}
	if _, err := p.SetNext(track("b")); err == nil {
		t.Fatal("expected a resolve error for the next track")
	}
	var out audio.Frame
	if info := frame(t, p, &out); info.Instance != aInst {
		t.Fatalf("frame from instance %d, want %d", info.Instance, aInst)
	}
	if rec.has(EventMixDropped) || rec.has(EventTrackException) || rec.has(EventTrackEnd) {
		t.Fatal("a synchronous resolve failure must not produce events")
	}
	if s := p.State(); s.Instance != aInst || s.DeckBLoaded || s.NextTrack != nil {
		t.Fatalf("state after the resolve failures %+v", s)
	}
}

func TestConcurrentPreloadFadeAndCancelInterleavings(t *testing.T) {
	f := &fakeSource{tones: map[string]float64{"a": 30, "b": 30, "c": 30, "d": 30}}
	p, rec := newFakePlayer(f)
	defer p.Destroy()
	p.Play(track("a"), 0, false)
	rec.wait(t, EventTrackStart)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	ids := []string{"b", "c", "d"}
	spin := func(fn func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				fn(i)
				time.Sleep(time.Millisecond)
			}
		}()
	}
	spin(func(i int) { _, _ = p.LoadDeckB(track(ids[i%3]), 0) })
	spin(func(i int) {
		if i%2 == 0 {
			_ = p.StartCrossfade(CrossfadeRequest{DurationMs: 60, Curve: "LINEAR"})
			return
		}
		at := int64(100)
		_ = p.StartCrossfade(CrossfadeRequest{DurationMs: 60, Curve: "LINEAR", AtPositionMs: &at})
	})
	spin(func(i int) { p.CancelPending() })
	spin(func(i int) {
		if i%2 == 0 {
			_, _ = p.SetNext(track(ids[i%3]))
			return
		}
		p.ClearNext()
	})
	spin(func(i int) { _ = p.State() })
	var out audio.Frame
	deadline := time.Now().Add(600 * time.Millisecond)
	for time.Now().Before(deadline) {
		p.NextFrame(&out)
		time.Sleep(time.Millisecond)
	}
	close(stop)
	wg.Wait()
	assertConsistentEventLog(t, rec)
}
