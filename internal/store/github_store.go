package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// GitHubConnectionRecord stores a signed-in user's linked read-only GitHub
// identity and AES-256-GCM encrypted OAuth access token.
type GitHubConnectionRecord struct {
	PrincipalID    string
	GitHubUserID   int64
	GitHubLogin    string
	ProfileURL     string
	Scope          string
	EncryptedToken []byte
	ConnectedAt    time.Time
	UpdatedAt      time.Time
}

// CreateGitHubOAuthState persists a single-use OAuth state nonce bound to principalID.
func (s *PostgresStore) CreateGitHubOAuthState(ctx context.Context, state, principalID, authProvider string, expiresAt time.Time) error {
	if s == nil || s.pool == nil {
		return errors.New("database store is not open")
	}
	if state == "" || principalID == "" || authProvider == "" {
		return errors.New("state, principalID, and authProvider are required")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin github oauth state: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		INSERT INTO users (principal_id, auth_provider, created_at, last_seen_at)
		VALUES ($1, $2, NOW(), NOW())
		ON CONFLICT (principal_id) DO NOTHING
	`, principalID, authProvider); err != nil {
		return fmt.Errorf("ensure user for github oauth state: %w", err)
	}
	_, _ = tx.Exec(ctx, `DELETE FROM github_oauth_states WHERE expires_at <= NOW()`)
	if _, err := tx.Exec(ctx, `
		INSERT INTO github_oauth_states (state, principal_id, expires_at, created_at)
		VALUES ($1, $2, $3, NOW())
	`, state, principalID, expiresAt.UTC()); err != nil {
		return fmt.Errorf("insert github oauth state: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit github oauth state: %w", err)
	}
	return nil
}

// ConsumeGitHubOAuthState atomically deletes and returns the principal bound to
// an unexpired single-use state nonce.
func (s *PostgresStore) ConsumeGitHubOAuthState(ctx context.Context, state string, now time.Time) (string, bool, error) {
	if s == nil || s.pool == nil {
		return "", false, errors.New("database store is not open")
	}
	if state == "" {
		return "", false, nil
	}
	var principalID string
	err := s.pool.QueryRow(ctx, `
		DELETE FROM github_oauth_states
		WHERE state = $1 AND expires_at > $2
		RETURNING principal_id
	`, state, now.UTC()).Scan(&principalID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("consume github oauth state: %w", err)
	}
	return principalID, true, nil
}

// UpsertGitHubConnection stores or updates a user's linked GitHub identity and encrypted token.
func (s *PostgresStore) UpsertGitHubConnection(ctx context.Context, rec GitHubConnectionRecord) error {
	if s == nil || s.pool == nil {
		return errors.New("database store is not open")
	}
	if rec.PrincipalID == "" || rec.GitHubUserID <= 0 || rec.GitHubLogin == "" || len(rec.EncryptedToken) == 0 {
		return errors.New("invalid github connection record")
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO github_connections (principal_id, github_user_id, github_login, profile_url, scope, encrypted_token, connected_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, NOW(), NOW())
		ON CONFLICT (principal_id) DO UPDATE
			SET github_user_id = EXCLUDED.github_user_id,
			    github_login = EXCLUDED.github_login,
			    profile_url = EXCLUDED.profile_url,
			    scope = EXCLUDED.scope,
			    encrypted_token = EXCLUDED.encrypted_token,
			    updated_at = NOW()
	`, rec.PrincipalID, rec.GitHubUserID, rec.GitHubLogin, rec.ProfileURL, rec.Scope, rec.EncryptedToken)
	if err != nil {
		return fmt.Errorf("upsert github connection: %w", err)
	}
	return nil
}

// GetGitHubConnection retrieves a user's linked GitHub record if present.
func (s *PostgresStore) GetGitHubConnection(ctx context.Context, principalID string) (GitHubConnectionRecord, bool, error) {
	if s == nil || s.pool == nil {
		return GitHubConnectionRecord{}, false, errors.New("database store is not open")
	}
	if principalID == "" {
		return GitHubConnectionRecord{}, false, nil
	}
	var rec GitHubConnectionRecord
	err := s.pool.QueryRow(ctx, `
		SELECT principal_id, github_user_id, github_login, profile_url, scope, encrypted_token, connected_at, updated_at
		FROM github_connections
		WHERE principal_id = $1
	`, principalID).Scan(
		&rec.PrincipalID,
		&rec.GitHubUserID,
		&rec.GitHubLogin,
		&rec.ProfileURL,
		&rec.Scope,
		&rec.EncryptedToken,
		&rec.ConnectedAt,
		&rec.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return GitHubConnectionRecord{}, false, nil
	}
	if err != nil {
		return GitHubConnectionRecord{}, false, fmt.Errorf("get github connection: %w", err)
	}
	rec.ConnectedAt = rec.ConnectedAt.UTC()
	rec.UpdatedAt = rec.UpdatedAt.UTC()
	return rec, true, nil
}

// DeleteGitHubConnection unlinks a user's GitHub account.
func (s *PostgresStore) DeleteGitHubConnection(ctx context.Context, principalID string) error {
	if s == nil || s.pool == nil {
		return errors.New("database store is not open")
	}
	if principalID == "" {
		return nil
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM github_connections WHERE principal_id = $1`, principalID); err != nil {
		return fmt.Errorf("delete github connection: %w", err)
	}
	return nil
}
