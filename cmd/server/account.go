package main

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

// AccountStore is the minimal persistence interface required by /v1/me.
type AccountStore interface {
	UpsertUser(ctx context.Context, principalID, authProvider string) (store.UserAccount, error)
}

type capabilitiesConfig struct {
	AuthEnabled             bool
	Persistence             string
	WalkthroughsEnabled     bool
	CodeWalkthroughsEnabled bool
	AIWalkthroughsEnabled   bool
	AIBudgetAvailable       func(context.Context) bool
	GitHubOAuthEnabled      bool
}

type capabilitiesResponse struct {
	AuthEnabled             bool   `json:"auth_enabled"`
	Persistence             string `json:"persistence"`
	WalkthroughsEnabled     bool   `json:"walkthroughs_enabled"`
	CodeWalkthroughsEnabled bool   `json:"code_walkthroughs_enabled"`
	AIWalkthroughsEnabled   bool   `json:"ai_walkthroughs_enabled"`
	AIBudgetAvailable       bool   `json:"ai_budget_available"`
	GitHubOAuthEnabled      bool   `json:"github_oauth_enabled"`
	Authenticated           bool   `json:"authenticated"`
}

func handleCapabilities(cfg capabilitiesConfig) http.Handler {
	persistence := cfg.Persistence
	if persistence == "" {
		persistence = "disk"
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, authenticated := auth.FromContext(r.Context())
		budgetOK := false
		if cfg.AIWalkthroughsEnabled && cfg.AIBudgetAvailable != nil {
			bctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			budgetOK = cfg.AIBudgetAvailable(bctx)
			cancel()
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(capabilitiesResponse{
			AuthEnabled:             cfg.AuthEnabled,
			Persistence:             persistence,
			WalkthroughsEnabled:     cfg.WalkthroughsEnabled,
			CodeWalkthroughsEnabled: true,
			AIWalkthroughsEnabled:   cfg.AIWalkthroughsEnabled,
			AIBudgetAvailable:       budgetOK,
			GitHubOAuthEnabled:      cfg.GitHubOAuthEnabled,
			Authenticated:           authenticated,
		})
	})
}

func handleMe(accounts AccountStore) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		principal, ok := auth.FromContext(r.Context())
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": "Sign in to continue.",
				"code":  "authentication_required",
			})
			return
		}
		if accounts == nil {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(store.UserAccount{
				PrincipalID:  principal.ID,
				AuthProvider: principal.Kind,
				CreatedAt:    time.Now().UTC(),
			})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		account, err := accounts.UpsertUser(ctx, principal.ID, principal.Kind)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": "Account storage is temporarily unavailable.",
				"code":  "storage_unavailable",
			})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(account)
	})
}
