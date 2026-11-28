package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/guohuiyuan/go-music-api/service"
	"github.com/guohuiyuan/music-lib/model"
)

func init() {
	gin.SetMode(gin.TestMode)
}

// searchTestEngine mounts the exact same search handlers as the production
// router on both entry points, without importing the router package (which
// itself imports handler and would create an import cycle in tests).
func searchTestEngine() *gin.Engine {
	engine := gin.New()
	engine.GET("/api/v1/music/search", UnifiedSearch)
	engine.GET("/music/search", UnifiedSearch)
	engine.GET("/api/v1/music/url", GetMusicUrl)
	return engine
}

// withFakeSearchFuncs swaps the service search seam for deterministic fakes
// and restores the real factory when the test finishes.
func withFakeSearchFuncs(t *testing.T, fakes map[string]service.SearchFunc) {
	t.Helper()
	original := service.SearchFuncForTest()
	t.Cleanup(func() { service.SetSearchFuncForTest(original) })
	service.SetSearchFuncForTest(func(source string) service.SearchFunc {
		if fn, ok := fakes[source]; ok {
			return fn
		}
		return nil
	})
}

func TestUnifiedSearchPartialFailureKeepsHealthySources(t *testing.T) {
	withFakeSearchFuncs(t, map[string]service.SearchFunc{
		"healthy": func(keyword string) ([]model.Song, error) {
			return []model.Song{{ID: "h-1", Name: keyword}}, nil
		},
		"broken": func(keyword string) ([]model.Song, error) {
			return nil, errors.New("upstream timeout")
		},
	})

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet,
		"/api/v1/music/search?q=test&sources=healthy&sources=broken", nil)
	searchTestEngine().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}

	var response struct {
		Code int `json:"code"`
		Data struct {
			Songs []model.Song `json:"songs"`
			// Decode the generic source status payload loosely so the test does
			// not depend on the concrete service struct layout.
			Sources []struct {
				Source string `json:"source"`
				OK     bool   `json:"ok"`
				Error  string `json:"error"`
			} `json:"sources"`
			FailedSources  []string `json:"failed_sources"`
			SuccessSources []string `json:"success_sources"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if len(response.Data.Songs) != 1 || response.Data.Songs[0].ID != "h-1" {
		t.Fatalf("healthy source result missing: %#v", response.Data.Songs)
	}
	if len(response.Data.Sources) != 2 {
		t.Fatalf("want status for both sources, got %#v", response.Data.Sources)
	}
	statusBySource := map[string]struct {
		OK    bool
		Error string
	}{}
	for _, status := range response.Data.Sources {
		statusBySource[status.Source] = struct {
			OK    bool
			Error string
		}{OK: status.OK, Error: status.Error}
	}
	if !statusBySource["healthy"].OK {
		t.Fatal("healthy source must be reported OK")
	}
	if statusBySource["broken"].OK || statusBySource["broken"].Error == "" {
		t.Fatalf("broken source must carry its error, got %#v", statusBySource["broken"])
	}
	if len(response.Data.FailedSources) != 1 || response.Data.FailedSources[0] != "broken" {
		t.Fatalf("failed_sources = %#v, want [broken]", response.Data.FailedSources)
	}
	if len(response.Data.SuccessSources) != 1 || response.Data.SuccessSources[0] != "healthy" {
		t.Fatalf("success_sources = %#v, want [healthy]", response.Data.SuccessSources)
	}
}

// TestUnifiedSearchRoutesBehaveIdentically guarantees the versioned and
// compatibility entry points share one handler and therefore one response
// shape, including per-source failure reporting.
func TestUnifiedSearchRoutesBehaveIdentically(t *testing.T) {
	withFakeSearchFuncs(t, map[string]service.SearchFunc{
		"healthy": func(keyword string) ([]model.Song, error) {
			return []model.Song{{ID: "h-9", Name: keyword}}, nil
		},
		"broken": func(keyword string) ([]model.Song, error) {
			return nil, errors.New("boom")
		},
	})

	paths := []string{
		"/api/v1/music/search?q=test&sources=healthy&sources=broken",
		"/music/search?q=test&sources=healthy&sources=broken",
	}
	bodies := make([]string, len(paths))
	for i, path := range paths {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		searchTestEngine().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, body = %s", path, recorder.Code, recorder.Body.String())
		}
		bodies[i] = recorder.Body.String()
	}

	var first, second map[string]interface{}
	if err := json.Unmarshal([]byte(bodies[0]), &first); err != nil {
		t.Fatalf("decode first body: %v", err)
	}
	if err := json.Unmarshal([]byte(bodies[1]), &second); err != nil {
		t.Fatalf("decode second body: %v", err)
	}
	firstData := first["data"].(map[string]interface{})
	secondData := second["data"].(map[string]interface{})
	if len(firstData["sources"].([]interface{})) != len(secondData["sources"].([]interface{})) {
		t.Fatalf("route source statuses diverge:\n%s\n%s", bodies[0], bodies[1])
	}
	if len(firstData["failed_sources"].([]interface{})) != 1 ||
		len(secondData["failed_sources"].([]interface{})) != 1 {
		t.Fatalf("both routes must report the failed source:\n%s\n%s", bodies[0], bodies[1])
	}
}

// TestUnifiedSearchLinkPathOmitsAggregationStatus ensures share-link parsing
// keeps its original single-source semantics and never reports aggregated
// platform statuses.
func TestUnifiedSearchLinkPathOmitsAggregationStatus(t *testing.T) {
	recorder := httptest.NewRecorder()
	// An unrecognized link host fails source detection, but a link request
	// must never carry aggregated source status fields.
	request := httptest.NewRequest(http.MethodGet,
		"/api/v1/music/search?q=https%3A%2F%2Fexample.org%2Ftrack%2F1", nil)
	searchTestEngine().ServeHTTP(recorder, request)

	if recorder.Code == http.StatusOK {
		var response map[string]interface{}
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err == nil {
			if data, ok := response["data"].(map[string]interface{}); ok {
				if _, exists := data["sources"]; exists {
					t.Fatalf("link parsing must not include aggregated sources: %s", recorder.Body.String())
				}
			}
		}
	}
}
