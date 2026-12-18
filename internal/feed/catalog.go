package feed

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

const (
	curatedFeedSubtitle = "Curated active open source · contributor-ready"
	seedCatalogTrack    = "seed_v1"
	defaultCatalogTTL   = 6 * time.Hour
)

// CuratedSeedSlugs is the Layer 1 vetted, multi-domain, approachable active OSS
// seed pool. Metadata is refreshed live from GitHub and persisted in Postgres.
var CuratedSeedSlugs = []string{
	"pocketbase/pocketbase",
	"excalidraw/excalidraw",
	"cli/cli",
	"starship/starship",
	"astral-sh/ruff",
	"BurntSushi/ripgrep",
	"fastapi/fastapi",
	"vitejs/vite",
	"biomejs/biome",
	"honojs/hono",
	"charmbracelet/bubbletea",
	"charmbracelet/glow",
	"encode/httpx",
	"jesseduffield/lazygit",
	"sharkdp/bat",
	"sqlc-dev/sqlc",
	"caddyserver/caddy",
	"Textualize/rich",
	"trpc/trpc",
	"pmndrs/zustand",
	"TanStack/query",
	"tartley/colorama",
	"pointfreeco/swift-composable-architecture",
	"shadcn-ui/ui",
}

// ActiveOSSSearcher is the bounded GitHub client subset needed by the 2-layer
// Curated Active OSS feed.
type ActiveOSSSearcher interface {
	SearchActiveOSSRepositories(context.Context, time.Time, int) (githubclient.RepositorySearch, error)
	SearchRepositoriesBySlugs(context.Context, []string) (githubclient.RepositorySearch, error)
	GetRepo(context.Context, string, string) (githubclient.Repo, error)
}

// CatalogStore persists refreshed catalog metadata across server restarts.
type CatalogStore interface {
	UpsertCatalogRepositories(ctx context.Context, track string, records []store.CatalogRecord) error
	ListCatalogRepositories(ctx context.Context, track string, maxAge time.Duration) ([]store.CatalogRecord, error)
}

// PreviewHydrator looks up already-analyzed previews from persistent cache in
// a single batch without triggering GitHub I/O.
type PreviewHydrator interface {
	CachedPreviewsByRepoIDs(ctx context.Context, repoIDs []int64) map[int64]apimodel.RepoPreview
}

// UseCuratedCatalog enables the 2-layer Curated Active OSS catalog on s.
func (s *DiscoveryService) UseCuratedCatalog(active ActiveOSSSearcher, catalog CatalogStore, hydrator PreviewHydrator) {
	s.active = active
	s.catalog = catalog
	s.hydrator = hydrator
	if len(s.seedSlugs) == 0 {
		s.seedSlugs = append([]string(nil), CuratedSeedSlugs...)
	}
	if s.catalogTTL <= 0 {
		s.catalogTTL = defaultCatalogTTL
	}
}

var antiHypeTokens = []string{
	"awesome",
	"awesome-list",
	"roadmap",
	"interview",
	"cheatsheet",
	"cheat-sheet",
	"free-programming-books",
	"prompts",
	"prompt-engineering",
	"curated-list",
	"study-notes",
	"course-list",
	"tutorial-list",
	"resources-for",
	"papers-we-love",
}

// PassAntiHypeFilter enforces Track A contributor-ready gates on live GitHub
// discovery results, stripping forks, archived/unlicensed repos, non-code
// collections, and hype/prompt dumps at the backend boundary.
func PassAntiHypeFilter(r githubclient.Repo) bool {
	if !r.Public || r.Fork || r.Archived || r.ID <= 0 || r.Owner == "" || r.Name == "" || r.FullName != r.Owner+"/"+r.Name {
		return false
	}
	if r.License == "" || r.License == "NOASSERTION" {
		return false
	}
	if !r.HasIssues || strings.TrimSpace(r.Language) == "" {
		return false
	}
	nameLower := strings.ToLower(r.Name)
	descLower := strings.ToLower(r.Description)
	for _, token := range antiHypeTokens {
		if strings.Contains(nameLower, token) || strings.Contains(descLower, token) {
			return false
		}
		for _, topic := range r.Topics {
			if strings.ToLower(topic) == token || strings.Contains(strings.ToLower(topic), token) {
				return false
			}
		}
	}
	return true
}

func (s *DiscoveryService) curatedFeed(ctx context.Context, c discoveryCursor) (apimodel.Feed, error) {
	if c.Track == "seed" {
		return s.seedCatalogPage(ctx, c)
	}
	return s.activeOSSPage(ctx, c)
}

func (s *DiscoveryService) seedCatalogPage(ctx context.Context, c discoveryCursor) (apimodel.Feed, error) {
	repos, err := s.loadSeedRepos(ctx)
	if err != nil {
		failure := errors.New("public discovery temporarily unavailable")
		if ctx.Err() == nil {
			s.remember(c, discoveryCacheEntry{err: failure, at: s.now()})
		}
		return apimodel.Feed{}, failure
	}
	page := s.buildHydratedPage(ctx, repos)
	next := discoveryCursor{Version: 2, Track: "active", Date: c.Date, Page: 1}
	b, _ := json.Marshal(next)
	page.NextCursor = base64.RawURLEncoding.EncodeToString(b)
	s.remember(c, discoveryCacheEntry{page: page, at: s.now()})
	return page, nil
}

func (s *DiscoveryService) loadSeedRepos(ctx context.Context) ([]githubclient.Repo, error) {
	if s.catalog != nil {
		rows, err := s.catalog.ListCatalogRepositories(ctx, seedCatalogTrack, s.catalogTTL)
		if err == nil && len(rows) > 0 {
			repos := make([]githubclient.Repo, 0, len(rows))
			for _, row := range rows {
				var r githubclient.Repo
				if json.Unmarshal(row.RepoJSON, &r) == nil && r.Public && !r.Fork && !r.Archived && r.ID > 0 {
					repos = append(repos, r)
				}
			}
			if len(repos) > 0 {
				return repos, nil
			}
		}
	}

	bySlug := make(map[string]githubclient.Repo, len(s.seedSlugs))
	for start := 0; start < len(s.seedSlugs); start += 8 {
		end := start + 8
		if end > len(s.seedSlugs) {
			end = len(s.seedSlugs)
		}
		if err := s.waitForSearch(ctx); err != nil {
			if len(bySlug) > 0 {
				break
			}
			return nil, err
		}
		res, err := s.active.SearchRepositoriesBySlugs(ctx, s.seedSlugs[start:end])
		if err != nil {
			if len(bySlug) > 0 {
				break
			}
			return nil, err
		}
		for _, r := range res.Repos {
			if r.Public && !r.Fork && !r.Archived && r.ID > 0 && r.FullName != "" {
				bySlug[strings.ToLower(r.FullName)] = r
			}
		}
	}
	if len(bySlug) == 0 {
		return nil, errors.New("no seed repositories resolved")
	}
	ordered := make([]githubclient.Repo, 0, len(bySlug))
	var records []store.CatalogRecord
	now := s.now().UTC()
	for idx, slug := range s.seedSlugs {
		r, ok := bySlug[strings.ToLower(slug)]
		if !ok {
			continue
		}
		ordered = append(ordered, r)
		if raw, err := json.Marshal(r); err == nil {
			records = append(records, store.CatalogRecord{
				RepoID:      r.ID,
				Slug:        r.FullName,
				Track:       seedCatalogTrack,
				SortOrder:   idx,
				RepoJSON:    raw,
				RefreshedAt: now,
			})
		}
	}
	if s.catalog != nil && len(records) > 0 {
		_ = s.catalog.UpsertCatalogRepositories(ctx, seedCatalogTrack, records)
	}
	return ordered, nil
}

func (s *DiscoveryService) activeOSSPage(ctx context.Context, c discoveryCursor) (apimodel.Feed, error) {
	if err := s.waitForSearch(ctx); err != nil {
		return apimodel.Feed{}, err
	}
	date, _ := time.Parse("2006-01-02", c.Date)
	result, err := s.active.SearchActiveOSSRepositories(ctx, date, c.Page)
	if err != nil || result.Incomplete || result.TotalCount < 0 || len(result.Repos) > githubclient.DiscoveryPageSize {
		failure := errors.New("public discovery temporarily unavailable")
		if ctx.Err() == nil {
			s.remember(c, discoveryCacheEntry{err: failure, at: s.now()})
		}
		return apimodel.Feed{}, failure
	}
	seedSet := make(map[string]bool, len(s.seedSlugs))
	for _, slug := range s.seedSlugs {
		seedSet[strings.ToLower(slug)] = true
	}
	filtered := make([]githubclient.Repo, 0, len(result.Repos))
	seen := make(map[int64]bool, len(result.Repos))
	for _, r := range result.Repos {
		if !PassAntiHypeFilter(r) || seedSet[strings.ToLower(r.FullName)] || seen[r.ID] {
			continue
		}
		seen[r.ID] = true
		filtered = append(filtered, r)
	}
	page := s.buildHydratedPage(ctx, filtered)
	if len(result.Repos) == githubclient.DiscoveryPageSize && c.Page < githubclient.DiscoveryMaxPages && c.Page*githubclient.DiscoveryPageSize < result.TotalCount {
		next := c
		next.Page++
		b, _ := json.Marshal(next)
		page.NextCursor = base64.RawURLEncoding.EncodeToString(b)
	}
	s.remember(c, discoveryCacheEntry{page: page, at: s.now()})
	return page, nil
}

func (s *DiscoveryService) buildHydratedPage(ctx context.Context, repos []githubclient.Repo) apimodel.Feed {
	page := apimodel.Feed{
		Subtitle: curatedFeedSubtitle,
		Items:    make([]apimodel.RepoPreview, 0, len(repos)),
	}
	repoIDs := make([]int64, 0, len(repos))
	for _, r := range repos {
		if r.ID > 0 {
			repoIDs = append(repoIDs, r.ID)
		}
	}
	var cachedByID map[int64]apimodel.RepoPreview
	if s.hydrator != nil && len(repoIDs) > 0 {
		cachedByID = s.hydrator.CachedPreviewsByRepoIDs(ctx, repoIDs)
	}
	now := s.now().UTC()
	for _, r := range repos {
		card := preview.FromMetadata(r)
		var analyzed *apimodel.RepoPreview
		if p, ok := cachedByID[r.ID]; ok {
			pCopy := p
			analyzed = &pCopy
		}
		preview.HydrateCard(&card, r, analyzed, now)
		page.Items = append(page.Items, card)
	}
	return page
}
