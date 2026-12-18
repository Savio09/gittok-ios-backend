package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

type memoryPersonalizationStore struct {
	profiles map[string][]byte
	saved    map[string]map[string]store.SavedRepoRecord
	events   map[string][]store.TriageEventRecord
}

func newMemoryPersonalizationStore() *memoryPersonalizationStore {
	return &memoryPersonalizationStore{
		profiles: map[string][]byte{},
		saved:    map[string]map[string]store.SavedRepoRecord{},
		events:   map[string][]store.TriageEventRecord{},
	}
}

func (m *memoryPersonalizationStore) GetUserProfile(_ context.Context, id string) ([]byte, bool, error) {
	b, ok := m.profiles[id]
	return b, ok, nil
}
func (m *memoryPersonalizationStore) UpsertUserProfile(_ context.Context, id, _ string, b []byte) error {
	m.profiles[id] = append([]byte(nil), b...)
	return nil
}
func (m *memoryPersonalizationStore) ListSavedRepositories(_ context.Context, id string, _ int) ([]store.SavedRepoRecord, error) {
	var out []store.SavedRepoRecord
	for _, r := range m.saved[id] {
		out = append(out, r)
	}
	return out, nil
}
func (m *memoryPersonalizationStore) UpsertSavedRepository(_ context.Context, id, _ string, repoID int64, slug string, snap []byte) error {
	if m.saved[id] == nil {
		m.saved[id] = map[string]store.SavedRepoRecord{}
	}
	m.saved[id][strings.ToLower(slug)] = store.SavedRepoRecord{RepoID: repoID, Slug: slug, SnapshotJSON: append([]byte(nil), snap...)}
	return nil
}
func (m *memoryPersonalizationStore) DeleteSavedRepository(_ context.Context, id, slug string) error {
	delete(m.saved[id], strings.ToLower(slug))
	return nil
}
func (m *memoryPersonalizationStore) InsertTriageEvent(_ context.Context, id, _ string, repoID int64, slug, action string, reasons []string) error {
	ev := store.TriageEventRecord{PrincipalID: id, RepoID: repoID, Slug: slug, Action: action, Reasons: reasons}
	m.events[id] = append([]store.TriageEventRecord{ev}, m.events[id]...)
	return nil
}

func TestPersonalizationEndpointsAuthValidationAndRoundTrip(t *testing.T) {
	token := "operator-test-token-with-32-plus-bytes"
	verifier, err := auth.New(auth.Config{OperatorToken: token}, nil)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	ps := newMemoryPersonalizationStore()
	router := newObservedRouterWithPersonalization(nil, nil, nil, verifier, nil, nil, nil, ps, capabilitiesConfig{AuthEnabled: true, Persistence: "postgres"})

	// 1. Unauthenticated callers get 401 on all personalization endpoints
	for _, tc := range []struct{ method, path string }{
		{"GET", "/v1/profile"},
		{"PUT", "/v1/profile"},
		{"GET", "/v1/saved"},
		{"PUT", "/v1/saved/pocketbase/pocketbase"},
		{"DELETE", "/v1/saved/pocketbase/pocketbase"},
		{"POST", "/v1/events"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth: got %d, want 401", tc.method, tc.path, rec.Code)
		}
	}

	authed := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 2. Invalid enum on PUT /v1/profile -> 422
	if rec := authed("PUT", "/v1/profile", `{"mix":"invalid_mix"}`); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid mix: got %d, want 422", rec.Code)
	}

	// 3. Valid PUT /v1/profile + GET /v1/profile round-trip
	rec := authed("PUT", "/v1/profile", `{"known":["Go","go"],"learning":["Rust"],"mix":"mostly_new","project_types":["CLI","library"],"experience":"small_prs","time_per_week":"under_2h"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /v1/profile: got %d body=%s", rec.Code, rec.Body.String())
	}
	getRec := authed("GET", "/v1/profile", "")
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/profile: got %d", getRec.Code)
	}
	var gotProfile apimodel.Profile
	if err := json.Unmarshal(getRec.Body.Bytes(), &gotProfile); err != nil {
		t.Fatal(err)
	}
	if len(gotProfile.Known) != 1 || gotProfile.Mix != apimodel.MixMostlyNew || len(gotProfile.ProjectTypes) != 2 || gotProfile.ProjectTypes[0] != "cli" {
		t.Fatalf("unexpected profile round-trip: %+v", gotProfile)
	}

	// 4. PUT/GET/DELETE /v1/saved
	if rec := authed("PUT", "/v1/saved/pocketbase/pocketbase", `{"id":"pocketbase/pocketbase","slug":"pocketbase/pocketbase","github_id":510607652,"owner":"pocketbase","name":"pocketbase"}`); rec.Code != http.StatusOK {
		t.Fatalf("PUT /v1/saved: got %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := authed("GET", "/v1/saved", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "pocketbase/pocketbase") {
		t.Fatalf("GET /v1/saved: got %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := authed("DELETE", "/v1/saved/pocketbase/pocketbase", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /v1/saved: got %d", rec.Code)
	}

	// 5. POST /v1/events validation & persistence
	if rec := authed("POST", "/v1/events", `{"repo_id":"pocketbase/pocketbase","action":"skip","reasons":["bogus"]}`); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid event reason: got %d, want 422", rec.Code)
	}
	if rec := authed("POST", "/v1/events", `{"repo_id":"pocketbase/pocketbase","action":"skip","reasons":["setup_too_heavy"]}`); rec.Code != http.StatusNoContent {
		t.Fatalf("POST /v1/events: got %d body=%s", rec.Code, rec.Body.String())
	}
}
