package store

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestGitHubOAuthStateAndConnectionStore(t *testing.T) {
	url := os.Getenv("GITTOK_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set GITTOK_TEST_DATABASE_URL to run live PostgreSQL GitHub store tests")
	}
	ctx := context.Background()
	s, err := Open(ctx, url)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	suffix := time.Now().UTC().Format("20060102150405.000000000")
	principal := "test:gh-user-" + suffix
	state := "test-state-" + suffix
	expiredState := "test-expired-" + suffix
	now := time.Now().UTC()

	t.Cleanup(func() {
		_, _ = s.pool.Exec(context.Background(), `DELETE FROM users WHERE principal_id = $1`, principal)
	})

	// Create and consume single-use state
	if err := s.CreateGitHubOAuthState(ctx, state, principal, "operator", now.Add(10*time.Minute)); err != nil {
		t.Fatalf("CreateGitHubOAuthState: %v", err)
	}
	gotPrincipal, ok, err := s.ConsumeGitHubOAuthState(ctx, state, now)
	if err != nil || !ok || gotPrincipal != principal {
		t.Fatalf("ConsumeGitHubOAuthState: ok=%v principal=%q err=%v", ok, gotPrincipal, err)
	}
	// Replay must fail
	if _, ok, err := s.ConsumeGitHubOAuthState(ctx, state, now); err != nil || ok {
		t.Fatalf("expected replayed state to fail: ok=%v err=%v", ok, err)
	}

	// Expired state must fail
	if err := s.CreateGitHubOAuthState(ctx, expiredState, principal, "operator", now.Add(-1*time.Minute)); err != nil {
		t.Fatalf("CreateGitHubOAuthState (expired): %v", err)
	}
	if _, ok, err := s.ConsumeGitHubOAuthState(ctx, expiredState, now); err != nil || ok {
		t.Fatalf("expected expired state to fail: ok=%v err=%v", ok, err)
	}

	// Connection round-trip
	rec := GitHubConnectionRecord{
		PrincipalID:    principal,
		GitHubUserID:   424242,
		GitHubLogin:    "octocat",
		ProfileURL:     "https://github.com/octocat",
		Scope:          "read:user",
		EncryptedToken: []byte("opaque-ciphertext-bytes"),
	}
	if err := s.UpsertGitHubConnection(ctx, rec); err != nil {
		t.Fatalf("UpsertGitHubConnection: %v", err)
	}
	got, found, err := s.GetGitHubConnection(ctx, principal)
	if err != nil || !found || got.GitHubLogin != "octocat" || got.Scope != "read:user" {
		t.Fatalf("GetGitHubConnection: found=%v err=%v got=%+v", found, err, got)
	}
	if err := s.DeleteGitHubConnection(ctx, principal); err != nil {
		t.Fatalf("DeleteGitHubConnection: %v", err)
	}
	if _, found, err := s.GetGitHubConnection(ctx, principal); err != nil || found {
		t.Fatalf("expected deleted connection to be absent: found=%v err=%v", found, err)
	}
}
