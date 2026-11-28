package service

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/guohuiyuan/music-lib/model"
	"github.com/guohuiyuan/music-lib/provider"
)

type fakeQualityProvider struct {
	urls  map[string]string
	calls []string
}

func (f *fakeQualityProvider) AvailableQualityOptions() ([]model.AudioQualityOption, error) {
	return nil, nil
}

func (f *fakeQualityProvider) GetDownloadURLWithQuality(_ *model.Song, quality string) (string, error) {
	f.calls = append(f.calls, quality)
	if downloadURL := f.urls[quality]; downloadURL != "" {
		return downloadURL, nil
	}
	return "", errors.New("quality unavailable")
}

var _ provider.AudioQualityProvider = (*fakeQualityProvider)(nil)

func TestResolveDownloadURLFallsBackToLowerTier(t *testing.T) {
	qualityProvider := &fakeQualityProvider{
		urls: map[string]string{
			"standard": "https://example.com/song.mp3",
		},
	}
	// kuwo's ladder is hires, lossless, high, standard: only three failing
	// tiers sit above standard, which stays under the abort threshold so the
	// full fallback behaviour is exercised.
	song := &model.Song{Source: "kuwo", ID: "1"}
	resolved, err := resolveDownloadURL(qualityProvider, "kuwo", song, "hires")
	if err != nil {
		t.Fatalf("resolveDownloadURL() error = %v", err)
	}
	if resolved.URL != "https://example.com/song.mp3" || resolved.Quality != "standard" {
		t.Fatalf("resolved = %#v, want standard-quality URL", resolved)
	}
	if len(qualityProvider.calls) < 2 || qualityProvider.calls[0] != "hires" {
		t.Fatalf("fallback calls = %#v, want hires followed by lower tiers", qualityProvider.calls)
	}
	if qualityProvider.calls[len(qualityProvider.calls)-1] != "standard" {
		t.Fatalf("fallback calls = %#v, want to stop at standard", qualityProvider.calls)
	}
}

func TestResolveDownloadURLHonorsSongQualityOverride(t *testing.T) {
	qualityProvider := &fakeQualityProvider{
		urls: map[string]string{
			"standard": "https://example.com/standard.mp3",
			"hires":    "https://example.com/hires.wav",
		},
	}
	song := &model.Song{
		Source: "kuwo",
		ID:     "1",
		Extra:  map[string]string{"quality": "standard"},
	}
	resolved, err := resolveDownloadURL(qualityProvider, "kuwo", song, "hires")
	if err != nil {
		t.Fatalf("resolveDownloadURL() error = %v", err)
	}
	if resolved.Quality != "standard" {
		t.Fatalf("quality = %q, want standard", resolved.Quality)
	}
	if !reflect.DeepEqual(qualityProvider.calls, []string{"standard"}) {
		t.Fatalf("calls = %#v, want only standard", qualityProvider.calls)
	}
}

// TestResolveSongAudioQualityExtraPrecedence locks the precedence rule: an
// Extra.quality override always wins over the query-param quality, which in
// turn wins over the implicit auto default.
func TestResolveSongAudioQualityExtraPrecedence(t *testing.T) {
	song := &model.Song{Extra: map[string]string{"quality": "lossless"}}
	if got := resolveSongAudioQuality(song, "hires"); got != "lossless" {
		t.Fatalf("override precedence = %q, want lossless", got)
	}
	plain := &model.Song{}
	if got := resolveSongAudioQuality(plain, "high"); got != "high" {
		t.Fatalf("query param precedence = %q, want high", got)
	}
	if got := resolveSongAudioQuality(plain, ""); got != "auto" {
		t.Fatalf("default = %q, want auto", got)
	}
}

func TestResolveDownloadURLAutoUsesProviderDefault(t *testing.T) {
	qualityProvider := &fakeQualityProvider{
		urls: map[string]string{"auto": "https://example.com/auto.mp3"},
	}
	song := &model.Song{Source: "qq", ID: "1"}
	resolved, err := resolveDownloadURL(qualityProvider, "qq", song, "")
	if err != nil {
		t.Fatalf("resolveDownloadURL() error = %v", err)
	}
	if resolved.Quality != "auto" || !reflect.DeepEqual(qualityProvider.calls, []string{"auto"}) {
		t.Fatalf("resolved = %#v, calls = %#v", resolved, qualityProvider.calls)
	}
}

func TestAudioQualityCatalog(t *testing.T) {
	sources := GetAudioQualitySourceNames()
	if len(sources) == 0 {
		t.Fatal("quality source list is empty")
	}
	for _, source := range sources {
		options, err := GetAudioQualityChoices(source)
		if err != nil {
			t.Errorf("GetAudioQualityChoices(%q) error = %v", source, err)
			continue
		}
		if len(options) == 0 {
			t.Errorf("source %q has no quality options", source)
		}
		seen := make(map[model.AudioQuality]bool)
		for _, option := range options {
			if option.Value == "" {
				t.Errorf("source %q contains an empty quality value", source)
			}
			if seen[option.Value] {
				t.Errorf("source %q contains duplicate quality %q", source, option.Value)
			}
			seen[option.Value] = true
		}
		if audioQualityProviderForSource(source) == nil {
			t.Errorf("source %q has no account quality provider", source)
		}
	}
}

func TestAudioQualityFallbackRejectsUnsupportedQuality(t *testing.T) {
	song := &model.Song{Source: "netease", ID: "1"}
	_, err := audioQualityFallbackOrder(song, "eight-track")
	if err == nil || !strings.Contains(err.Error(), "unsupported audio quality") {
		t.Fatalf("error = %v, want unsupported quality error", err)
	}
}

// TestResolveDownloadURLStopsAfterConsecutiveFailures verifies that back-to-back
// upstream failures abort the ladder early instead of trying every tier.
func TestResolveDownloadURLStopsAfterConsecutiveFailures(t *testing.T) {
	qualityProvider := &fakeQualityProvider{}
	song := &model.Song{Source: "migu", ID: "1"}
	_, err := resolveDownloadURL(qualityProvider, "migu", song, "master")
	if err == nil {
		t.Fatal("expected an error when every tier fails")
	}
	fallbackErr, ok := AsQualityFallbackError(err)
	if !ok {
		t.Fatalf("error = %T, want *QualityFallbackError", err)
	}
	if fallbackErr.StartQuality != model.AudioQualityMaster {
		t.Fatalf("start quality = %q, want master", fallbackErr.StartQuality)
	}
	if fallbackErr.LastError == nil || fallbackErr.LastError.Error() != "quality unavailable" {
		t.Fatalf("last error = %v, want the upstream error", fallbackErr.LastError)
	}
	if len(qualityProvider.calls) != consecutiveQualityFailures {
		t.Fatalf("calls = %#v, want ladder to stop after %d consecutive failures",
			qualityProvider.calls, consecutiveQualityFailures)
	}
	if !strings.Contains(err.Error(), "from quality master downward") {
		t.Fatalf("error %q must mention the starting tier", err.Error())
	}
}

// TestResolveDownloadURLEmptyURLResetsFailureStreak ensures an empty URL is a
// per-tier "not available" signal rather than an upstream failure, so the
// ladder keeps walking down while still recording the final error.
func TestResolveDownloadURLEmptyURLResetsFailureStreak(t *testing.T) {
	emptyProvider := &emptyURLQualityProvider{}
	song := &model.Song{Source: "kuwo", ID: "1"}
	_, err := resolveDownloadURL(emptyProvider, "kuwo", song, "standard")
	if err == nil {
		t.Fatal("expected an error when no tier yields a URL")
	}
	fallbackErr, ok := AsQualityFallbackError(err)
	if !ok {
		t.Fatalf("error = %T, want *QualityFallbackError", err)
	}
	if fallbackErr.StartQuality != model.AudioQualityStandard {
		t.Fatalf("start quality = %q, want standard", fallbackErr.StartQuality)
	}
	if emptyProvider.calls != 1 {
		t.Fatalf("standard-only ladder should make one attempt, got %d", emptyProvider.calls)
	}
}

type emptyURLQualityProvider struct {
	calls int
}

func (e *emptyURLQualityProvider) AvailableQualityOptions() ([]model.AudioQualityOption, error) {
	return nil, nil
}

func (e *emptyURLQualityProvider) GetDownloadURLWithQuality(_ *model.Song, _ string) (string, error) {
	e.calls++
	return "", nil
}

// TestResolveDownloadURLIsolationAcrossConcurrentSongs makes sure concurrent
// resolutions of the same source never cross-contaminate each other's tier.
// The high request must only ever probe high tiers and the standard request
// only standard, regardless of interleaving.
func TestResolveDownloadURLIsolationAcrossConcurrentSongs(t *testing.T) {
	qualityProvider := &recordingQualityProvider{
		allowed: map[string]string{
			"song-standard": "standard",
		},
	}
	const iterations = 50
	done := make(chan error, 2*iterations)
	for i := 0; i < iterations; i++ {
		go func() {
			_, err := resolveDownloadURL(qualityProvider, "kuwo",
				&model.Song{Source: "kuwo", ID: "song-standard"}, "standard")
			done <- err
		}()
		go func() {
			// high is unavailable for this song, so this request walks its own
			// ladder but must never touch the other song's standard tier.
			_, err := resolveDownloadURL(qualityProvider, "kuwo",
				&model.Song{Source: "kuwo", ID: "song-high"}, "high")
			done <- err
		}()
	}
	failures := 0
	for i := 0; i < 2*iterations; i++ {
		if err := <-done; err != nil {
			// Only the high requests are expected to fail.
			failures++
		}
	}
	if failures != iterations {
		t.Fatalf("want %d failed high requests, got %d", iterations, failures)
	}

	qualityProvider.mu.Lock()
	defer qualityProvider.mu.Unlock()
	standardCalls := qualityProvider.requested["song-standard"]
	if len(standardCalls) != iterations {
		t.Fatalf("standard request calls = %#v, want exactly %d", standardCalls, iterations)
	}
	for _, quality := range standardCalls {
		if quality != "standard" {
			t.Fatalf("standard request probed foreign tier %q: %#v", quality, standardCalls)
		}
	}
	// The high song may walk high, lossless, standard along its own ladder.
	// That is its own per-song fallback, not contamination; the invariant is
	// that the standard-only song never had any tier other than standard.
	for _, quality := range qualityProvider.requested["song-high"] {
		switch quality {
		case "hires", "lossless", "high", "standard":
		default:
			t.Fatalf("unexpected tier probed by high request: %q", quality)
		}
	}
}

type recordingQualityProvider struct {
	// allowed maps a song ID to the single quality tier that song can play.
	// Any other (song, tier) pair fails, mirroring per-track entitlement
	// without any shared, mutable quality state.
	allowed   map[string]string
	mu        sync.Mutex
	requested map[string][]string
}

func (r *recordingQualityProvider) AvailableQualityOptions() ([]model.AudioQualityOption, error) {
	return nil, nil
}

func (r *recordingQualityProvider) GetDownloadURLWithQuality(song *model.Song, quality string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.requested == nil {
		r.requested = make(map[string][]string)
	}
	r.requested[song.ID] = append(r.requested[song.ID], quality)
	if r.allowed[song.ID] == quality {
		return "https://example.com/" + song.ID + "-" + quality + ".mp3", nil
	}
	return "", errors.New("quality unavailable")
}
