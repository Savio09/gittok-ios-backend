package analysis

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

type memEnvelopeStore struct {
	mu      sync.Mutex
	entries map[string][]byte
}

func newMemEnvelopeStore() *memEnvelopeStore {
	return &memEnvelopeStore{entries: map[string][]byte{}}
}

func (m *memEnvelopeStore) GetPreviewEnvelope(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.entries[key]
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), b...), true, nil
}

func (m *memEnvelopeStore) PutPreviewEnvelope(_ context.Context, key string, _ int64, _, _ string, _ int, _ string, _, _ time.Time, envelope []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[key] = append([]byte(nil), envelope...)
	return nil
}

func (m *memEnvelopeStore) DeletePreviewEnvelope(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, key)
	return nil
}

func TestDBPreviewCacheRoundTripExpiryAndCorruption(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	mem := newMemEnvelopeStore()
	limits := DefaultCacheLimits()
	limits.TTL = 10 * time.Minute

	cache, err := NewDBPreviewCache(mem, limits, clock)
	if err != nil {
		t.Fatal(err)
	}
	key := CacheKey{RepoID: 42, Owner: "octo", Name: "demo"}
	p := apimodel.RepoPreview{
		ID:       "octo/demo",
		GitHubID: 42,
		Owner:    "octo",
		Name:     "demo",
		Slug:     "octo/demo",
		Kind:     apimodel.KindCLI,
	}
	if !cache.putWithSource(key, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", now, p, SourceSnapshot{}) {
		t.Fatal("expected preview to be stored")
	}
	got, ok := cache.getEntry(key)
	if !ok || got.Preview.Slug != "octo/demo" || got.Preview.Kind != apimodel.KindCLI {
		t.Fatalf("unexpected cache hit: ok=%v got=%+v", ok, got)
	}

	// Simulate corrupt envelope -> must miss and delete bad entry.
	mem.entries[key.file()] = []byte(`{"schema":1,"entry":{},"sha256":"bad"}`)
	if _, ok := cache.getEntry(key); ok {
		t.Fatal("corrupt envelope must not be served")
	}
	if _, exists := mem.entries[key.file()]; exists {
		t.Fatal("corrupt envelope should be deleted")
	}

	// Re-store and advance past TTL -> must expire and delete.
	if !cache.putWithSource(key, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", now, p, SourceSnapshot{}) {
		t.Fatal("re-store failed")
	}
	now = now.Add(11 * time.Minute)
	if _, ok := cache.getEntry(key); ok {
		t.Fatal("expired entry must not be served")
	}
}
