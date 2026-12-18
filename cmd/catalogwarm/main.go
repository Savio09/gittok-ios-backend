// Command catalogwarm pre-warms Postgres preview_cache for Layer 1 curated OSS
// seed repositories through the standard bounded analysis pipeline so feed cards
// immediately surface source-verified readiness signals and setup summaries.
package main

import (
	"context"
	"flag"
	"log"
	"strings"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/config"
	"github.com/Savio09/gittok-ios-backend/internal/feed"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

func main() {
	limit := flag.Int("limit", 10, "maximum number of curated seed repositories to warm")
	timeout := flag.Duration("timeout", 90*time.Second, "overall warm-up deadline")
	flag.Parse()

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("catalogwarm: invalid config: %v", err)
	}
	if cfg.DatabaseURL == "" {
		log.Fatal("catalogwarm: DATABASE_URL is required to persist warmed previews")
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	db, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("catalogwarm: open postgres: %v", err)
	}
	defer db.Close()

	scheduler, err := githubclient.NewScheduler(githubclient.DefaultScheduleLimits())
	if err != nil {
		log.Fatalf("catalogwarm: scheduler: %v", err)
	}
	defer scheduler.Close()

	client, err := githubclient.NewPublic(cfg.PublicToken,
		githubclient.WithUserAgent("gittok-catalogwarm"),
		githubclient.WithScheduler(scheduler),
	)
	if err != nil {
		log.Fatalf("catalogwarm: github client: %v", err)
	}
	if err := client.VerifyCredential(ctx); err != nil {
		log.Fatalf("catalogwarm: verify credential: %v", err)
	}

	svc, err := analysis.NewPublicServiceFromClient(client)
	if err != nil {
		log.Fatalf("catalogwarm: analysis service: %v", err)
	}
	limits := analysis.DefaultCacheLimits()
	if cfg.PreviewCacheTTL > 0 {
		limits.TTL = cfg.PreviewCacheTTL
	}
	if err := svc.UsePersistentCache(db, limits, time.Now); err != nil {
		log.Fatalf("catalogwarm: persistent cache: %v", err)
	}

	slugs := feed.CuratedSeedSlugs
	if *limit > 0 && *limit < len(slugs) {
		slugs = slugs[:*limit]
	}

	warmed := 0
	for _, slug := range slugs {
		if ctx.Err() != nil {
			log.Printf("catalogwarm: stopping early (%v)", ctx.Err())
			break
		}
		owner, name, ok := strings.Cut(slug, "/")
		if !ok {
			continue
		}
		start := time.Now()
		p, err := svc.Preview(ctx, owner, name)
		if err != nil {
			log.Printf("catalogwarm: %s failed (%s): %v", slug, time.Since(start).Round(time.Millisecond), err)
			continue
		}
		warmed++
		setupCmd := "<none>"
		if s := preview.SummarizeSetupFromPreview(&p); s != nil && s.Command != "" {
			setupCmd = s.Command
		}
		log.Printf("catalogwarm: %s ok (%s) kind=%s setup=%q", slug, time.Since(start).Round(time.Millisecond), p.Kind, setupCmd)
	}
	log.Printf("catalogwarm: completed %d/%d repositories", warmed, len(slugs))
}
