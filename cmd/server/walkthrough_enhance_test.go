package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/config"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

type stubEnhancePreview struct {
	preview apimodel.RepoPreview
	input   preview.Input
}

func (s *stubEnhancePreview) Preview(context.Context, string, string) (apimodel.RepoPreview, error) {
	return s.preview, nil
}
func (s *stubEnhancePreview) AttachArchitecture(p *apimodel.RepoPreview) {
	p.Architecture = preview.BuildArchitecture(s.input, p.Kind)
}
func (s *stubEnhancePreview) CachedPreviewInput(int64, string, string) (preview.Input, bool) {
	return s.input, true
}

type memAIStore struct {
	mu        sync.Mutex
	artifacts map[string]store.WalkthroughArtifactRecord
	spent     int64
	userCount map[string]int
	refunds   int
}

func newMemAIStore() *memAIStore {
	return &memAIStore{
		artifacts: map[string]store.WalkthroughArtifactRecord{},
		userCount: map[string]int{},
	}
}

func (m *memAIStore) GetWalkthroughArtifact(_ context.Context, repoID int64, commit, kind string) (store.WalkthroughArtifactRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.artifacts[commit+":"+kind]
	return rec, ok, nil
}
func (m *memAIStore) UpsertWalkthroughArtifact(_ context.Context, rec store.WalkthroughArtifactRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.artifacts[rec.CommitSHA+":"+rec.ArtifactKind] = rec
	return nil
}
func (m *memAIStore) ReserveAIBudget(_ context.Context, _ string, budget, estimate int64, principal, _ string, dailyLimit int, _ time.Time) (bool, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.userCount[principal] >= dailyLimit {
		return false, "user_quota", nil
	}
	if m.spent+estimate > budget {
		return false, "budget_exhausted", nil
	}
	m.userCount[principal]++
	m.spent += estimate
	return true, "", nil
}
func (m *memAIStore) FinalizeAIBudget(_ context.Context, _ string, est, actual int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.spent = max(0, m.spent+(actual-est))
	return nil
}
func (m *memAIStore) RefundAIBudget(_ context.Context, _ string, est int64, principal string, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.spent = max(0, m.spent-est)
	if m.userCount[principal] > 0 {
		m.userCount[principal]--
	}
	m.refunds++
	return nil
}
func (m *memAIStore) AIBudgetAvailable(_ context.Context, _ string, budget, minReq int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.spent+minReq <= budget, nil
}

func TestHandleEnhanceWalkthroughLifecycle(t *testing.T) {
	commit := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	stub := &stubEnhancePreview{
		preview: apimodel.RepoPreview{
			ID: "acme/demo", GitHubID: 777, Owner: "acme", Name: "demo", Slug: "acme/demo",
			Kind: apimodel.KindCLI, Language: "Go", Description: "Fast CLI helper",
			GitHubURL: "https://github.com/acme/demo",
		},
		input: preview.Input{
			Repo: githubclient.Repo{Owner: "acme", Name: "demo", Language: "Go"},
			Inspection: crawler.Inspection{
				Revision: crawler.Revision{Resolved: true, Ref: commit},
				Paths:    []string{"cmd/demo/main.go", "go.mod"},
				Files: []crawler.SourceFile{
					{Path: "cmd/demo/main.go", Content: "package main\nfunc main() {\n\tprintln(\"hi\")\n}\n"},
					{Path: "go.mod", Content: "module github.com/acme/demo\ngo 1.23\n"},
				},
			},
		},
	}

	var mockCalls int
	var mockPayload string
	aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mockCalls++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": mockPayload}}},
			"usage":   map[string]any{"prompt_tokens": 1000, "completion_tokens": 400},
		})
	}))
	defer aiSrv.Close()

	validDraft := `{"beats":[
		{"section_kind":"idea","section_title":"What it does","label":"Practical use","narration":"Demo is a fast command line helper built in Go.","source_path":"metadata","visual_kind":"concept","visual_title":"Demo CLI","lines":["Fast CLI helper in Go"],"focus":1,"cue":"fast command line"},
		{"section_kind":"how","section_title":"Command surface","label":"CLI surface","narration":"You invoke demo from the terminal to run commands.","source_path":"cmd/demo/main.go","visual_kind":"terminal","visual_title":"Command surface","lines":["$ demo","Entry: cmd/demo/main.go"],"focus":1,"cue":"from the terminal"},
		{"section_kind":"how","section_title":"Under the hood","label":"Main entry","narration":"Under the hood main prints a greeting straight from source.","source_path":"cmd/demo/main.go","visual_kind":"source","visual_title":"cmd/demo/main.go","lines":["package main","func main() {"],"focus":1,"cue":"Under the hood"}
	]}`
	hallucinatedDraft := `{"beats":[
		{"section_kind":"idea","section_title":"What it does","label":"Practical use","narration":"Demo is a fast command line helper built in Go.","source_path":"secret/nonexistent.go","visual_kind":"concept","visual_title":"Demo CLI","lines":["Fast CLI helper"],"focus":1,"cue":"fast command line"},
		{"section_kind":"how","section_title":"Command surface","label":"CLI surface","narration":"You invoke demo from the terminal.","source_path":"cmd/demo/main.go","visual_kind":"terminal","visual_title":"Command surface","lines":["$ demo"],"focus":1,"cue":"from the terminal"},
		{"section_kind":"how","section_title":"Under the hood","label":"Main entry","narration":"Under the hood main runs.","source_path":"cmd/demo/main.go","visual_kind":"concept","visual_title":"Main","lines":["cmd/demo/main.go"],"focus":1,"cue":"Under the hood"}
	]}`

	verifier, err := auth.New(config.Config{Auth: auth.Config{OperatorToken: "test-operator-token-32-chars-minimum"}}.Auth, nil)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	aiCfg := config.AIConfig{
		BaseURL: aiSrv.URL, APIKey: "sk-test", Model: "gpt-4o-mini", Provider: "openai",
		BudgetMicros: 50000, MaxRepoMicros: 20000, DailyUserLimit: 1,
		InputMicrosPerMillion: 150000, OutputMicrosPerMillion: 600000,
	}
	mem := newMemAIStore()
	mux := http.NewServeMux()
	mux.Handle("POST /v1/repos/{owner}/{name}/walkthrough/enhance", verifier.Require(handleEnhanceWalkthrough(stub, aiCfg, mem, aiSrv.Client())))

	// 1. Guest -> 401
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/repos/acme/demo/walkthrough/enhance", nil)
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("guest status = %d, want 401", rec.Code)
	}

	// 2. Hallucinated citation -> 422 AND budget refunded!
	mockPayload = hallucinatedDraft
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/repos/acme/demo/walkthrough/enhance", nil)
	req.Header.Set("Authorization", "Bearer test-operator-token-32-chars-minimum")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("hallucinated status = %d, want 422 (body=%s)", rec.Code, rec.Body.String())
	}
	if mem.refunds != 1 || mem.spent != 0 {
		t.Fatalf("expected budget refund after failed verification: refunds=%d spent=%d", mem.refunds, mem.spent)
	}

	// 3. Valid AI response -> 200, cached in Postgres
	mockPayload = validDraft
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/repos/acme/demo/walkthrough/enhance", nil)
	req.Header.Set("Authorization", "Bearer test-operator-token-32-chars-minimum")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var got apimodel.NarratedWalkthrough
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Tier != "ai_enhanced" || len(got.Sections) != 3 {
		t.Fatalf("unexpected response: err=%v got=%+v", err, got)
	}
	callsAfterGen := mockCalls

	// 4. Repeat request -> $0 cache hit (mockCalls unchanged even though DailyUserLimit=1!)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/repos/acme/demo/walkthrough/enhance", nil)
	req.Header.Set("Authorization", "Bearer test-operator-token-32-chars-minimum")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || mockCalls != callsAfterGen {
		t.Fatalf("expected $0 cache hit: status=%d mockCalls=%d (was %d)", rec.Code, mockCalls, callsAfterGen)
	}

	// 5. Unconfigured AI key -> 503
	noKeyMux := http.NewServeMux()
	noKeyMux.Handle("POST /v1/repos/{owner}/{name}/walkthrough/enhance", verifier.Require(handleEnhanceWalkthrough(stub, config.AIConfig{}, newMemAIStore(), nil)))
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/repos/acme/demo/walkthrough/enhance", nil)
	req.Header.Set("Authorization", "Bearer test-operator-token-32-chars-minimum")
	noKeyMux.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured AI status = %d, want 503", rec.Code)
	}
}
