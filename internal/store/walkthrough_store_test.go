package store

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWalkthroughStoreAndBudgetLedger(t *testing.T) {
	url := os.Getenv("GITTOK_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set GITTOK_TEST_DATABASE_URL to run live PostgreSQL walkthrough store tests")
	}
	ctx := context.Background()
	s, err := Open(ctx, url)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	suffix := time.Now().UTC().Format("20060102150405.000000000")
	repoID := int64(990000000000) + time.Now().UTC().UnixNano()%1000000
	commit := "0123456789abcdef0123456789abcdef01234567"
	windowID := "test-win-" + suffix
	principal := "test:ai-user-" + suffix
	now := time.Now().UTC()

	t.Cleanup(func() {
		_, _ = s.pool.Exec(context.Background(), `DELETE FROM walkthrough_artifacts WHERE repo_id = $1`, repoID)
		_, _ = s.pool.Exec(context.Background(), `DELETE FROM ai_budget_ledger WHERE window_id = $1`, windowID)
		_, _ = s.pool.Exec(context.Background(), `DELETE FROM users WHERE principal_id = $1`, principal)
	})

	// Artifact round-trip
	rec := WalkthroughArtifactRecord{
		RepoID:       repoID,
		CommitSHA:    commit,
		ArtifactKind: "ai_walkthrough",
		Provider:     "openai",
		Model:        "gpt-4o-mini",
		PayloadJSON:  []byte(`{"tier":"ai_enhanced"}`),
		CostMicros:   4200,
	}
	if err := s.UpsertWalkthroughArtifact(ctx, rec); err != nil {
		t.Fatalf("UpsertWalkthroughArtifact: %v", err)
	}
	got, found, err := s.GetWalkthroughArtifact(ctx, repoID, commit, "ai_walkthrough")
	if err != nil || !found || got.Model != "gpt-4o-mini" || got.CostMicros != 4200 {
		t.Fatalf("GetWalkthroughArtifact: found=%v err=%v got=%+v", found, err, got)
	}

	// Budget available before any spend
	avail, err := s.AIBudgetAvailable(ctx, windowID, 25000, 10000)
	if err != nil || !avail {
		t.Fatalf("expected budget available: avail=%v err=%v", avail, err)
	}

	// Per-user daily quota (limit = 2)
	ok, reason, err := s.ReserveAIBudget(ctx, windowID, 50000, 10000, principal, "operator", 2, now)
	if err != nil || !ok || reason != "" {
		t.Fatalf("first reserve failed: ok=%v reason=%q err=%v", ok, reason, err)
	}
	ok, reason, err = s.ReserveAIBudget(ctx, windowID, 50000, 10000, principal, "operator", 2, now)
	if err != nil || !ok || reason != "" {
		t.Fatalf("second reserve failed: ok=%v reason=%q err=%v", ok, reason, err)
	}
	ok, reason, err = s.ReserveAIBudget(ctx, windowID, 50000, 10000, principal, "operator", 2, now)
	if err != nil || ok || reason != "user_quota" {
		t.Fatalf("expected user_quota denial on 3rd reserve: ok=%v reason=%q err=%v", ok, reason, err)
	}

	// Refund restores both user quota and global budget
	if err := s.RefundAIBudget(ctx, windowID, 10000, principal, now); err != nil {
		t.Fatalf("RefundAIBudget: %v", err)
	}
	ok, reason, err = s.ReserveAIBudget(ctx, windowID, 50000, 10000, principal, "operator", 2, now)
	if err != nil || !ok || reason != "" {
		t.Fatalf("reserve after refund failed: ok=%v reason=%q err=%v", ok, reason, err)
	}

	// Finalize adjusts actual cost downward (10000 -> 4000)
	if err := s.FinalizeAIBudget(ctx, windowID, 10000, 4000); err != nil {
		t.Fatalf("FinalizeAIBudget: %v", err)
	}

	// Concurrency cap test: fresh window with budget 20000, 6 goroutines each asking 10000 -> at most 2 succeed
	raceWindow := "test-race-" + suffix
	raceUser := "test:ai-race-" + suffix
	t.Cleanup(func() {
		_, _ = s.pool.Exec(context.Background(), `DELETE FROM ai_budget_ledger WHERE window_id = $1`, raceWindow)
		_, _ = s.pool.Exec(context.Background(), `DELETE FROM users WHERE principal_id = $1`, raceUser)
	})
	var granted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			allowed, _, err := s.ReserveAIBudget(ctx, raceWindow, 20000, 10000, raceUser, "operator", 10, now)
			if err != nil {
				t.Errorf("concurrent ReserveAIBudget: %v", err)
				return
			}
			if allowed {
				granted.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := granted.Load(); got != 2 {
		t.Fatalf("expected exactly 2 concurrent reservations within 20000 budget, got %d", got)
	}
	avail, err = s.AIBudgetAvailable(ctx, raceWindow, 20000, 10000)
	if err != nil || avail {
		t.Fatalf("expected exhausted race window to report unavailable: avail=%v err=%v", avail, err)
	}
}
