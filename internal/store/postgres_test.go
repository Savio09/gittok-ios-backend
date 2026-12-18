package store

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestPostgresStoreRoundTrip(t *testing.T) {
	url := os.Getenv("GITTOK_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set GITTOK_TEST_DATABASE_URL to run live PostgreSQL store tests")
	}
	ctx := context.Background()
	s, err := Open(ctx, url)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	if err := s.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	principal := "test:roundtrip-" + time.Now().UTC().Format("20060102150405.000000000")
	acct, err := s.UpsertUser(ctx, principal, "operator")
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	if acct.PrincipalID != principal || acct.AuthProvider != "operator" || acct.HasProfile || acct.SavedCount != 0 {
		t.Fatalf("unexpected account: %+v", acct)
	}

	key := "test-envelope-" + principal
	now := time.Now().UTC()
	payload := []byte(`{"test":true}`)
	if err := s.PutPreviewEnvelope(ctx, key, 99, "o", "r", 1, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", now, now.Add(time.Hour), payload); err != nil {
		t.Fatalf("PutPreviewEnvelope: %v", err)
	}
	got, found, err := s.GetPreviewEnvelope(ctx, key)
	if err != nil || !found || string(got) != string(payload) {
		t.Fatalf("GetPreviewEnvelope: found=%v err=%v got=%q", found, err, got)
	}
	batch, err := s.GetLatestPreviewEnvelopesByRepoIDs(ctx, []int64{99}, 1, now)
	if err != nil || string(batch[99].Envelope) != string(payload) || batch[99].CacheKey != key {
		t.Fatalf("GetLatestPreviewEnvelopesByRepoIDs: err=%v batch=%v", err, batch)
	}
	if err := s.DeletePreviewEnvelope(ctx, key); err != nil {
		t.Fatalf("DeletePreviewEnvelope: %v", err)
	}
	_, found, err = s.GetPreviewEnvelope(ctx, key)
	if err != nil || found {
		t.Fatalf("expected deleted envelope to be absent: found=%v err=%v", found, err)
	}

	track := "test_track_" + time.Now().UTC().Format("150405.000000")
	err = s.UpsertCatalogRepositories(ctx, track, []CatalogRecord{
		{RepoID: 900001, Slug: "test/one", Track: track, SortOrder: 1, RepoJSON: []byte(`{"ID":900001}`), RefreshedAt: now},
		{RepoID: 900002, Slug: "test/two", Track: track, SortOrder: 0, RepoJSON: []byte(`{"ID":900002}`), RefreshedAt: now},
	})
	if err != nil {
		t.Fatalf("UpsertCatalogRepositories: %v", err)
	}
	listed, err := s.ListCatalogRepositories(ctx, track, time.Hour)
	if err != nil || len(listed) != 2 || listed[0].RepoID != 900002 || listed[1].RepoID != 900001 {
		t.Fatalf("ListCatalogRepositories: err=%v listed=%+v", err, listed)
	}
	_, _ = s.pool.Exec(ctx, `DELETE FROM catalog_repositories WHERE track = $1`, track)
}
