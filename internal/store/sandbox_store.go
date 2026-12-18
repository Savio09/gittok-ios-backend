package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// RuntimeObservationRecord is a persisted commit-pinned container observation.
type RuntimeObservationRecord struct {
	RepoID      int64
	CommitSHA   string
	Slug        string
	Recipe      string
	Status      string
	PayloadJSON []byte
	ObservedAt  time.Time
}

// SandboxJobRecord represents one queued or claimed commit-pinned sandbox job
// pulled by an outbound Docker worker (e.g. Azure VM gittok-reader-01).
type SandboxJobRecord struct {
	RepoID       int64     `json:"repo_id"`
	CommitSHA    string    `json:"commit_sha"`
	Slug         string    `json:"slug"`
	Recipe       string    `json:"recipe"`
	Status       string    `json:"status"`
	WorkerID     string    `json:"worker_id,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty"`
	Attempts     int       `json:"attempts"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// GetRuntimeObservation retrieves a cached commit-pinned runtime observation.
func (s *PostgresStore) GetRuntimeObservation(ctx context.Context, repoID int64, commitSHA string) (RuntimeObservationRecord, bool, error) {
	if s == nil || s.pool == nil {
		return RuntimeObservationRecord{}, false, errors.New("database store is not open")
	}
	if repoID <= 0 || commitSHA == "" {
		return RuntimeObservationRecord{}, false, nil
	}
	var rec RuntimeObservationRecord
	err := s.pool.QueryRow(ctx, `
		SELECT repo_id, commit_sha, slug, recipe, status, payload_json, observed_at
		FROM runtime_observations
		WHERE repo_id = $1 AND commit_sha = $2
	`, repoID, commitSHA).Scan(
		&rec.RepoID,
		&rec.CommitSHA,
		&rec.Slug,
		&rec.Recipe,
		&rec.Status,
		&rec.PayloadJSON,
		&rec.ObservedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return RuntimeObservationRecord{}, false, nil
	}
	if err != nil {
		return RuntimeObservationRecord{}, false, fmt.Errorf("get runtime observation: %w", err)
	}
	rec.ObservedAt = rec.ObservedAt.UTC()
	return rec, true, nil
}

// UpsertRuntimeObservation persists a verified commit-pinned observation.
func (s *PostgresStore) UpsertRuntimeObservation(ctx context.Context, rec RuntimeObservationRecord) error {
	if s == nil || s.pool == nil {
		return errors.New("database store is not open")
	}
	if rec.RepoID <= 0 || rec.CommitSHA == "" || rec.Slug == "" || rec.Recipe == "" || len(rec.PayloadJSON) == 0 {
		return errors.New("invalid runtime observation record")
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO runtime_observations (repo_id, commit_sha, slug, recipe, status, payload_json, observed_at)
		VALUES ($1, $2, $3, $4, $5, $6, NOW())
		ON CONFLICT (repo_id, commit_sha) DO UPDATE
			SET slug = EXCLUDED.slug,
			    recipe = EXCLUDED.recipe,
			    status = EXCLUDED.status,
			    payload_json = EXCLUDED.payload_json,
			    observed_at = NOW()
	`, rec.RepoID, rec.CommitSHA, rec.Slug, rec.Recipe, rec.Status, rec.PayloadJSON)
	if err != nil {
		return fmt.Errorf("upsert runtime observation: %w", err)
	}
	return nil
}

// EnqueueSandboxJob idempotently inserts a queued sandbox job if no observation
// or existing job is already recorded for (repo_id, commit_sha).
func (s *PostgresStore) EnqueueSandboxJob(ctx context.Context, repoID int64, commitSHA, slug, recipe string) (bool, error) {
	if s == nil || s.pool == nil {
		return false, errors.New("database store is not open")
	}
	if repoID <= 0 || commitSHA == "" || slug == "" || recipe == "" {
		return false, nil
	}
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO sandbox_jobs (repo_id, commit_sha, slug, recipe, status, created_at, updated_at)
		SELECT $1, $2, $3, $4, 'queued', NOW(), NOW()
		WHERE NOT EXISTS (
			SELECT 1 FROM runtime_observations WHERE repo_id = $1 AND commit_sha = $2
		)
		ON CONFLICT (repo_id, commit_sha) DO NOTHING
	`, repoID, commitSHA, slug, recipe)
	if err != nil {
		return false, fmt.Errorf("enqueue sandbox job: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// GetSandboxJobStatus returns the current queue status for (repo_id, commit_sha).
func (s *PostgresStore) GetSandboxJobStatus(ctx context.Context, repoID int64, commitSHA string) (string, bool, error) {
	if s == nil || s.pool == nil {
		return "", false, errors.New("database store is not open")
	}
	if repoID <= 0 || commitSHA == "" {
		return "", false, nil
	}
	var status string
	err := s.pool.QueryRow(ctx, `
		SELECT status FROM sandbox_jobs WHERE repo_id = $1 AND commit_sha = $2
	`, repoID, commitSHA).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("get sandbox job status: %w", err)
	}
	return status, true, nil
}

// ClaimNextSandboxJob atomically claims the oldest queued (or lease-expired)
// sandbox job using FOR UPDATE SKIP LOCKED so concurrent workers never collide.
func (s *PostgresStore) ClaimNextSandboxJob(ctx context.Context, workerID string, staleLease time.Duration) (SandboxJobRecord, bool, error) {
	if s == nil || s.pool == nil {
		return SandboxJobRecord{}, false, errors.New("database store is not open")
	}
	if workerID == "" {
		return SandboxJobRecord{}, false, errors.New("workerID is required")
	}
	if staleLease <= 0 {
		staleLease = 5 * time.Minute
	}
	staleCutoff := time.Now().UTC().Add(-staleLease)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return SandboxJobRecord{}, false, fmt.Errorf("begin claim sandbox job: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var job SandboxJobRecord
	err = tx.QueryRow(ctx, `
		WITH next_job AS (
			SELECT repo_id, commit_sha
			FROM sandbox_jobs
			WHERE attempts < 3
			  AND (
			      status = 'queued'
			      OR (status = 'claimed' AND claimed_at < $2)
			  )
			ORDER BY created_at ASC
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		UPDATE sandbox_jobs j
		SET status = 'claimed',
		    worker_id = $1,
		    attempts = j.attempts + 1,
		    claimed_at = NOW(),
		    updated_at = NOW()
		FROM next_job n
		WHERE j.repo_id = n.repo_id AND j.commit_sha = n.commit_sha
		RETURNING j.repo_id, j.commit_sha, j.slug, j.recipe, j.status, COALESCE(j.worker_id, ''), COALESCE(j.error_message, ''), j.attempts, j.created_at, j.updated_at
	`, workerID, staleCutoff).Scan(
		&job.RepoID,
		&job.CommitSHA,
		&job.Slug,
		&job.Recipe,
		&job.Status,
		&job.WorkerID,
		&job.ErrorMessage,
		&job.Attempts,
		&job.CreatedAt,
		&job.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return SandboxJobRecord{}, false, nil
	}
	if err != nil {
		return SandboxJobRecord{}, false, fmt.Errorf("claim sandbox job: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return SandboxJobRecord{}, false, fmt.Errorf("commit claim sandbox job: %w", err)
	}
	job.CreatedAt = job.CreatedAt.UTC()
	job.UpdatedAt = job.UpdatedAt.UTC()
	return job, true, nil
}

// CompleteSandboxJob records final job status and (when obs != nil) persists
// the verified RuntimeObservation atomically in the same transaction.
func (s *PostgresStore) CompleteSandboxJob(ctx context.Context, repoID int64, commitSHA, status, errorMsg string, obs *RuntimeObservationRecord) error {
	if s == nil || s.pool == nil {
		return errors.New("database store is not open")
	}
	if repoID <= 0 || commitSHA == "" || (status != "completed" && status != "failed") {
		return errors.New("invalid sandbox job completion parameters")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin complete sandbox job: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		UPDATE sandbox_jobs
		SET status = $3,
		    error_message = NULLIF($4, ''),
		    updated_at = NOW()
		WHERE repo_id = $1 AND commit_sha = $2
	`, repoID, commitSHA, status, errorMsg); err != nil {
		return fmt.Errorf("update sandbox job: %w", err)
	}
	if obs != nil {
		if _, err := tx.Exec(ctx, `
			INSERT INTO runtime_observations (repo_id, commit_sha, slug, recipe, status, payload_json, observed_at)
			VALUES ($1, $2, $3, $4, $5, $6, NOW())
			ON CONFLICT (repo_id, commit_sha) DO UPDATE
				SET slug = EXCLUDED.slug,
				    recipe = EXCLUDED.recipe,
				    status = EXCLUDED.status,
				    payload_json = EXCLUDED.payload_json,
				    observed_at = NOW()
		`, obs.RepoID, obs.CommitSHA, obs.Slug, obs.Recipe, obs.Status, obs.PayloadJSON); err != nil {
			return fmt.Errorf("upsert observation in completion: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit complete sandbox job: %w", err)
	}
	return nil
}
