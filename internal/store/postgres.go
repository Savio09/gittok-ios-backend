// Package store owns durable PostgreSQL persistence for accounts, previews,
// profiles, saved shortlists, and triage events.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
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

// CatalogRecord is a persisted curated or active OSS repository metadata row.
type CatalogRecord struct {
	RepoID      int64
	Slug        string
	Track       string
	SortOrder   int
	RepoJSON    []byte
	RefreshedAt time.Time
}

// PreviewEnvelopeRow pairs a preview_cache key with its raw canonical envelope.
type PreviewEnvelopeRow struct {
	CacheKey string
	Envelope []byte
}

// SavedRepoRecord is a persisted bookmarked repository snapshot for an account.
type SavedRepoRecord struct {
	RepoID       int64
	Slug         string
	SnapshotJSON []byte
	SavedAt      time.Time
}

// TriageEventRecord is a persisted behavioral decision (save/skip/inspect) and
// optional Tier 2 reason tags used to tune personalized ranking.
type TriageEventRecord struct {
	ID          int64
	PrincipalID string
	RepoID      int64
	Slug        string
	Action      string
	Reasons     []string
	CreatedAt   time.Time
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

// GetLatestPreviewEnvelopesByRepoIDs batch-fetches unexpired preview cache
// envelopes for a set of repository IDs in a single SQL query.
func (s *PostgresStore) GetLatestPreviewEnvelopesByRepoIDs(ctx context.Context, repoIDs []int64, builderVersion int, now time.Time) (map[int64]PreviewEnvelopeRow, error) {
	if s == nil || s.pool == nil || len(repoIDs) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT ON (repo_id) repo_id, cache_key, envelope_json
		FROM preview_cache
		WHERE repo_id = ANY($1)
		  AND builder_version = $2
		  AND expires_at > $3
		ORDER BY repo_id, captured_at DESC
	`, repoIDs, builderVersion, now.UTC())
	if err != nil {
		return nil, fmt.Errorf("batch get preview envelopes: %w", err)
	}
	defer rows.Close()
	out := make(map[int64]PreviewEnvelopeRow, len(repoIDs))
	for rows.Next() {
		var id int64
		var row PreviewEnvelopeRow
		if err := rows.Scan(&id, &row.CacheKey, &row.Envelope); err != nil {
			return nil, fmt.Errorf("scan preview envelope: %w", err)
		}
		out[id] = row
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate preview envelopes: %w", err)
	}
	return out, nil
}

// UpsertCatalogRepositories persists refreshed catalog repository metadata.
func (s *PostgresStore) UpsertCatalogRepositories(ctx context.Context, track string, records []CatalogRecord) error {
	if s == nil || s.pool == nil || track == "" || len(records) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, r := range records {
		if r.RepoID <= 0 || r.Slug == "" || len(r.RepoJSON) == 0 {
			continue
		}
		refreshed := r.RefreshedAt.UTC()
		if refreshed.IsZero() {
			refreshed = time.Now().UTC()
		}
		batch.Queue(`
			INSERT INTO catalog_repositories (repo_id, slug, track, sort_order, repo_json, refreshed_at)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (repo_id) DO UPDATE SET
				slug = EXCLUDED.slug,
				track = EXCLUDED.track,
				sort_order = EXCLUDED.sort_order,
				repo_json = EXCLUDED.repo_json,
				refreshed_at = EXCLUDED.refreshed_at
		`, r.RepoID, r.Slug, track, r.SortOrder, r.RepoJSON, refreshed)
	}
	if batch.Len() == 0 {
		return nil
	}
	br := s.pool.SendBatch(ctx, batch)
	defer br.Close()
	for i := 0; i < batch.Len(); i++ {
		if _, err := br.Exec(); err != nil {
			return fmt.Errorf("upsert catalog repository: %w", err)
		}
	}
	return nil
}

// ListCatalogRepositories returns fresh catalog rows for a track ordered by sort_order.
func (s *PostgresStore) ListCatalogRepositories(ctx context.Context, track string, maxAge time.Duration) ([]CatalogRecord, error) {
	if s == nil || s.pool == nil || track == "" {
		return nil, nil
	}
	cutoff := time.Now().UTC().Add(-maxAge)
	rows, err := s.pool.Query(ctx, `
		SELECT repo_id, slug, track, sort_order, repo_json, refreshed_at
		FROM catalog_repositories
		WHERE track = $1 AND refreshed_at >= $2
		ORDER BY sort_order ASC, repo_id ASC
	`, track, cutoff)
	if err != nil {
		return nil, fmt.Errorf("list catalog repositories: %w", err)
	}
	defer rows.Close()
	var out []CatalogRecord
	for rows.Next() {
		var r CatalogRecord
		if err := rows.Scan(&r.RepoID, &r.Slug, &r.Track, &r.SortOrder, &r.RepoJSON, &r.RefreshedAt); err != nil {
			return nil, fmt.Errorf("scan catalog repository: %w", err)
		}
		r.RefreshedAt = r.RefreshedAt.UTC()
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate catalog repositories: %w", err)
	}
	return out, nil
}

func (s *PostgresStore) ensureUserRow(ctx context.Context, principalID, authProvider string) error {
	if authProvider == "" {
		authProvider = "unknown"
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO users (principal_id, auth_provider, created_at, last_seen_at)
		VALUES ($1, $2, NOW(), NOW())
		ON CONFLICT (principal_id) DO UPDATE SET last_seen_at = NOW()
	`, principalID, authProvider)
	return err
}

func stableSlugID(slug string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(slug))))
	v := int64(h.Sum64() & 0x7fffffffffffffff)
	if v == 0 {
		return 1
	}
	return -v // negative range never collides with positive GitHub IDs
}

// GetUserProfile returns the persisted JSON profile for principalID.
func (s *PostgresStore) GetUserProfile(ctx context.Context, principalID string) ([]byte, bool, error) {
	if s == nil || s.pool == nil || principalID == "" {
		return nil, false, nil
	}
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT profile_json FROM user_profiles WHERE principal_id = $1
	`, principalID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("get user profile: %w", err)
	}
	return raw, true, nil
}

// UpsertUserProfile persists a user's developer profile JSON, ensuring the parent user row exists.
func (s *PostgresStore) UpsertUserProfile(ctx context.Context, principalID, authProvider string, profileJSON []byte) error {
	if s == nil || s.pool == nil || principalID == "" || len(profileJSON) == 0 {
		return errors.New("principal ID and profile payload are required")
	}
	if err := s.ensureUserRow(ctx, principalID, authProvider); err != nil {
		return fmt.Errorf("ensure user for profile: %w", err)
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO user_profiles (principal_id, schema_version, profile_json, updated_at)
		VALUES ($1, 1, $2, NOW())
		ON CONFLICT (principal_id) DO UPDATE SET
			profile_json = EXCLUDED.profile_json,
			updated_at = NOW()
	`, principalID, profileJSON)
	if err != nil {
		return fmt.Errorf("upsert user profile: %w", err)
	}
	return nil
}

// ListSavedRepositories returns a user's saved repositories ordered newest-first.
func (s *PostgresStore) ListSavedRepositories(ctx context.Context, principalID string, limit int) ([]SavedRepoRecord, error) {
	if s == nil || s.pool == nil || principalID == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	rows, err := s.pool.Query(ctx, `
		SELECT repo_id, slug, snapshot_json, saved_at
		FROM saved_repositories
		WHERE principal_id = $1
		ORDER BY saved_at DESC
		LIMIT $2
	`, principalID, limit)
	if err != nil {
		return nil, fmt.Errorf("list saved repositories: %w", err)
	}
	defer rows.Close()
	var out []SavedRepoRecord
	for rows.Next() {
		var r SavedRepoRecord
		if err := rows.Scan(&r.RepoID, &r.Slug, &r.SnapshotJSON, &r.SavedAt); err != nil {
			return nil, fmt.Errorf("scan saved repository: %w", err)
		}
		r.SavedAt = r.SavedAt.UTC()
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate saved repositories: %w", err)
	}
	return out, nil
}

// UpsertSavedRepository saves or updates a bookmarked repository for a user.
func (s *PostgresStore) UpsertSavedRepository(ctx context.Context, principalID, authProvider string, repoID int64, slug string, snapshotJSON []byte) error {
	if s == nil || s.pool == nil || principalID == "" || slug == "" || len(snapshotJSON) == 0 {
		return errors.New("principal ID, slug, and snapshot are required")
	}
	if repoID <= 0 {
		repoID = stableSlugID(slug)
	}
	if err := s.ensureUserRow(ctx, principalID, authProvider); err != nil {
		return fmt.Errorf("ensure user for saved repo: %w", err)
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO saved_repositories (principal_id, repo_id, slug, snapshot_json, saved_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (principal_id, repo_id) DO UPDATE SET
			slug = EXCLUDED.slug,
			snapshot_json = EXCLUDED.snapshot_json,
			saved_at = NOW()
	`, principalID, repoID, slug, snapshotJSON)
	if err != nil {
		return fmt.Errorf("upsert saved repository: %w", err)
	}
	return nil
}

// DeleteSavedRepository removes a bookmarked repository by slug (idempotent).
func (s *PostgresStore) DeleteSavedRepository(ctx context.Context, principalID, slug string) error {
	if s == nil || s.pool == nil || principalID == "" || slug == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		DELETE FROM saved_repositories
		WHERE principal_id = $1 AND LOWER(slug) = LOWER($2)
	`, principalID, slug)
	if err != nil {
		return fmt.Errorf("delete saved repository: %w", err)
	}
	return nil
}

// InsertTriageEvent records a user's save/skip/inspect decision and optional Tier 2 reasons.
func (s *PostgresStore) InsertTriageEvent(ctx context.Context, principalID, authProvider string, repoID int64, slug, action string, reasons []string) error {
	if s == nil || s.pool == nil || principalID == "" || slug == "" || action == "" {
		return errors.New("principal ID, slug, and action are required")
	}
	if repoID <= 0 {
		repoID = stableSlugID(slug)
	}
	if err := s.ensureUserRow(ctx, principalID, authProvider); err != nil {
		return fmt.Errorf("ensure user for triage event: %w", err)
	}
	var reasonsJSON []byte
	if len(reasons) > 0 {
		b, err := json.Marshal(reasons)
		if err != nil {
			return fmt.Errorf("encode triage reasons: %w", err)
		}
		reasonsJSON = b
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO triage_events (principal_id, repo_id, slug, action, reasons, created_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
	`, principalID, repoID, slug, action, reasonsJSON)
	if err != nil {
		return fmt.Errorf("insert triage event: %w", err)
	}
	return nil
}

// ListRecentTriageEvents returns the user's most recent triage events newest-first.
func (s *PostgresStore) ListRecentTriageEvents(ctx context.Context, principalID string, limit int) ([]TriageEventRecord, error) {
	if s == nil || s.pool == nil || principalID == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, principal_id, repo_id, slug, action, reasons, created_at
		FROM triage_events
		WHERE principal_id = $1
		ORDER BY created_at DESC, id DESC
		LIMIT $2
	`, principalID, limit)
	if err != nil {
		return nil, fmt.Errorf("list triage events: %w", err)
	}
	defer rows.Close()
	var out []TriageEventRecord
	for rows.Next() {
		var r TriageEventRecord
		var reasonsRaw []byte
		if err := rows.Scan(&r.ID, &r.PrincipalID, &r.RepoID, &r.Slug, &r.Action, &reasonsRaw, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan triage event: %w", err)
		}
		if len(reasonsRaw) > 0 {
			_ = json.Unmarshal(reasonsRaw, &r.Reasons)
		}
		r.CreatedAt = r.CreatedAt.UTC()
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate triage events: %w", err)
	}
	return out, nil
}
