// Package store owns durable PostgreSQL persistence for accounts, previews,
// profiles, saved shortlists, and triage events.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// UserAccount is the server-side account state returned by GET /v1/me.
type UserAccount struct {
	PrincipalID  string    `json:"principal_id"`
	AuthProvider string    `json:"auth_provider"`
	CreatedAt    time.Time `json:"created_at"`
	HasProfile   bool      `json:"has_profile"`
	SavedCount   int       `json:"saved_count"`
}

// PostgresStore wraps a bounded pgxpool.Pool and applies idempotent migrations on Open.
type PostgresStore struct {
	pool *pgxpool.Pool
}

// Open connects to PostgreSQL, verifies reachability, and applies schema migrations.
func Open(ctx context.Context, databaseURL string) (*PostgresStore, error) {
	if databaseURL == "" {
		return nil, errors.New("DATABASE_URL is required")
	}
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	cfg.MaxConns = 10
	cfg.MinConns = 1
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 5 * time.Minute
	cfg.HealthCheckPeriod = 30 * time.Second

	openCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	pool, err := pgxpool.NewWithConfig(openCtx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open postgres pool: %w", err)
	}
	if err := pool.Ping(openCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	if err := migrate(openCtx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return &PostgresStore{pool: pool}, nil
}

// Close releases all pooled database connections.
func (s *PostgresStore) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

// Ping verifies that the database connection is alive.
func (s *PostgresStore) Ping(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return errors.New("database store is not open")
	}
	return s.pool.Ping(ctx)
}

// UpsertUser records or refreshes a verified principal and returns their account summary.
func (s *PostgresStore) UpsertUser(ctx context.Context, principalID, authProvider string) (UserAccount, error) {
	if principalID == "" || authProvider == "" {
		return UserAccount{}, errors.New("principal ID and auth provider are required")
	}
	var out UserAccount
	err := s.pool.QueryRow(ctx, `
		WITH upserted AS (
			INSERT INTO users (principal_id, auth_provider, created_at, last_seen_at)
			VALUES ($1, $2, NOW(), NOW())
			ON CONFLICT (principal_id) DO UPDATE
				SET auth_provider = EXCLUDED.auth_provider,
				    last_seen_at = NOW()
			RETURNING principal_id, auth_provider, created_at
		)
		SELECT
			u.principal_id,
			u.auth_provider,
			u.created_at,
			EXISTS (SELECT 1 FROM user_profiles p WHERE p.principal_id = u.principal_id) AS has_profile,
			(SELECT COUNT(*) FROM saved_repositories sr WHERE sr.principal_id = u.principal_id) AS saved_count
		FROM upserted u
	`, principalID, authProvider).Scan(
		&out.PrincipalID,
		&out.AuthProvider,
		&out.CreatedAt,
		&out.HasProfile,
		&out.SavedCount,
	)
	if err != nil {
		return UserAccount{}, fmt.Errorf("upsert user: %w", err)
	}
	out.CreatedAt = out.CreatedAt.UTC()
	return out, nil
}

// GetPreviewEnvelope retrieves a persisted canonical preview cache envelope by key.
func (s *PostgresStore) GetPreviewEnvelope(ctx context.Context, key string) ([]byte, bool, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT envelope_json
		FROM preview_cache
		WHERE cache_key = $1
	`, key).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("get preview envelope: %w", err)
	}
	return raw, true, nil
}

// PutPreviewEnvelope atomically inserts or replaces a canonical preview cache envelope.
func (s *PostgresStore) PutPreviewEnvelope(
	ctx context.Context,
	key string,
	repoID int64,
	owner, name string,
	builderVersion int,
	commitSHA string,
	capturedAt, expiresAt time.Time,
	envelope []byte,
) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO preview_cache (
			cache_key, repo_id, owner, name, builder_version,
			commit_sha, captured_at, expires_at, envelope_json
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (cache_key) DO UPDATE SET
			repo_id = EXCLUDED.repo_id,
			owner = EXCLUDED.owner,
			name = EXCLUDED.name,
			builder_version = EXCLUDED.builder_version,
			commit_sha = EXCLUDED.commit_sha,
			captured_at = EXCLUDED.captured_at,
			expires_at = EXCLUDED.expires_at,
			envelope_json = EXCLUDED.envelope_json
	`, key, repoID, owner, name, builderVersion, commitSHA, capturedAt.UTC(), expiresAt.UTC(), envelope)
	if err != nil {
		return fmt.Errorf("put preview envelope: %w", err)
	}
	return nil
}

// DeletePreviewEnvelope removes an expired or corrupt entry from preview_cache.
func (s *PostgresStore) DeletePreviewEnvelope(ctx context.Context, key string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM preview_cache WHERE cache_key = $1`, key)
	if err != nil {
		return fmt.Errorf("delete preview envelope: %w", err)
	}
	return nil
}

// PruneExpiredPreviews removes rows whose expires_at timestamp has passed.
func (s *PostgresStore) PruneExpiredPreviews(ctx context.Context, now time.Time) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM preview_cache WHERE expires_at <= $1`, now.UTC())
	if err != nil {
		return fmt.Errorf("prune expired previews: %w", err)
	}
	return nil
}
