package analysis

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestPreviewSchedulerCooldownHasSafeRetryHint(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "180")
		w.WriteHeader(429)
		w.Write([]byte(`{"message":"provider-private-diagnostic"}`))
	}))
	defer upstream.Close()
	limits := githubclient.DefaultScheduleLimits()
	limits.MinInterval = 0
	scheduler, err := githubclient.NewScheduler(limits)
	if err != nil {
		t.Fatal(err)
	}
	defer scheduler.Close()
	service := NewPublicService(githubclient.WithBaseURL(upstream.URL), githubclient.WithScheduler(scheduler))
	mux := http.NewServeMux()
	mux.Handle("GET /v1/repos/{owner}/{name}/preview", service.Handler())
	for range 2 {
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequest("GET", "/v1/repos/owner/project/preview", nil))
		retry, err := strconv.Atoi(response.Header().Get("Retry-After"))
		if response.Code != 503 || err != nil || retry < 1 || retry > 120 {
			t.Fatalf("unsafe scheduler response: %d %s", response.Code, response.Body.String())
		}
		if strings.Contains(response.Body.String(), "provider-private-diagnostic") {
			t.Fatal("provider details exposed")
		}
	}
	if calls.Load() != 1 {
		t.Fatal("separate previews bypassed shared provider cooldown")
	}
}
