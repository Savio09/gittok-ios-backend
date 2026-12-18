package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// WalkthroughArtifactRecord is a commit-pinned AI reader report or AI-enhanced
// narrated walkthrough persisted in PostgreSQL so all users share it at $0
// marginal cost across restarts and deployments.
type WalkthroughArtifactRecord struct {
	RepoID       int64
	CommitSHA    string
	ArtifactKind string // "ai_reader" | "ai_walkthrough"
	Provider     string
	Model        string
	PayloadJSON  []byte
	CostMicros   int64
	CreatedAt    time.Time
}

// GetWalkthroughArtifact fetches a cached commit-pinned artifact from PostgreSQL.
func (s *PostgresStore) GetWalkthroughArtifact(ctx context.Context, repoID int64, commitSHA, artifactKind string) (WalkthroughArtifactRecord, bool, error) {
	if s == nil || s.pool == nil {
		return WalkthroughArtifactRecord{}, false, errors.New("database store is not open")
	}
	if repoID <= 0 || commitSHA == "" || artifactKind == "" {
		return WalkthroughArtifactRecord{}, false, nil
	}
	var rec WalkthroughArtifactRecord
	err := s.pool.QueryRow(ctx, `
		SELECT repo_id, commit_sha, artifact_kind, provider, model, payload_json, cost_micros, created_at
		FROM walkthrough_artifacts
		WHERE repo_id = $1 AND commit_sha = $2 AND artifact_kind = $3
	`, repoID, commitSHA, artifactKind).Scan(
		&rec.RepoID,
		&rec.CommitSHA,
		&rec.ArtifactKind,
		&rec.Provider,
		&rec.Model,
		&rec.PayloadJSON,
		&rec.CostMicros,
		&rec.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return WalkthroughArtifactRecord{}, false, nil
	}
	if err != nil {
		return WalkthroughArtifactRecord{}, false, fmt.Errorf("get walkthrough artifact: %w", err)
	}
	rec.CreatedAt = rec.CreatedAt.UTC()
	return rec, true, nil
}

// UpsertWalkthroughArtifact stores or replaces a commit-pinned AI artifact.
func (s *PostgresStore) UpsertWalkthroughArtifact(ctx context.Context, rec WalkthroughArtifactRecord) error {
	if s == nil || s.pool == nil {
		return errors.New("database store is not open")
	}
	if rec.RepoID <= 0 || rec.CommitSHA == "" || rec.ArtifactKind == "" || len(rec.PayloadJSON) == 0 {
		return errors.New("invalid walkthrough artifact record")
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO walkthrough_artifacts (repo_id, commit_sha, artifact_kind, provider, model, payload_json, cost_micros, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
		ON CONFLICT (repo_id, commit_sha, artifact_kind) DO UPDATE
			SET provider = EXCLUDED.provider,
			    model = EXCLUDED.model,
			    payload_json = EXCLUDED.payload_json,
			    cost_micros = EXCLUDED.cost_micros,
			    created_at = NOW()
	`, rec.RepoID, rec.CommitSHA, rec.ArtifactKind, rec.Provider, rec.Model, rec.PayloadJSON, rec.CostMicros)
	if err != nil {
		return fmt.Errorf("upsert walkthrough artifact: %w", err)
	}
	return nil
}

// ReserveAIBudget atomically checks and increments both the per-user daily quota
// and the global dollar budget window in a single PostgreSQL transaction.
// Denial reasons are "user_quota" or "budget_exhausted".
func (s *PostgresStore) ReserveAIBudget(ctx context.Context, windowID string, windowBudgetMicros, estimateMicros int64, principalID, authProvider string, dailyLimit int, now time.Time) (bool, string, error) {
	if s == nil || s.pool == nil {
		return false, "", errors.New("database store is not open")
	}
	if windowID == "" || principalID == "" || authProvider == "" || windowBudgetMicros < 0 || estimateMicros < 0 || dailyLimit <= 0 {
		return false, "", errors.New("invalid AI budget reservation parameters")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, "", fmt.Errorf("begin AI budget reservation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Ensure user row exists for FK on ai_user_usage.
	if _, err := tx.Exec(ctx, `
		INSERT INTO users (principal_id, auth_provider, created_at, last_seen_at)
		VALUES ($1, $2, NOW(), NOW())
		ON CONFLICT (principal_id) DO NOTHING
	`, principalID, authProvider); err != nil {
		return false, "", fmt.Errorf("ensure user for AI quota: %w", err)
	}

	usageDate := now.UTC().Format("2006-01-02")
	var userCount int
	err = tx.QueryRow(ctx, `
		INSERT INTO ai_user_usage (principal_id, usage_date, request_count)
		VALUES ($1, $2::date, 1)
		ON CONFLICT (principal_id, usage_date) DO UPDATE
			SET request_count = ai_user_usage.request_count + 1
			WHERE ai_user_usage.request_count < $3
		RETURNING request_count
	`, principalID, usageDate, dailyLimit).Scan(&userCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "user_quota", nil
	}
	if err != nil {
		return false, "", fmt.Errorf("reserve AI user quota: %w", err)
	}

	// Ensure window ledger row exists.
	if _, err := tx.Exec(ctx, `
		INSERT INTO ai_budget_ledger (window_id, budget_micros, spent_micros, request_count, updated_at)
		VALUES ($1, $2, 0, 0, NOW())
		ON CONFLICT (window_id) DO NOTHING
	`, windowID, windowBudgetMicros); err != nil {
		return false, "", fmt.Errorf("ensure AI budget window: %w", err)
	}

	var spent int64
	err = tx.QueryRow(ctx, `
		UPDATE ai_budget_ledger
		SET spent_micros = spent_micros + $2,
		    request_count = request_count + 1,
		    updated_at = NOW()
		WHERE window_id = $1 AND spent_micros + $2 <= budget_micros
		RETURNING spent_micros
	`, windowID, estimateMicros).Scan(&spent)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "budget_exhausted", nil
	}
	if err != nil {
		return false, "", fmt.Errorf("reserve AI global budget: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return false, "", fmt.Errorf("commit AI budget reservation: %w", err)
	}
	return true, "", nil
}

// FinalizeAIBudget reconciles a reserved estimate with actual token cost.
func (s *PostgresStore) FinalizeAIBudget(ctx context.Context, windowID string, estimatedMicros, actualMicros int64) error {
	if s == nil || s.pool == nil {
		return errors.New("database store is not open")
	}
	if windowID == "" {
		return errors.New("windowID is required")
	}
	delta := actualMicros - estimatedMicros
	_, err := s.pool.Exec(ctx, `
		UPDATE ai_budget_ledger
		SET spent_micros = GREATEST(0, spent_micros + $2),
		    updated_at = NOW()
		WHERE window_id = $1
	`, windowID, delta)
	if err != nil {
		return fmt.Errorf("finalize AI budget: %w", err)
	}
	return nil
}

// RefundAIBudget restores both the global budget reservation and the user's daily
// quota slot when an upstream AI call or citation verification fails.
func (s *PostgresStore) RefundAIBudget(ctx context.Context, windowID string, estimatedMicros int64, principalID string, now time.Time) error {
	if s == nil || s.pool == nil {
		return errors.New("database store is not open")
	}
	if windowID == "" || principalID == "" {
		return errors.New("windowID and principalID are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin AI budget refund: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		UPDATE ai_budget_ledger
		SET spent_micros = GREATEST(0, spent_micros - $2),
		    request_count = GREATEST(0, request_count - 1),
		    updated_at = NOW()
		WHERE window_id = $1
	`, windowID, estimatedMicros); err != nil {
		return fmt.Errorf("refund AI global budget: %w", err)
	}

	usageDate := now.UTC().Format("2006-01-02")
	if _, err := tx.Exec(ctx, `
		UPDATE ai_user_usage
		SET request_count = GREATEST(0, request_count - 1)
		WHERE principal_id = $1 AND usage_date = $2::date
	`, principalID, usageDate); err != nil {
		return fmt.Errorf("refund AI user quota: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit AI budget refund: %w", err)
	}
	return nil
}

// AIBudgetAvailable reports whether at least minRequiredMicros remains in the
// given budget window.
func (s *PostgresStore) AIBudgetAvailable(ctx context.Context, windowID string, windowBudgetMicros, minRequiredMicros int64) (bool, error) {
	if s == nil || s.pool == nil {
		return false, errors.New("database store is not open")
	}
	if windowID == "" || windowBudgetMicros <= 0 {
		return false, nil
	}
	var budget, spent int64
	err := s.pool.QueryRow(ctx, `
		SELECT budget_micros, spent_micros
		FROM ai_budget_ledger
		WHERE window_id = $1
	`, windowID).Scan(&budget, &spent)
	if errors.Is(err, pgx.ErrNoRows) {
		return minRequiredMicros <= windowBudgetMicros, nil
	}
	if err != nil {
		return false, fmt.Errorf("check AI budget availability: %w", err)
	}
	return spent+minRequiredMicros <= budget, nil
}
