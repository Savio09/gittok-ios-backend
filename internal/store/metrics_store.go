package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// OperationalMetrics aggregates privacy-preserving adoption, triage, AI budget,
// and sandbox queue counts from PostgreSQL for operator evaluation.
type OperationalMetrics struct {
	Users                int64            `json:"users"`
	Profiles             int64            `json:"profiles"`
	SavedRepositories    int64            `json:"saved_repositories"`
	GitHubConnections    int64            `json:"github_connections"`
	TriageActions        map[string]int64 `json:"triage_actions"`
	TopSkipReasons       map[string]int64 `json:"top_skip_reasons"`
	WalkthroughArtifacts map[string]int64 `json:"walkthrough_artifacts"`
	AISpentMicros        int64            `json:"ai_spent_micros"`
	AIBudgetMicros       int64            `json:"ai_budget_micros"`
	RuntimeObservations  int64            `json:"runtime_observations"`
	SandboxJobs          map[string]int64 `json:"sandbox_jobs"`
}

// GetOperationalMetrics computes bounded aggregate counts across core tables.
func (s *PostgresStore) GetOperationalMetrics(ctx context.Context, aiWindowID string) (OperationalMetrics, error) {
	if s == nil || s.pool == nil {
		return OperationalMetrics{}, errors.New("database store is not open")
	}
	out := OperationalMetrics{
		TriageActions:        map[string]int64{},
		TopSkipReasons:       map[string]int64{},
		WalkthroughArtifacts: map[string]int64{},
		SandboxJobs:          map[string]int64{},
	}

	if err := s.pool.QueryRow(ctx, `
		SELECT
			(SELECT COUNT(*) FROM users),
			(SELECT COUNT(*) FROM user_profiles),
			(SELECT COUNT(*) FROM saved_repositories),
			(SELECT COUNT(*) FROM github_connections),
			(SELECT COUNT(*) FROM runtime_observations)
	`).Scan(&out.Users, &out.Profiles, &out.SavedRepositories, &out.GitHubConnections, &out.RuntimeObservations); err != nil {
		return OperationalMetrics{}, fmt.Errorf("query core counts: %w", err)
	}

	if rows, err := s.pool.Query(ctx, `SELECT action, COUNT(*) FROM triage_events GROUP BY action`); err == nil {
		defer rows.Close()
		for rows.Next() {
			var action string
			var n int64
			if rows.Scan(&action, &n) == nil {
				out.TriageActions[action] = n
			}
		}
	}

	if rows, err := s.pool.Query(ctx, `
		SELECT reason, COUNT(*)
		FROM triage_events, jsonb_array_elements_text(COALESCE(reasons, '[]'::jsonb)) AS reason
		WHERE action = 'skip'
		GROUP BY reason
	`); err == nil {
		defer rows.Close()
		for rows.Next() {
			var reason string
			var n int64
			if rows.Scan(&reason, &n) == nil {
				out.TopSkipReasons[reason] = n
			}
		}
	}

	if rows, err := s.pool.Query(ctx, `SELECT artifact_kind, COUNT(*) FROM walkthrough_artifacts GROUP BY artifact_kind`); err == nil {
		defer rows.Close()
		for rows.Next() {
			var kind string
			var n int64
			if rows.Scan(&kind, &n) == nil {
				out.WalkthroughArtifacts[kind] = n
			}
		}
	}

	if aiWindowID != "" {
		err := s.pool.QueryRow(ctx, `
			SELECT spent_micros, budget_micros FROM ai_budget_ledger WHERE window_id = $1
		`, aiWindowID).Scan(&out.AISpentMicros, &out.AIBudgetMicros)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return OperationalMetrics{}, fmt.Errorf("query ai budget ledger: %w", err)
		}
	}

	if rows, err := s.pool.Query(ctx, `SELECT status, COUNT(*) FROM sandbox_jobs GROUP BY status`); err == nil {
		defer rows.Close()
		for rows.Next() {
			var status string
			var n int64
			if rows.Scan(&status, &n) == nil {
				out.SandboxJobs[status] = n
			}
		}
	}

	return out, nil
}
