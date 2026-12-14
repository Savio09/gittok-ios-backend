package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/recording"
)

func TestHostedRecordingRouteRequiresVerifiedCaller(t *testing.T) {
	preview := analysis.NewPublicService()
	preview.UseRecordings(&recording.Store{}, false)
	router := newObservedRouter(nil, nil, preview, nil, nil)
	r := httptest.NewRequest(http.MethodGet, "/v1/repos/o/r/recordings/"+strings.Repeat("a", 64), nil)
	r.Host = "localhost"
	r.RemoteAddr = "127.0.0.1:9000"
	r.Header.Set("X-GitTok-Playback", "1")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("hosted playback gate returned %d", w.Code)
	}
}
