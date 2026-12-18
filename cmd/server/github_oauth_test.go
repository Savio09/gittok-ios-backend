package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/config"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

type memGitHubStore struct {
	mu     sync.Mutex
	states map[string]struct {
		principal string
		expiresAt time.Time
	}
	connections map[string]store.GitHubConnectionRecord
}

func newMemGitHubStore() *memGitHubStore {
	return &memGitHubStore{
		states: map[string]struct {
			principal string
			expiresAt time.Time
		}{},
		connections: map[string]store.GitHubConnectionRecord{},
	}
}

func (m *memGitHubStore) CreateGitHubOAuthState(_ context.Context, state, principalID, _ string, expiresAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.states[state] = struct {
		principal string
		expiresAt time.Time
	}{principal: principalID, expiresAt: expiresAt}
	return nil
}

func (m *memGitHubStore) ConsumeGitHubOAuthState(_ context.Context, state string, now time.Time) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.states[state]
	if !ok || !entry.expiresAt.After(now) {
		delete(m.states, state)
		return "", false, nil
	}
	delete(m.states, state)
	return entry.principal, true, nil
}

func (m *memGitHubStore) UpsertGitHubConnection(_ context.Context, rec store.GitHubConnectionRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec.ConnectedAt = time.Now().UTC()
	rec.UpdatedAt = rec.ConnectedAt
	m.connections[rec.PrincipalID] = rec
	return nil
}

func (m *memGitHubStore) GetGitHubConnection(_ context.Context, principalID string) (store.GitHubConnectionRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.connections[principalID]
	return rec, ok, nil
}

func (m *memGitHubStore) DeleteGitHubConnection(_ context.Context, principalID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.connections, principalID)
	return nil
}

func TestGitHubOAuthFlowAndEncryption(t *testing.T) {
	mockGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/oauth/access_token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"access_token": "gho_super_secret_read_user_token",
				"scope":        "read:user",
			})
		case "/user":
			if r.Header.Get("Authorization") != "Bearer gho_super_secret_read_user_token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       98765,
				"login":    "octocat",
				"html_url": "https://github.com/octocat",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockGH.Close()

	key := bytes.Repeat([]byte{0x42}, 32)
	cfg := config.GitHubOAuthConfig{
		ClientID:          "Iv1.testclient",
		ClientSecret:      "test-secret",
		CallbackURL:       "https://api.gittok.dev/v1/github/oauth/callback",
		EncryptionKey:     key,
		AppRedirectScheme: "dev.gittok.ios://github-oauth",
	}
	mem := newMemGitHubStore()
	svc := newGitHubOAuthService(cfg, mem)
	svc.oauthBase = mockGH.URL
	svc.apiBase = mockGH.URL
	svc.client = mockGH.Client()

	verifier, err := auth.New(auth.Config{OperatorToken: "test-operator-token-32-chars-minimum"}, nil)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /v1/github/connection", verifier.Require(svc.handleGetConnection()))
	mux.Handle("DELETE /v1/github/connection", verifier.Require(svc.handleDeleteConnection()))
	mux.Handle("POST /v1/github/oauth/start", verifier.Require(svc.handleOAuthStart()))
	mux.Handle("GET /v1/github/oauth/callback", svc.handleOAuthCallback())

	// 1. Guest rejected on protected endpoints
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/github/connection"},
		{http.MethodPost, "/v1/github/oauth/start"},
		{http.MethodDelete, "/v1/github/connection"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s guest status = %d, want 401", tc.method, tc.path, rec.Code)
		}
	}

	// 2. Start OAuth -> verify read:user scope and state returned
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/github/oauth/start", nil)
	req.Header.Set("Authorization", "Bearer test-operator-token-32-chars-minimum")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("oauth start status = %d body=%s", rec.Code, rec.Body.String())
	}
	var startResp struct {
		AuthorizeURL string `json:"authorize_url"`
		State        string `json:"state"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &startResp); err != nil || startResp.State == "" {
		t.Fatalf("invalid start response: %v %+v", err, startResp)
	}
	parsedAuth, err := url.Parse(startResp.AuthorizeURL)
	if err != nil || parsedAuth.Query().Get("scope") != "read:user" {
		t.Fatalf("expected scope=read:user in authorize_url, got %q", startResp.AuthorizeURL)
	}

	// 3. Callback exchanges code, encrypts token, redirects to dev.gittok.ios://github-oauth
	rec = httptest.NewRecorder()
	cbReq := httptest.NewRequest(http.MethodGet, "/v1/github/oauth/callback?code=abc123&state="+url.QueryEscape(startResp.State), nil)
	mux.ServeHTTP(rec, cbReq)
	if rec.Code != http.StatusFound {
		t.Fatalf("callback status = %d, want 302", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "dev.gittok.ios://github-oauth?status=connected&login=octocat" {
		t.Fatalf("unexpected callback redirect: %q", loc)
	}

	// Verify stored token is encrypted (not plaintext) and decrypts properly
	stored, found, _ := mem.GetGitHubConnection(context.Background(), "operator:local")
	if !found || bytes.Contains(stored.EncryptedToken, []byte("gho_super_secret")) {
		t.Fatalf("stored token must be encrypted, not plaintext")
	}
	plain, err := config.DecryptToken(key, stored.EncryptedToken)
	if err != nil || plain != "gho_super_secret_read_user_token" {
		t.Fatalf("DecryptToken failed: err=%v plain=%q", err, plain)
	}

	// 4. Replaying same state must redirect with status=error&reason=invalid_state
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, cbReq)
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "status=error&reason=invalid_state") {
		t.Fatalf("expected replayed state error redirect, got %q", loc)
	}

	// 5. GET /v1/github/connection returns @octocat with ZERO token leakage
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/github/connection", nil)
	req.Header.Set("Authorization", "Bearer test-operator-token-32-chars-minimum")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "gho_super_secret") || !strings.Contains(rec.Body.String(), `"github_login":"octocat"`) {
		t.Fatalf("unexpected connection response: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 6. DELETE /v1/github/connection disconnects cleanly
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/v1/github/connection", nil)
	req.Header.Set("Authorization", "Bearer test-operator-token-32-chars-minimum")
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"connected":false`) {
		t.Fatalf("disconnect failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 7. Unconfigured OAuth -> 503 on start
	disabledSvc := newGitHubOAuthService(config.GitHubOAuthConfig{}, mem)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/github/oauth/start", nil)
	req.Header.Set("Authorization", "Bearer test-operator-token-32-chars-minimum")
	verifier.Require(disabledSvc.handleOAuthStart()).ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled OAuth start status = %d, want 503", rec.Code)
	}
}
