package analysis

import (
	"context"
	"errors"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

// EnvelopeStore is the minimal persistence contract satisfied by *store.PostgresStore
// so preview caching survives server restarts and redeploys without duplicating
// cache envelope encoding, SHA-256 verification, or source-snapshot validation.
type EnvelopeStore interface {
	GetPreviewEnvelope(ctx context.Context, key string) ([]byte, bool, error)
	PutPreviewEnvelope(ctx context.Context, key string, repoID int64, owner, name string, builderVersion int, commitSHA string, capturedAt, expiresAt time.Time, envelope []byte) error
	DeletePreviewEnvelope(ctx context.Context, key string) error
}

const dbCacheOpTimeout = 2 * time.Second

// DBPreviewCache implements previewCacheStore on top of EnvelopeStore using
// the exact same canonical envelope and validation logic as PreviewCache.
type DBPreviewCache struct {
	store  EnvelopeStore
	limits CacheLimits
	now    func() time.Time
}

// NewDBPreviewCache constructs a validated persistent preview cache.
func NewDBPreviewCache(store EnvelopeStore, limits CacheLimits, now func() time.Time) (*DBPreviewCache, error) {
	if store == nil {
		return nil, errors.New("persistent preview cache requires a store")
	}
	if err := limits.Validate(); err != nil {
		return nil, err
	}
	if now == nil {
		now = time.Now
	}
	return &DBPreviewCache{store: store, limits: limits, now: now}, nil
}

// UsePersistentCache attaches a durable database-backed preview cache to a public service.
func (s *Service) UsePersistentCache(store EnvelopeStore, limits CacheLimits, now func() time.Time) error {
	if !s.publicOnly {
		return nil
	}
	c, err := NewDBPreviewCache(store, limits, now)
	if err != nil {
		return err
	}
	s.cache = c
	return nil
}

// Get returns the cached preview for k while it is current.
func (c *DBPreviewCache) Get(k CacheKey) (apimodel.RepoPreview, bool) {
	e, ok := c.getEntry(k)
	return e.Preview, ok
}

func (c *DBPreviewCache) getEntry(k CacheKey) (cacheEntry, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), dbCacheOpTimeout)
	defer cancel()
	key := k.file()
	raw, found, err := c.store.GetPreviewEnvelope(ctx, key)
	if err != nil || !found {
		return cacheEntry{}, false
	}
	e, err := decodeCacheEnvelope(key, raw, c.limits)
	if err != nil || e.Version != k.builder() || e.RepoID != k.RepoID || e.Owner != k.Owner || e.Name != k.Name || !c.now().Before(e.Expires) {
		_ = c.store.DeletePreviewEnvelope(ctx, key)
		return cacheEntry{}, false
	}
	return e, true
}

func (c *DBPreviewCache) putWithSource(k CacheKey, commit string, capturedAt time.Time, p apimodel.RepoPreview, source SourceSnapshot) bool {
	e, raw, ok := buildCacheEnvelope(k, commit, capturedAt, p, source, c.limits, c.now())
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), dbCacheOpTimeout)
	defer cancel()
	return c.store.PutPreviewEnvelope(ctx, k.file(), e.RepoID, e.Owner, e.Name, e.Version, e.Commit, e.CapturedAt, e.Expires, raw) == nil
}

func (c *DBPreviewCache) source(identity SourceIdentity, policy string) (SourceSnapshot, bool) {
	e, ok := c.getEntry(CacheKey{RepoID: identity.RepoID, Owner: identity.Owner, Name: identity.Name})
	if !ok || e.Commit != identity.Commit || e.SourcePolicy != policy || e.snapshot.encoded == "" {
		return SourceSnapshot{}, false
	}
	return e.snapshot, true
}

// BatchEnvelopeStore is an optional extension of EnvelopeStore for single-query
// feed hydration without per-card lookups.
type BatchEnvelopeStore interface {
	GetLatestPreviewEnvelopesByRepoIDs(ctx context.Context, repoIDs []int64, builderVersion int, now time.Time) (map[int64]store.PreviewEnvelopeRow, error)
}

// CachedPreviewsByRepoIDs returns verified, unexpired cached previews for the
// requested repository IDs using the exact same SHA-256 envelope decoder as
// single-preview lookups. Never triggers GitHub I/O.
func (s *Service) CachedPreviewsByRepoIDs(ctx context.Context, repoIDs []int64) map[int64]apimodel.RepoPreview {
	if s == nil || len(repoIDs) == 0 {
		return nil
	}
	dbc, ok := s.cache.(*DBPreviewCache)
	if !ok || dbc == nil {
		return nil
	}
	batchStore, ok := dbc.store.(BatchEnvelopeStore)
	if !ok {
		return nil
	}
	opCtx, cancel := context.WithTimeout(ctx, dbCacheOpTimeout)
	defer cancel()
	now := dbc.now()
	rowsByID, err := batchStore.GetLatestPreviewEnvelopesByRepoIDs(opCtx, repoIDs, preview.BuilderVersion, now)
	if err != nil || len(rowsByID) == 0 {
		return nil
	}
	out := make(map[int64]apimodel.RepoPreview, len(rowsByID))
	for repoID, row := range rowsByID {
		e, err := decodeCacheEnvelope(row.CacheKey, row.Envelope, dbc.limits)
		if err != nil || e.Version != preview.BuilderVersion || e.RepoID != repoID || !now.Before(e.Expires) {
			continue
		}
		out[repoID] = e.Preview
	}
	return out
}
