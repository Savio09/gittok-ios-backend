// Command readersync validates locally cached Azure Qwen3 repository reader
// reports and upserts them into PostgreSQL walkthrough_artifacts so hosted
// Render and TestFlight clients serve them without local disk dependencies.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

func main() {
	dirFlag := flag.String("dir", os.Getenv("GITTOK_READER_DIR"), "Path to local reader spool directory containing reports/*.json")
	flag.Parse()

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		log.Fatal("readersync: DATABASE_URL is required")
	}
	if *dirFlag == "" {
		log.Fatal("readersync: -dir or GITTOK_READER_DIR is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := store.Open(ctx, dbURL)
	if err != nil {
		log.Fatalf("readersync: open database: %v", err)
	}
	defer db.Close()

	pattern := filepath.Join(*dirFlag, "reports", "*.json")
	files, err := filepath.Glob(pattern)
	if err != nil {
		log.Fatalf("readersync: glob %s: %v", pattern, err)
	}
	if len(files) == 0 {
		log.Printf("readersync: no report files found matching %s", pattern)
		return
	}

	synced, skipped := 0, 0
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			log.Printf("readersync: skip %s: read error: %v", filepath.Base(path), err)
			skipped++
			continue
		}
		repoID, slug, commit, model, _, notes, err := analysis.ValidateReaderReport(raw)
		if err != nil {
			log.Printf("readersync: skip %s: validation failed: %v", filepath.Base(path), err)
			skipped++
			continue
		}
		rec := store.WalkthroughArtifactRecord{
			RepoID:       repoID,
			CommitSHA:    commit,
			ArtifactKind: "ai_reader",
			Provider:     "azure_qwen",
			Model:        model,
			PayloadJSON:  raw,
			CostMicros:   0,
		}
		if err := db.UpsertWalkthroughArtifact(ctx, rec); err != nil {
			log.Printf("readersync: skip %s (%s): upsert error: %v", filepath.Base(path), slug, err)
			skipped++
			continue
		}
		fmt.Printf("readersync: synced %s (%d @ %s, %d notes)\n", slug, repoID, commit[:7], len(notes))
		synced++
	}
	fmt.Printf("readersync: done — synced %d reports, skipped %d\n", synced, skipped)
}
