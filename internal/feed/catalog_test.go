package feed

import (
	"context"
	"encoding/base64"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

type activeSearchFake struct {
	searchFake
	slugCalls   int
	activeCalls int
	slugRepos   []githubclient.Repo
	activeRepos []githubclient.Repo
}

func (f *activeSearchFake) SearchActiveOSSRepositories(_ context.Context, _ time.Time, page int) (githubclient.RepositorySearch, error) {
	f.activeCalls++
	return githubclient.RepositorySearch{Repos: f.activeRepos, TotalCount: 50}, nil
}

func (f *activeSearchFake) SearchRepositoriesBySlugs(_ context.Context, _ []string) (githubclient.RepositorySearch, error) {
	f.slugCalls++
	return githubclient.RepositorySearch{Repos: f.slugRepos, TotalCount: len(f.slugRepos)}, nil
}

func (f *activeSearchFake) GetRepo(_ context.Context, _, _ string) (githubclient.Repo, error) {
	return githubclient.Repo{}, githubclient.ErrNotFound
}

type fakeCatalogStore struct {
	rows map[string][]store.CatalogRecord
}

func (s *fakeCatalogStore) UpsertCatalogRepositories(_ context.Context, track string, records []store.CatalogRecord) error {
	if s.rows == nil {
		s.rows = map[string][]store.CatalogRecord{}
	}
	s.rows[track] = append([]store.CatalogRecord(nil), records...)
	return nil
}

func (s *fakeCatalogStore) ListCatalogRepositories(_ context.Context, track string, _ time.Duration) ([]store.CatalogRecord, error) {
	return s.rows[track], nil
}

type fakeHydrator struct {
	previews map[int64]apimodel.RepoPreview
}

func (h *fakeHydrator) CachedPreviewsByRepoIDs(_ context.Context, _ []int64) map[int64]apimodel.RepoPreview {
	return h.previews
}

func TestPassAntiHypeFilter(t *testing.T) {
	good := githubclient.Repo{
		ID: 1, Owner: "pocketbase", Name: "pocketbase", FullName: "pocketbase/pocketbase",
		Public: true, License: "MIT", HasIssues: true, Language: "Go",
		Description: "Open Source realtime backend in 1 file",
	}
	if !PassAntiHypeFilter(good) {
		t.Fatal("expected valid OSS repo to pass filter")
	}

	cases := []struct {
		name string
		mod  func(*githubclient.Repo)
	}{
		{"awesome name", func(r *githubclient.Repo) { r.Name = "awesome-go"; r.FullName = "x/awesome-go"; r.Owner = "x" }},
		{"prompts topic", func(r *githubclient.Repo) { r.Topics = []string{"chatgpt", "prompts"} }},
		{"roadmap description", func(r *githubclient.Repo) { r.Description = "Developer roadmap for 2026" }},
		{"no license", func(r *githubclient.Repo) { r.License = "" }},
		{"noassertion license", func(r *githubclient.Repo) { r.License = "NOASSERTION" }},
		{"issues disabled", func(r *githubclient.Repo) { r.HasIssues = false }},
		{"no language", func(r *githubclient.Repo) { r.Language = "" }},
		{"fork", func(r *githubclient.Repo) { r.Fork = true }},
		{"archived", func(r *githubclient.Repo) { r.Archived = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := good
			tc.mod(&r)
			if PassAntiHypeFilter(r) {
				t.Fatalf("expected %s to be rejected", tc.name)
			}
		})
	}
}

func TestCuratedFeedHydratesSeedAndDeduplicatesTrackA(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	seedRepo := githubclient.Repo{
		ID: 101, Owner: "pocketbase", Name: "pocketbase", FullName: "pocketbase/pocketbase",
		Public: true, License: "MIT", HasIssues: true, OpenIssues: 25, Language: "Go",
		PushedAt: now.Add(-24 * time.Hour),
		Metadata: map[string]githubclient.MetadataField{
			"stargazers_count":  {Value: "45000"},
			"open_issues_count": {Value: "25"},
			"has_issues":        {Value: "true"},
			"license.spdx_id":   {Value: "MIT"},
		},
	}
	trackAGood := githubclient.Repo{
		ID: 202, Owner: "astral-sh", Name: "uv", FullName: "astral-sh/uv",
		Public: true, License: "Apache-2.0", HasIssues: true, OpenIssues: 120, Language: "Rust",
		PushedAt: now.Add(-12 * time.Hour),
	}
	trackASpam := githubclient.Repo{
		ID: 303, Owner: "spam", Name: "awesome-ai-prompts", FullName: "spam/awesome-ai-prompts",
		Public: true, License: "MIT", HasIssues: true, Language: "Python",
		PushedAt: now.Add(-12 * time.Hour),
	}

	fake := &activeSearchFake{
		slugRepos:   []githubclient.Repo{seedRepo},
		activeRepos: []githubclient.Repo{seedRepo, trackASpam, trackAGood},
	}
	catStore := &fakeCatalogStore{}
	hydrator := &fakeHydrator{
		previews: map[int64]apimodel.RepoPreview{
			101: {
				Kind: apimodel.KindBackend, KindEvidenceStatus: apimodel.EvidenceInferred,
				SetupGuide: []apimodel.SetupStep{
					{Kind: "runtime", Text: "Go 1.24", Source: apimodel.Source{Kind: apimodel.SourceFile, Ref: "go.mod"}},
					{Kind: "test", Text: "go test ./...", Source: apimodel.Source{Kind: apimodel.SourceFile, Ref: "README.md"}},
				},
			},
		},
	}

	svc := NewDiscoveryService(fake, 10*time.Minute)
	svc.now = func() time.Time { return now }
	svc.interval = 0
	svc.seedSlugs = []string{"pocketbase/pocketbase"}
	svc.UseCuratedCatalog(fake, catStore, hydrator)

	// Page 1: Layer 1 Seed Pool hydrated from preview_cache
	p1, err := svc.Feed(context.Background(), "")
	if err != nil {
		t.Fatalf("page 1 error: %v", err)
	}
	if p1.Subtitle != curatedFeedSubtitle || len(p1.Items) != 1 || p1.NextCursor == "" {
		t.Fatalf("unexpected page 1: %+v", p1)
	}
	item := p1.Items[0]
	if item.SetupSummary == nil || item.SetupSummary.Command != "go test ./..." {
		t.Fatalf("expected hydrated setup_summary, got %+v", item.SetupSummary)
	}
	if item.Readiness == nil || item.Readiness.Status != apimodel.ReadinessReady {
		t.Fatalf("expected ready status on hydrated seed, got %+v", item.Readiness)
	}
	if len(catStore.rows[seedCatalogTrack]) != 1 {
		t.Fatalf("expected catalog persistence, got %d rows", len(catStore.rows[seedCatalogTrack]))
	}

	// Page 2: Layer 2 Track A deduplicates seedRepo and strips spam
	p2, err := svc.Feed(context.Background(), p1.NextCursor)
	if err != nil {
		t.Fatalf("page 2 error: %v", err)
	}
	if len(p2.Items) != 1 || p2.Items[0].Slug != "astral-sh/uv" {
		t.Fatalf("expected only astral-sh/uv on page 2, got %+v", p2.Items)
	}
	if p2.Items[0].SetupSummary != nil {
		t.Fatalf("uninspected Track A repo fabricated setup_summary: %+v", p2.Items[0].SetupSummary)
	}
	if p2.Items[0].Readiness == nil || p2.Items[0].Readiness.Status != apimodel.ReadinessPartial {
		t.Fatalf("expected partial status on metadata-only Track A repo, got %+v", p2.Items[0].Readiness)
	}

	// Invalid v2 cursor returns 400
	badCursor := base64.RawURLEncoding.EncodeToString([]byte(`{"version":2,"track":"bogus","date":"2026-12-18","page":1}`))
	req := httptest.NewRequest("GET", "/v1/feed?cursor="+badCursor, nil)
	rec := httptest.NewRecorder()
	svc.Handler()(rec, req)
	if rec.Code != 400 {
		t.Fatalf("expected 400 for invalid v2 cursor, got %d", rec.Code)
	}
}
