package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/telemetry"
)

type diagnosticFeed struct{}

func (diagnosticFeed) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"repos":[]}`)) }
}
func (diagnosticFeed) SearchHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"results":[]}`)) }
}

func TestObservedRouterPreservesWireAndLogsEveryRoute(t *testing.T) {
	for _, tc := range []struct {
		method, path, pattern string
		status                int
	}{
		{"GET", "/healthz", "GET /healthz", 200},
		{"GET", "/v1/feed", "GET /v1/feed", 200},
		{"GET", "/v1/repos/search?q=query-secret", "GET /v1/repos/search", 200},
		{"GET", "/v1/repos/owner-secret%2Frepo-secret/preview", "GET /v1/repos/{id}/preview", 503},
		{"GET", "/v1/repos/owner-secret/repo-secret/preview", "GET /v1/repos/{owner}/{name}/preview", 503},
		{"POST", "/v1/repos/owner-secret/repo-secret/walkthrough", "POST /v1/repos/{owner}/{name}/walkthrough", 401},
		{"GET", "/v1/walkthroughs/id-secret", "GET /v1/walkthroughs/{id}", 401},
		{"POST", "/v1/repos/owner-secret/repo-secret/walkthrough", "POST /v1/repos/{owner}/{name}/walkthrough", 503},
		{"GET", "/v1/walkthroughs/id-secret", "GET /v1/walkthroughs/{id}", 503},
		{"GET", "/path-secret", "unmatched", 404},
		{"POST", "/healthz", "unmatched", 405},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			var logs bytes.Buffer
			plain := newAuthenticatedRouter(diagnosticFeed{}, &analysis.Service{}, nil)
			observed := newObservedRouter(slog.New(slog.NewJSONHandler(&logs, nil)), diagnosticFeed{}, &analysis.Service{}, nil, nil)
			before, after := httptest.NewRecorder(), httptest.NewRecorder()
			for _, pair := range []struct {
				h http.Handler
				w *httptest.ResponseRecorder
			}{{plain, before}, {observed, after}} {
				req := httptest.NewRequest(tc.method, "http://host-secret"+tc.path, strings.NewReader("body-secret"))
				if tc.status != 401 {
					req.Header.Set("Authorization", "Bearer token-secret")
				}
				req.Header.Set("Cookie", "cookie-secret")
				req.Header.Set("X-Request-ID", "forged-secret")
				pair.h.ServeHTTP(pair.w, req)
			}
			id := after.Header().Get("X-Request-ID")
			if len(id) != 32 {
				t.Errorf("request ID = %q", id)
			}
			after.Header().Del("X-Request-ID")
			if after.Code != tc.status || before.Code != after.Code || before.Body.String() != after.Body.String() || !reflect.DeepEqual(before.Header(), after.Header()) {
				t.Fatalf("response changed: before %d %v %q; after %d %v %q", before.Code, before.Header(), before.Body.String(), after.Code, after.Header(), after.Body.String())
			}
			if strings.Contains(logs.String(), "secret") {
				t.Errorf("sensitive value logged: %s", logs.String())
			}
			var event map[string]any
			decoder := json.NewDecoder(&logs)
			if err := decoder.Decode(&event); err != nil {
				t.Fatal(err)
			}
			if event["route"] != tc.pattern || event["status"] != float64(tc.status) || event["bytes"] != float64(after.Body.Len()) || event["request_id"] != id {
				t.Errorf("event = %v", event)
			}
			if err := decoder.Decode(&event); err != io.EOF {
				t.Errorf("extra event: %v", err)
			}
		})
	}
}

type correlatedFeed struct{ id string }

func (f *correlatedFeed) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { f.id = telemetry.RequestID(r.Context()) }
}

func TestObservedRouterPassesCorrelationToService(t *testing.T) {
	var logs bytes.Buffer
	feed := &correlatedFeed{}
	h := newObservedRouter(slog.New(slog.NewJSONHandler(&logs, nil)), feed, &analysis.Service{}, nil, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/v1/feed", nil))
	if feed.id == "" || feed.id != w.Header().Get("X-Request-ID") {
		t.Fatalf("service ID %q != response %q", feed.id, w.Header().Get("X-Request-ID"))
	}
}
