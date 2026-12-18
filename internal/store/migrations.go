package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

const schemaMigrations = `
CREATE TABLE IF NOT EXISTS users (
	principal_id TEXT PRIMARY KEY,
	auth_provider TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS preview_cache (
	cache_key TEXT PRIMARY KEY,
	repo_id BIGINT NOT NULL,
	owner TEXT NOT NULL,
	name TEXT NOT NULL,
	builder_version INT NOT NULL,
	commit_sha TEXT NOT NULL,
	captured_at TIMESTAMPTZ NOT NULL,
	expires_at TIMESTAMPTZ NOT NULL,
	envelope_json BYTEA NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_preview_cache_expires ON preview_cache (expires_at);

CREATE TABLE IF NOT EXISTS user_profiles (
	principal_id TEXT PRIMARY KEY REFERENCES users(principal_id) ON DELETE CASCADE,
	schema_version INT NOT NULL DEFAULT 1,
	profile_json JSONB NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS saved_repositories (
	principal_id TEXT NOT NULL REFERENCES users(principal_id) ON DELETE CASCADE,
	repo_id BIGINT NOT NULL,
	slug TEXT NOT NULL,
	snapshot_json JSONB NOT NULL,
	saved_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	PRIMARY KEY (principal_id, repo_id)
);

CREATE TABLE IF NOT EXISTS triage_events (
	id BIGSERIAL PRIMARY KEY,
	principal_id TEXT NOT NULL REFERENCES users(principal_id) ON DELETE CASCADE,
	repo_id BIGINT NOT NULL,
	slug TEXT NOT NULL,
	action TEXT NOT NULL,
	reasons JSONB,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_triage_events_principal_created ON triage_events (principal_id, created_at DESC);

CREATE TABLE IF NOT EXISTS catalog_repositories (
	repo_id BIGINT PRIMARY KEY,
	slug TEXT NOT NULL UNIQUE,
	track TEXT NOT NULL,
	sort_order INT NOT NULL DEFAULT 0,
	repo_json JSONB NOT NULL,
	refreshed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_catalog_repositories_track_order ON catalog_repositories (track, sort_order ASC);

CREATE TABLE IF NOT EXISTS walkthrough_artifacts (
	repo_id BIGINT NOT NULL,
	commit_sha TEXT NOT NULL,
	artifact_kind TEXT NOT NULL,
	provider TEXT NOT NULL,
	model TEXT NOT NULL,
	payload_json JSONB NOT NULL,
	cost_micros BIGINT NOT NULL DEFAULT 0,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	PRIMARY KEY (repo_id, commit_sha, artifact_kind)
);

CREATE TABLE IF NOT EXISTS ai_budget_ledger (
	window_id TEXT PRIMARY KEY,
	budget_micros BIGINT NOT NULL,
	spent_micros BIGINT NOT NULL DEFAULT 0,
	request_count INT NOT NULL DEFAULT 0,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS ai_user_usage (
	principal_id TEXT NOT NULL REFERENCES users(principal_id) ON DELETE CASCADE,
	usage_date DATE NOT NULL,
	request_count INT NOT NULL DEFAULT 0,
	PRIMARY KEY (principal_id, usage_date)
);

CREATE TABLE IF NOT EXISTS github_oauth_states (
	state TEXT PRIMARY KEY,
	principal_id TEXT NOT NULL REFERENCES users(principal_id) ON DELETE CASCADE,
	expires_at TIMESTAMPTZ NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_github_oauth_states_expires ON github_oauth_states (expires_at);

CREATE TABLE IF NOT EXISTS github_connections (
	principal_id TEXT PRIMARY KEY REFERENCES users(principal_id) ON DELETE CASCADE,
	github_user_id BIGINT NOT NULL,
	github_login TEXT NOT NULL,
	profile_url TEXT NOT NULL,
	scope TEXT NOT NULL,
	encrypted_token BYTEA NOT NULL,
	connected_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS runtime_observations (
	repo_id BIGINT NOT NULL,
	commit_sha TEXT NOT NULL,
	slug TEXT NOT NULL,
	recipe TEXT NOT NULL,
	status TEXT NOT NULL,
	payload_json JSONB NOT NULL,
	observed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	PRIMARY KEY (repo_id, commit_sha)
);

CREATE TABLE IF NOT EXISTS sandbox_jobs (
	repo_id BIGINT NOT NULL,
	commit_sha TEXT NOT NULL,
	slug TEXT NOT NULL,
	recipe TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'queued',
	worker_id TEXT,
	error_message TEXT,
	attempts INT NOT NULL DEFAULT 0,
	claimed_at TIMESTAMPTZ,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	PRIMARY KEY (repo_id, commit_sha)
);

CREATE INDEX IF NOT EXISTS idx_sandbox_jobs_status_created ON sandbox_jobs (status, created_at ASC);
`

func migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, schemaMigrations); err != nil {
		return fmt.Errorf("apply database migrations: %w", err)
	}
	return nil
}
