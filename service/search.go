package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/guohuiyuan/music-lib/model"
)

// SourceSearchTimeout bounds how long a single upstream platform search may
// block the aggregated response. Provider calls in music-lib do not accept a
// context, so the timeout is enforced from the caller side instead of leaving
// a hung platform goroutine behind forever.
const SourceSearchTimeout = 20 * time.Second

// SourceStatus reports how one platform behaved during an aggregated request.
// Every requested source appears exactly once, so callers can always tell
// successful platforms apart from failed ones.
type SourceStatus struct {
	Source string `json:"source"`
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
}

// SearchAggregation holds the partial results of a multi-platform search.
// Platforms that fail never prevent the remaining platforms from contributing
// their results.
type SearchAggregation struct {
	Songs     []model.Song
	Playlists []model.Playlist
	Albums    []model.Playlist
	Sources   []SourceStatus
}

// searchFuncFor / playlistSearchFuncFor / albumSearchFuncFor indirections keep
// the default factory behaviour in production while letting tests inject
// deterministic fakes without performing any network access.
var (
	searchFuncFor         = GetSearchFunc
	playlistSearchFuncFor = GetPlaylistSearchFunc
	albumSearchFuncFor    = GetAlbumSearchFunc
)

// SearchFuncForTest returns the currently installed song-search resolver. It
// exists so tests can swap in fakes and restore the real factory afterwards.
func SearchFuncForTest() func(string) SearchFunc {
	return searchFuncFor
}

// SetSearchFuncForTest replaces the song-search resolver. Production code must
// keep using the default factory; this hook is test-only.
func SetSearchFuncForTest(fn func(string) SearchFunc) {
	if fn == nil {
		fn = GetSearchFunc
	}
	searchFuncFor = fn
}

// SearchAll runs the song search for every requested source concurrently.
// Each source is fully isolated: a panic, timeout or error from one platform
// is captured as a failed SourceStatus and cannot affect the others. The
// context allows the whole aggregation to converge on request cancellation or
// process shutdown.
func SearchAll(ctx context.Context, keyword string, sources []string) SearchAggregation {
	return aggregateSources(ctx, sources, func(source string) (songs []model.Song, playlists, albums []model.Playlist, err error) {
		fn := searchFuncFor(source)
		if fn == nil {
			return nil, nil, nil, errors.New("unsupported source")
		}
		res, err := fn(keyword)
		if err != nil {
			return nil, nil, nil, err
		}
		for i := range res {
			res[i].Source = source
		}
		return res, nil, nil, nil
	})
}

// SearchPlaylists runs the playlist search for every requested source
// concurrently with the same failure-isolation guarantees as SearchAll.
func SearchPlaylists(ctx context.Context, keyword string, sources []string) SearchAggregation {
	return aggregateSources(ctx, sources, func(source string) (songs []model.Song, playlists, albums []model.Playlist, err error) {
		fn := playlistSearchFuncFor(source)
		if fn == nil {
			return nil, nil, nil, errors.New("unsupported source")
		}
		res, err := fn(keyword)
		if err != nil {
			return nil, nil, nil, err
		}
		for i := range res {
			res[i].Source = source
		}
		return nil, res, nil, nil
	})
}

// SearchAlbums runs the album search for every requested source concurrently
// with the same failure-isolation guarantees as SearchAll.
func SearchAlbums(ctx context.Context, keyword string, sources []string) SearchAggregation {
	return aggregateSources(ctx, sources, func(source string) (songs []model.Song, playlists, albums []model.Playlist, err error) {
		fn := albumSearchFuncFor(source)
		if fn == nil {
			return nil, nil, nil, errors.New("unsupported source")
		}
		res, err := fn(keyword)
		if err != nil {
			return nil, nil, nil, err
		}
		for i := range res {
			res[i].Source = source
		}
		return nil, nil, res, nil
	})
}

type sourceSearchResult struct {
	songs     []model.Song
	playlists []model.Playlist
	albums    []model.Playlist
	status    SourceStatus
}

type sourceSearchFunc func(source string) (songs []model.Song, playlists, albums []model.Playlist, err error)

func aggregateSources(ctx context.Context, sources []string, search sourceSearchFunc) SearchAggregation {
	results := make([]sourceSearchResult, len(sources))
	var wg sync.WaitGroup

	for index, rawSource := range sources {
		source := strings.TrimSpace(rawSource)
		results[index] = sourceSearchResult{
			status: SourceStatus{Source: source, Name: GetSourceDescription(source)},
		}
		if source == "" {
			results[index].status.Error = "empty source"
			continue
		}

		wg.Add(1)
		go func(index int, source string) {
			defer wg.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					results[index].status.OK = false
					results[index].status.Error = formatPanic(recovered)
				}
			}()

			done := make(chan struct{})
			var songs []model.Song
			var playlists []model.Playlist
			var albums []model.Playlist
			var callErr error

			go func() {
				defer close(done)
				defer func() {
					if recovered := recover(); recovered != nil {
						callErr = errors.New(formatPanic(recovered))
					}
				}()
				songs, playlists, albums, callErr = search(source)
			}()

			timer := time.NewTimer(SourceSearchTimeout)
			defer timer.Stop()

			select {
			case <-done:
			case <-timer.C:
				callErr = errors.New("source search timed out")
			case <-ctx.Done():
				callErr = ctx.Err()
			}

			if callErr != nil {
				results[index].status.OK = false
				results[index].status.Error = callErr.Error()
				return
			}
			results[index].songs = songs
			results[index].playlists = playlists
			results[index].albums = albums
			results[index].status.OK = true
		}(index, source)
	}
	wg.Wait()

	aggregation := SearchAggregation{
		Sources: make([]SourceStatus, 0, len(results)),
	}
	for _, result := range results {
		aggregation.Sources = append(aggregation.Sources, result.status)
		if !result.status.OK {
			continue
		}
		aggregation.Songs = append(aggregation.Songs, result.songs...)
		aggregation.Playlists = append(aggregation.Playlists, result.playlists...)
		aggregation.Albums = append(aggregation.Albums, result.albums...)
	}
	return aggregation
}

func formatPanic(recovered interface{}) string {
	switch value := recovered.(type) {
	case error:
		return "source panic: " + value.Error()
	case string:
		return "source panic: " + value
	default:
		return "source panic: " + fmt.Sprint(value)
	}
}
