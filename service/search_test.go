package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/guohuiyuan/music-lib/model"
)

// TestAggregateSourcesIsolatesFailures verifies that one failing source never
// prevents the other sources from contributing their results, and that every
// requested source shows up in the status list.
func TestAggregateSourcesIsolatesFailures(t *testing.T) {
	sources := []string{"ok-a", "boom", "ok-b"}
	search := func(source string) ([]model.Song, []model.Playlist, []model.Playlist, error) {
		switch source {
		case "boom":
			return nil, nil, nil, errors.New("upstream exploded")
		case "ok-a":
			return []model.Song{{ID: "a1", Source: source}}, nil, nil, nil
		case "ok-b":
			return []model.Song{{ID: "b1", Source: source}}, nil, nil, nil
		default:
			return nil, nil, nil, errors.New("unexpected source")
		}
	}

	result := aggregateSources(context.Background(), sources, search)

	if len(result.Sources) != len(sources) {
		t.Fatalf("statuses = %#v, want one entry per source", result.Sources)
	}
	if len(result.Songs) != 2 {
		t.Fatalf("songs = %#v, want the two healthy sources to still contribute", result.Songs)
	}
	statusBySource := make(map[string]SourceStatus, len(result.Sources))
	for _, status := range result.Sources {
		statusBySource[status.Source] = status
	}
	if !statusBySource["ok-a"].OK || !statusBySource["ok-b"].OK {
		t.Fatalf("healthy sources must be marked OK: %#v", statusBySource)
	}
	failed := statusBySource["boom"]
	if failed.OK || failed.Error == "" {
		t.Fatalf("failing source must carry its error: %#v", failed)
	}
}

// TestAggregateSourcesSurvivesPanics ensures a panicking platform cannot take
// down the whole aggregated request.
func TestAggregateSourcesSurvivesPanics(t *testing.T) {
	sources := []string{"panic", "calm"}
	search := func(source string) ([]model.Song, []model.Playlist, []model.Playlist, error) {
		if source == "panic" {
			panic("kaboom")
		}
		return []model.Song{{ID: "calm-1", Source: source}}, nil, nil, nil
	}

	result := aggregateSources(context.Background(), sources, search)

	if len(result.Songs) != 1 || result.Songs[0].ID != "calm-1" {
		t.Fatalf("songs = %#v, want only the calm source result", result.Songs)
	}
	var panicStatus SourceStatus
	for _, status := range result.Sources {
		if status.Source == "panic" {
			panicStatus = status
		}
	}
	if panicStatus.OK || panicStatus.Error == "" {
		t.Fatalf("panicking source must be reported as failed: %#v", panicStatus)
	}
}

// TestAggregateSourcesContextCancellation verifies that cancelling the context
// makes the aggregation converge promptly rather than waiting for the full
// per-source timeout.
func TestAggregateSourcesContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	search := func(source string) ([]model.Song, []model.Playlist, []model.Playlist, error) {
		// Simulate a hung upstream that ignores cancellation (music-lib
		// providers do not take a context).
		time.Sleep(2 * time.Second)
		return nil, nil, nil, errors.New("hung")
	}

	cancel()
	start := time.Now()
	result := aggregateSources(ctx, []string{"hung"}, search)
	elapsed := time.Since(start)

	if elapsed > 500*time.Millisecond {
		t.Fatalf("aggregation took %v after cancellation, want it to converge immediately", elapsed)
	}
	if len(result.Sources) != 1 || result.Sources[0].OK {
		t.Fatalf("cancelled source must be marked failed: %#v", result.Sources)
	}
}

// TestSearchAllMarksUnknownSourceFailed makes unsupported platforms explicit
// instead of silently dropping them from the response.
func TestSearchAllMarksUnknownSourceFailed(t *testing.T) {
	result := SearchAll(context.Background(), "anything", []string{"definitely-not-a-source"})
	if len(result.Sources) != 1 {
		t.Fatalf("statuses = %#v, want one entry", result.Sources)
	}
	if result.Sources[0].OK || result.Sources[0].Error == "" {
		t.Fatalf("unknown source must be reported as failed: %#v", result.Sources)
	}
}
