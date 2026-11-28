package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func urlTestEngine() *gin.Engine {
	engine := gin.New()
	engine.GET("/api/v1/music/url", GetMusicUrl)
	return engine
}

// TestGetMusicUrlRejectsUnsupportedQuality verifies an unrecognized tier
// returns an explicit error instead of silently degrading to auto.
func TestGetMusicUrlRejectsUnsupportedQuality(t *testing.T) {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet,
		"/api/v1/music/url?source=netease&id=1&quality=not-a-real-tier", nil)
	urlTestEngine().ServeHTTP(recorder, request)

	if recorder.Code == http.StatusOK {
		t.Fatalf("unsupported quality must not return 200: %s", recorder.Body.String())
	}
	var response struct {
		Msg string `json:"msg"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode error response: %v", err)
	}
	if response.Msg == "" {
		t.Fatal("error response must explain the rejected tier")
	}
}

// TestGetMusicUrlRejectsTierUnsupportedBySource verifies a valid tier that the
// requested source does not offer is rejected explicitly rather than coerced.
func TestGetMusicUrlRejectsTierUnsupportedBySource(t *testing.T) {
	recorder := httptest.NewRecorder()
	// "spatial" is not part of kuwo's quality catalog.
	request := httptest.NewRequest(http.MethodGet,
		"/api/v1/music/url?source=kuwo&id=1&quality=spatial", nil)
	urlTestEngine().ServeHTTP(recorder, request)

	if recorder.Code == http.StatusOK {
		t.Fatalf("source-unsupported tier must not return 200: %s", recorder.Body.String())
	}
}
