package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/config"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

// GitHubConnectionStore is the narrow persistence interface for read-only GitHub OAuth linking.
type GitHubConnectionStore interface {
	CreateGitHubOAuthState(ctx context.Context, state, principalID, authProvider string, expiresAt time.Time) error
	ConsumeGitHubOAuthState(ctx context.Context, state string, now time.Time) (string, bool, error)
	UpsertGitHubConnection(ctx context.Context, rec store.GitHubConnectionRecord) error
	GetGitHubConnection(ctx context.Context, principalID string) (store.GitHubConnectionRecord, bool, error)
	DeleteGitHubConnection(ctx context.Context, principalID string) error
}

type githubOAuthService struct {
	cfg       config.GitHubOAuthConfig
	store     GitHubConnectionStore
	oauthBase string // default "https://github.com"
	apiBase   string // default "https://api.github.com"
	client    *http.Client
	now       func() time.Time
}

func newGitHubOAuthService(cfg config.GitHubOAuthConfig, st GitHubConnectionStore) *githubOAuthService {
	return &githubOAuthService{
		cfg:       cfg,
		store:     st,
		oauthBase: "https://github.com",
		apiBase:   "https://api.github.com",
		client:    &http.Client{Timeout: 10 * time.Second},
		now:       time.Now,
	}
}

type githubConnectionResponse struct {
	Connected   bool   `json:"connected"`
	GitHubLogin string `json:"github_login,omitempty"`
	ProfileURL  string `json:"profile_url,omitempty"`
	Scope       string `json:"scope,omitempty"`
	ConnectedAt string `json:"connected_at,omitempty"`
}

func (g *githubOAuthService) handleGetConnection() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		principal, ok := auth.FromContext(r.Context())
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Sign in to view connected accounts.", "code": "authentication_required"})
			return
		}
		if g.store == nil {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(githubConnectionResponse{Connected: false})
			return
		}
		rec, found, err := g.store.GetGitHubConnection(r.Context(), principal.ID)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Could not load GitHub connection.", "code": "storage_unavailable"})
			return
		}
		if !found {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(githubConnectionResponse{Connected: false})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(githubConnectionResponse{
			Connected:   true,
			GitHubLogin: rec.GitHubLogin,
			ProfileURL:  rec.ProfileURL,
			Scope:       rec.Scope,
			ConnectedAt: rec.ConnectedAt.UTC().Format(time.RFC3339),
		})
	})
}

func (g *githubOAuthService) handleDeleteConnection() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		principal, ok := auth.FromContext(r.Context())
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Sign in to manage connected accounts.", "code": "authentication_required"})
			return
		}
		if g.store != nil {
			if err := g.store.DeleteGitHubConnection(r.Context(), principal.ID); err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "Could not disconnect GitHub right now.", "code": "storage_unavailable"})
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(githubConnectionResponse{Connected: false})
	})
}

func (g *githubOAuthService) handleOAuthStart() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		principal, ok := auth.FromContext(r.Context())
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Sign in to link your GitHub account.", "code": "authentication_required"})
			return
		}
		if !g.cfg.Enabled() || g.store == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "GitHub account linking is not configured on this server.", "code": "github_oauth_unavailable"})
			return
		}
		nonce := make([]byte, 32)
		if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Could not start GitHub linking.", "code": "entropy_error"})
			return
		}
		state := base64.RawURLEncoding.EncodeToString(nonce)
		if err := g.store.CreateGitHubOAuthState(r.Context(), state, principal.ID, principal.Kind, g.now().UTC().Add(10*time.Minute)); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Could not initialize GitHub linking.", "code": "storage_unavailable"})
			return
		}
		params := url.Values{}
		params.Set("client_id", g.cfg.ClientID)
		params.Set("redirect_uri", g.cfg.CallbackURL)
		params.Set("scope", "read:user")
		params.Set("state", state)
		authorizeURL := strings.TrimRight(g.oauthBase, "/") + "/login/oauth/authorize?" + params.Encode()
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"authorize_url": authorizeURL,
			"state":         state,
		})
	})
}

func (g *githubOAuthService) handleOAuthCallback() http.Handler {
	redirectError := func(w http.ResponseWriter, r *http.Request, reason string) {
		target := g.cfg.AppRedirectScheme + "?status=error&reason=" + url.QueryEscape(reason)
		http.Redirect(w, r, target, http.StatusFound)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !g.cfg.Enabled() || g.store == nil {
			redirectError(w, r, "unavailable")
			return
		}
		if ghErr := r.URL.Query().Get("error"); ghErr != "" {
			redirectError(w, r, ghErr)
			return
		}
		state := strings.TrimSpace(r.URL.Query().Get("state"))
		code := strings.TrimSpace(r.URL.Query().Get("code"))
		if state == "" || code == "" {
			redirectError(w, r, "missing_params")
			return
		}
		principalID, ok, err := g.store.ConsumeGitHubOAuthState(r.Context(), state, g.now().UTC())
		if err != nil || !ok {
			redirectError(w, r, "invalid_state")
			return
		}

		// Exchange authorization code for read:user access token.
		form := url.Values{}
		form.Set("client_id", g.cfg.ClientID)
		form.Set("client_secret", g.cfg.ClientSecret)
		form.Set("code", code)
		form.Set("redirect_uri", g.cfg.CallbackURL)
		tokenReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, strings.TrimRight(g.oauthBase, "/")+"/login/oauth/access_token", strings.NewReader(form.Encode()))
		if err != nil {
			redirectError(w, r, "token_exchange_failed")
			return
		}
		tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		tokenReq.Header.Set("Accept", "application/json")
		tokenResp, err := g.client.Do(tokenReq)
		if err != nil {
			redirectError(w, r, "token_exchange_failed")
			return
		}
		defer tokenResp.Body.Close()
		var tok struct {
			AccessToken string `json:"access_token"`
			Scope       string `json:"scope"`
			Error       string `json:"error"`
		}
		if err := json.NewDecoder(io.LimitReader(tokenResp.Body, 64<<10)).Decode(&tok); err != nil || tok.AccessToken == "" || tok.Error != "" {
			redirectError(w, r, "token_exchange_failed")
			return
		}

		// Fetch verified GitHub user identity.
		userReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, strings.TrimRight(g.apiBase, "/")+"/user", nil)
		if err != nil {
			redirectError(w, r, "user_lookup_failed")
			return
		}
		userReq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
		userReq.Header.Set("Accept", "application/vnd.github+json")
		userReq.Header.Set("User-Agent", "gittok-oauth")
		userResp, err := g.client.Do(userReq)
		if err != nil {
			redirectError(w, r, "user_lookup_failed")
			return
		}
		defer userResp.Body.Close()
		var ghUser struct {
			ID      int64  `json:"id"`
			Login   string `json:"login"`
			HTMLURL string `json:"html_url"`
		}
		if userResp.StatusCode < 200 || userResp.StatusCode >= 300 || json.NewDecoder(io.LimitReader(userResp.Body, 64<<10)).Decode(&ghUser) != nil || ghUser.ID <= 0 || ghUser.Login == "" {
			redirectError(w, r, "user_lookup_failed")
			return
		}
		profileURL := ghUser.HTMLURL
		if profileURL == "" {
			profileURL = "https://github.com/" + ghUser.Login
		}
		scope := tok.Scope
		if scope == "" {
			scope = "read:user"
		}
		encrypted, err := config.EncryptToken(g.cfg.EncryptionKey, tok.AccessToken)
		if err != nil {
			redirectError(w, r, "encryption_failed")
			return
		}
		if err := g.store.UpsertGitHubConnection(r.Context(), store.GitHubConnectionRecord{
			PrincipalID:    principalID,
			GitHubUserID:   ghUser.ID,
			GitHubLogin:    ghUser.Login,
			ProfileURL:     profileURL,
			Scope:          scope,
			EncryptedToken: encrypted,
		}); err != nil {
			redirectError(w, r, "storage_failed")
			return
		}
		target := g.cfg.AppRedirectScheme + "?status=connected&login=" + url.QueryEscape(ghUser.Login)
		http.Redirect(w, r, target, http.StatusFound)
	})
}
