package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/config"
	"github.com/Savio09/gittok-ios-backend/internal/feed"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/sandbox"
	"github.com/Savio09/gittok-ios-backend/internal/store"
	"github.com/Savio09/gittok-ios-backend/internal/telemetry"
)

func newE2EGitHubServer(commit string) *httptest.Server {
	pyproject := "[project]\nname = \"colorama\"\nrequires-python = \">=3.8\"\n"
	initPy := "from .initialise import init\n__version__ = '0.4.6'\n"
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/tartley/colorama":
			_, _ = w.Write([]byte(`{"id":18892209,"owner":{"login":"tartley"},"name":"colorama","full_name":"tartley/colorama","private":false,"language":"Python","description":"Simple cross-platform colored terminal text in Python","html_url":"https://github.com/tartley/colorama","default_branch":"master","stargazers_count":3800,"open_issues_count":12,"license":{"spdx_id":"BSD-3-Clause"},"pushed_at":"2026-12-18T12:00:00Z"}`))
		case "/repos/tartley/colorama/commits/master":
			_, _ = w.Write([]byte(`{"sha":"` + commit + `"}`))
		case "/repos/tartley/colorama/git/trees/" + commit:
			_, _ = w.Write([]byte(`{"sha":"` + commit + `","truncated":false,"tree":[{"path":"pyproject.toml","type":"blob","mode":"100644","size":64},{"path":"colorama/__init__.py","type":"blob","mode":"100644","size":64}]}`))
		case "/repos/tartley/colorama/contents/pyproject.toml":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"type": "file", "path": "pyproject.toml", "encoding": "base64",
				"size": len(pyproject), "content": base64.StdEncoding.EncodeToString([]byte(pyproject)),
			})
		case "/repos/tartley/colorama/contents/colorama/__init__.py":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"type": "file", "path": "colorama/__init__.py", "encoding": "base64",
				"size": len(initPy), "content": base64.StdEncoding.EncodeToString([]byte(initPy)),
			})
		default:
			http.NotFound(w, r)
		}
	}))
}

type e2eMemoryStore struct {
	mu           sync.Mutex
	profiles     map[string][]byte
	saved        map[string][]store.SavedRepoRecord
	events       []store.TriageEventRecord
	observations map[string]store.RuntimeObservationRecord
	jobs         map[string]store.SandboxJobRecord
}

func newE2EMemoryStore() *e2eMemoryStore {
	return &e2eMemoryStore{
		profiles:     map[string][]byte{},
		saved:        map[string][]store.SavedRepoRecord{},
		observations: map[string]store.RuntimeObservationRecord{},
		jobs:         map[string]store.SandboxJobRecord{},
	}
}

func (m *e2eMemoryStore) UpsertUser(_ context.Context, principalID, authProvider string) (store.UserAccount, error) {
	return store.UserAccount{PrincipalID: principalID, AuthProvider: authProvider, CreatedAt: time.Now().UTC()}, nil
}
func (m *e2eMemoryStore) GetUserProfile(_ context.Context, principalID string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.profiles[principalID]
	return b, ok, nil
}
func (m *e2eMemoryStore) UpsertUserProfile(_ context.Context, principalID, _ string, profileJSON []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.profiles[principalID] = append([]byte(nil), profileJSON...)
	return nil
}
func (m *e2eMemoryStore) ListSavedRepositories(_ context.Context, principalID string, _ int) ([]store.SavedRepoRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]store.SavedRepoRecord(nil), m.saved[principalID]...), nil
}
func (m *e2eMemoryStore) UpsertSavedRepository(_ context.Context, principalID, _ string, repoID int64, slug string, snapshotJSON []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saved[principalID] = append(m.saved[principalID], store.SavedRepoRecord{RepoID: repoID, Slug: slug, SnapshotJSON: snapshotJSON, SavedAt: time.Now().UTC()})
	return nil
}
func (m *e2eMemoryStore) DeleteSavedRepository(_ context.Context, principalID, slug string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.saved, principalID)
	return nil
}
func (m *e2eMemoryStore) InsertTriageEvent(_ context.Context, principalID, _ string, repoID int64, slug, action string, reasons []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, store.TriageEventRecord{PrincipalID: principalID, RepoID: repoID, Slug: slug, Action: action, Reasons: reasons, CreatedAt: time.Now().UTC()})
	return nil
}
func (m *e2eMemoryStore) ListRecentTriageEvents(_ context.Context, principalID string, _ int) ([]store.TriageEventRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.TriageEventRecord
	for _, ev := range m.events {
		if ev.PrincipalID == principalID {
			out = append(out, ev)
		}
	}
	return out, nil
}
func (m *e2eMemoryStore) GetRuntimeObservation(_ context.Context, repoID int64, commit string) (store.RuntimeObservationRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.observations[commit]
	return rec, ok, nil
}
func (m *e2eMemoryStore) GetSandboxJobStatus(_ context.Context, repoID int64, commit string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[commit]
	return j.Status, ok, nil
}
func (m *e2eMemoryStore) EnqueueSandboxJob(_ context.Context, repoID int64, commit, slug, recipe string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.jobs[commit]; ok {
		return false, nil
	}
	m.jobs[commit] = store.SandboxJobRecord{RepoID: repoID, CommitSHA: commit, Slug: slug, Recipe: recipe, Status: "queued"}
	return true, nil
}
func (m *e2eMemoryStore) ClaimNextSandboxJob(_ context.Context, workerID string, _ time.Duration) (store.SandboxJobRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, j := range m.jobs {
		if j.Status == "queued" {
			j.Status = "claimed"
			j.WorkerID = workerID
			j.Attempts++
			m.jobs[k] = j
			return j, true, nil
		}
	}
	return store.SandboxJobRecord{}, false, nil
}
func (m *e2eMemoryStore) CompleteSandboxJob(_ context.Context, _ int64, commit, status, errMsg string, obs *store.RuntimeObservationRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[commit]
	j.Status = status
	j.ErrorMessage = errMsg
	m.jobs[commit] = j
	if obs != nil {
		m.observations[commit] = *obs
	}
	return nil
}
func (m *e2eMemoryStore) GetOperationalMetrics(context.Context, string) (store.OperationalMetrics, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return store.OperationalMetrics{
		Users:                1,
		Profiles:             int64(len(m.profiles)),
		TriageActions:        map[string]int64{"skip": 1},
		TopSkipReasons:       map[string]int64{"setup_too_heavy": 1},
		WalkthroughArtifacts: map[string]int64{},
		RuntimeObservations:  int64(len(m.observations)),
		SandboxJobs:          map[string]int64{"completed": 1},
	}, nil
}

type e2eFeedStub struct {
	store *e2eMemoryStore
}

func (f e2eFeedStub) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		items := []apimodel.RepoPreview{
			{ID: "tartley/colorama", Owner: "tartley", Name: "colorama", Slug: "tartley/colorama", Kind: apimodel.KindLibrary, Language: "Python", Description: "Terminal colors", GitHubURL: "https://github.com/tartley/colorama"},
			{ID: "heavy/repo", Owner: "heavy", Name: "repo", Slug: "heavy/repo", Kind: apimodel.KindBackend, Language: "Java", Description: "Heavy backend", GitHubURL: "https://github.com/heavy/repo"},
		}
		if r.URL.Query().Get("mode") == "for_you" {
			if p, ok := auth.FromContext(r.Context()); ok {
				rawProf, _, _ := f.store.GetUserProfile(r.Context(), p.ID)
				var prof apimodel.Profile
				_ = json.Unmarshal(rawProf, &prof)
				evs, _ := f.store.ListRecentTriageEvents(r.Context(), p.ID, 50)
				items = feed.RankForUser(items, &prof, evs)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	}
}

func TestE2ESmokeP1ThroughP7(t *testing.T) {
	const opToken = "e2e-operator-token-32-chars-minimum"
	commit := "841634ed2a0da5d5ac2d867db533da8131266cb2"
	mem := newE2EMemoryStore()
	verifier, err := auth.New(auth.Config{OperatorToken: opToken}, nil)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	ghSrv := newE2EGitHubServer(commit)
	defer ghSrv.Close()
	previewSvc := analysis.NewPublicService(githubclient.WithBaseURL(ghSrv.URL))
	previewSvc.UseSandboxStore(mem)
	worker := newSandboxWorkerHandler(opToken, mem)
	httpMetrics := telemetry.NewCollector()
	metricsHandler := handleInternalMetrics(worker, mem, httpMetrics, func() string { return "2026-12" })
	ghOAuth := newGitHubOAuthService(config.GitHubOAuthConfig{}, nil)

	router := newObservedRouterFull(
		nil, httpMetrics, e2eFeedStub{store: mem}, previewSvc, verifier,
		nil, nil, mem, mem,
		capabilitiesConfig{AuthEnabled: true, Persistence: "postgres", CodeWalkthroughsEnabled: true},
		nil, ghOAuth, worker, metricsHandler,
	)

	// 1. Guest capabilities & 401 gating
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"code_walkthroughs_enabled":true`)) {
		t.Fatalf("capabilities failed: %d %s", rec.Code, rec.Body.String())
	}
	for _, protected := range []string{"/v1/me", "/v1/profile", "/v1/github/connection", "/v1/internal/metrics"} {
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, protected, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("guest %s status = %d, want 401", protected, rec.Code)
		}
	}

	// 2. Signed-in 6-axis profile + Skip event -> personalized For You suppresses skipped repo
	authReq := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		r.Header.Set("Authorization", "Bearer "+opToken)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	if rec = authReq(http.MethodGet, "/v1/me", ""); rec.Code != http.StatusOK {
		t.Fatalf("/v1/me status = %d", rec.Code)
	}
	if rec = authReq(http.MethodPut, "/v1/profile", `{"known":["Python"],"learning":["Go"],"mix":"mostly_familiar","experience":"merged_changes","domains":["CLI & DevTools"],"project_types":["library"],"goals":["contribute_issues"],"time_per_week":"2_to_5h"}`); rec.Code != http.StatusOK {
		t.Fatalf("PUT /v1/profile status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec = authReq(http.MethodPost, "/v1/events", `{"repo_id":"heavy/repo","action":"skip","reasons":["setup_too_heavy"]}`); rec.Code != http.StatusNoContent {
		t.Fatalf("POST /v1/events status = %d body=%s", rec.Code, rec.Body.String())
	}
	rec = authReq(http.MethodGet, "/v1/feed?mode=for_you", "")
	if rec.Code != http.StatusOK || bytes.Contains(rec.Body.Bytes(), []byte(`"heavy/repo"`)) || !bytes.Contains(rec.Body.Bytes(), []byte(`"tartley/colorama"`)) {
		t.Fatalf("personalized For You did not suppress skipped repo: %d %s", rec.Code, rec.Body.String())
	}

	// 3. Preview returns Architecture + NarratedWalkthrough + queued SandboxStatus
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/repos/tartley/colorama/preview", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status = %d body=%s", rec.Code, rec.Body.String())
	}
	var p apimodel.RepoPreview
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if p.Architecture == nil || p.NarratedWalkthrough == nil || len(p.NarratedWalkthrough.Sections) < 4 || p.Sandbox == nil || p.Sandbox.Status != "queued" {
		t.Fatalf("expected Architecture + NarratedWalkthrough + queued Sandbox, got arch=%v nw=%v sandbox=%+v", p.Architecture != nil, p.NarratedWalkthrough != nil, p.Sandbox)
	}

	// 4. Outbound worker claims & completes -> repeat preview hits observed_running cache!
	if rec = authReq(http.MethodPost, "/v1/internal/sandbox/claim", `{"worker_id":"gittok-reader-01"}`); rec.Code != http.StatusOK {
		t.Fatalf("claim status = %d", rec.Code)
	}
	completeBody, _ := json.Marshal(map[string]any{
		"repo_id": 18892209, "commit_sha": commit, "status": "completed",
		"observation": apimodel.RuntimeObservation{
			ObservationID: "0123456789abcdef0123456789abcdef", RepoID: 18892209, Slug: "tartley/colorama",
			Commit: commit, Recipe: "python-import-probe-v1", Command: "python3 -c '<import-probe>'",
			ExitCode: 0, Stdout: "imported: colorama", DurationMS: 95,
			Isolation: sandbox.HardenedIsolationLabel, ObservedAt: time.Now().UTC().Format(time.RFC3339),
			EvidenceMode: apimodel.ObservedRunning,
		},
	})
	if rec = authReq(http.MethodPost, "/v1/internal/sandbox/complete", string(completeBody)); rec.Code != http.StatusOK {
		t.Fatalf("complete status = %d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/repos/tartley/colorama/preview", nil))
	var p2 apimodel.RepoPreview
	_ = json.Unmarshal(rec.Body.Bytes(), &p2)
	if p2.Sandbox == nil || p2.Sandbox.Status != "observed_running" || p2.Sandbox.Observation == nil {
		t.Fatalf("expected observed_running cache hit on repeat preview, got %+v", p2.Sandbox)
	}

	// 5. Operator metrics returns live HTTP + DB counters
	rec = authReq(http.MethodGet, "/v1/internal/metrics", "")
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"runtime_observations":1`)) || !bytes.Contains(rec.Body.Bytes(), []byte(`"total_requests":`)) {
		t.Fatalf("metrics failed: %d %s", rec.Code, rec.Body.String())
	}
}
