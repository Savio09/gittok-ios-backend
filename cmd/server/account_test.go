package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

type stubAccountStore struct {
	upserted []string
	err      error
}

func (s *stubAccountStore) UpsertUser(_ context.Context, principalID, authProvider string) (store.UserAccount, error) {
	if s.err != nil {
		return store.UserAccount{}, s.err
	}
	s.upserted = append(s.upserted, principalID)
	return store.UserAccount{
		PrincipalID:  principalID,
		AuthProvider: authProvider,
		CreatedAt:    time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC),
		HasProfile:   true,
		SavedCount:   2,
	}, nil
}

type stubFeedHandler struct{}

func (stubFeedHandler) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[]}`))
	}
}

func TestGuestVsAuthenticatedAccessBoundaries(t *testing.T) {
	secret := strings.Repeat("k", 40)
	verifier, err := auth.New(auth.Config{OperatorToken: secret}, nil)
	if err != nil {
		t.Fatal(err)
	}
	accounts := &stubAccountStore{}
	dbDown := false
	h := newObservedRouterWithAccounts(
		nil,
		stubFeedHandler{},
		nil,
		verifier,
		func() bool { return true },
		func(context.Context) error {
			if dbDown {
				return errors.New("connection refused")
			}
			return nil
		},
		accounts,
		capabilitiesConfig{AuthEnabled: true, Persistence: "postgres", WalkthroughsEnabled: false},
	)

	// 1. /readyz reports db=ok when DB ping succeeds, and 503 db=down when it fails.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"db":"ok"`) {
		t.Fatalf("/readyz ok: %d %s", w.Code, w.Body.String())
	}
	dbDown = true
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if w.Code != 503 || !strings.Contains(w.Body.String(), `"db":"down"`) {
		t.Fatalf("/readyz down: %d %s", w.Code, w.Body.String())
	}
	dbDown = false

	// 2. Guest /v1/capabilities returns 200 with authenticated=false.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil))
	if w.Code != 200 {
		t.Fatalf("guest capabilities: %d %s", w.Code, w.Body.String())
	}
	var caps capabilitiesResponse
	if err := json.Unmarshal(w.Body.Bytes(), &caps); err != nil || !caps.AuthEnabled || caps.Persistence != "postgres" || caps.Authenticated {
		t.Fatalf("unexpected guest capabilities: %+v err=%v", caps, err)
	}

	// 3. Guest /v1/feed returns 200, but malformed Bearer on /v1/feed returns 401.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/feed", nil))
	if w.Code != 200 {
		t.Fatalf("guest feed: %d", w.Code)
	}
	badFeed := httptest.NewRequest(http.MethodGet, "/v1/feed", nil)
	badFeed.Header.Set("Authorization", "Bearer not-a-valid-token")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, badFeed)
	if w.Code != 401 {
		t.Fatalf("bad bearer on feed must return 401, got %d %s", w.Code, w.Body.String())
	}

	// 4. Guest /v1/me returns 401.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/me", nil))
	if w.Code != 401 || !strings.Contains(w.Body.String(), `"authentication_required"`) {
		t.Fatalf("guest /v1/me: %d %s", w.Code, w.Body.String())
	}

	// 5. Authenticated /v1/me returns 200 and upserts principal.
	meReq := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+secret)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, meReq)
	if w.Code != 200 {
		t.Fatalf("authed /v1/me: %d %s", w.Code, w.Body.String())
	}
	var got store.UserAccount
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.PrincipalID != "operator:local" || !got.HasProfile || got.SavedCount != 2 {
		t.Fatalf("unexpected /v1/me payload: %+v err=%v", got, err)
	}
	if len(accounts.upserted) != 1 {
		t.Fatalf("expected 1 upsert, got %v", accounts.upserted)
	}

	// 6. Authenticated /v1/capabilities reports authenticated=true.
	capReq := httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil)
	capReq.Header.Set("Authorization", "Bearer "+secret)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, capReq)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"authenticated":true`) {
		t.Fatalf("authed capabilities: %d %s", w.Code, w.Body.String())
	}
}
