// Command corpuscapture records sanitized, provenance-labelled snapshots of real
// repositories for the classifier's offline acceptance corpus. It performs only
// bounded read-only GitHub API reads, mirroring the analysis path exactly:
// metadata, the default branch resolved to a commit SHA, the bounded tree at
// that SHA, the canonical file selection, and a bounded contents fetch — every
// read at the same immutable revision. Files fetched beyond the selection (the
// decisive evidence a reference judgment needs) come only from extras.json,
// each with a written reason, and are recorded separately from the selection.
// Anything that looks like a credential is withheld, not stored.
//
// Usage:
//
//	GITHUB_PUBLIC_TOKEN=... go run ./cmd/corpuscapture -out internal/crawler/testdata/corpus owner/repo ...
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/corpus"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

func main() {
	out := flag.String("out", "internal/crawler/testdata/corpus", "directory to write snapshots and read extras.json from")
	flag.Parse()

	extras := map[string]map[string]string{}
	if b, err := os.ReadFile(filepath.Join(*out, "extras.json")); err == nil {
		if err := json.Unmarshal(b, &extras); err != nil {
			fail("extras.json: %v", err)
		}
	}

	client, err := githubclient.NewPublic(os.Getenv("GITHUB_PUBLIC_TOKEN"))
	if err != nil {
		fail("public credential configuration rejected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err = client.VerifyCredential(ctx)
	cancel()
	if err != nil {
		fail("public credential verification failed")
	}
	ctx = context.Background()
	for _, slug := range flag.Args() {
		s, err := capture(ctx, client, slug, extras[slug])
		if err != nil {
			fail("%s: %v", slug, err)
		}
		file := filepath.Join(*out, strings.ReplaceAll(slug, "/", "__")+".json")
		if err := s.Save(file); err != nil {
			fail("%s: %v", slug, err)
		}
		fmt.Printf("%s @ %s (%s): %d entries, %d selected, %d extras, %d read, %d skipped -> %s\n",
			slug, s.ResolvedSHA[:12], s.RequestedRef, len(s.Tree.Entries), len(s.Selected), len(s.Extras), len(s.Files), len(s.Skipped), file)
	}
}

func capture(ctx context.Context, c *githubclient.Client, slug string, extras map[string]string) (corpus.Snapshot, error) {
	owner, name, ok := strings.Cut(slug, "/")
	if !ok || !preview.ValidIdentity(owner, name) {
		return corpus.Snapshot{}, fmt.Errorf("want owner/repo")
	}
	if c == nil || (c.Mode() != "anonymous" && c.Mode() != "public-token") {
		return corpus.Snapshot{}, fmt.Errorf("capture requires a public-only client")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ctx = githubclient.NewRequestBudget(64, 2<<20).Context(ctx)
	repo, err := c.GetRepo(ctx, owner, name)
	if err != nil {
		return corpus.Snapshot{}, fmt.Errorf("metadata: %w", err)
	}
	if !repo.Public || repo.ID <= 0 || !preview.ValidIdentity(repo.Owner, repo.Name) {
		return corpus.Snapshot{}, fmt.Errorf("public repository identity unavailable")
	}
	owner, name = repo.Owner, repo.Name
	sha, err := c.ResolveRef(ctx, owner, name, repo.DefaultBranch)
	if err != nil || !githubclient.ValidCommitID(sha) {
		return corpus.Snapshot{}, fmt.Errorf("immutable revision unavailable")
	}
	treeLimits, contentLimits := githubclient.DefaultTreeLimits(), githubclient.DefaultContentLimits()
	tree, err := c.GetTree(ctx, owner, name, sha, treeLimits)
	if err != nil {
		return corpus.Snapshot{}, fmt.Errorf("tree: %w", err)
	}

	s := corpus.Snapshot{
		Version: 2, RepoID: repo.ID, Visibility: "public",
		Repo: owner + "/" + name, SourceURL: repo.HTMLURL, CapturedAt: time.Now().UTC().Format(time.RFC3339),
		RequestedRef: repo.DefaultBranch, ResolvedSHA: sha, Language: repo.Language, Archived: repo.Archived,
		TreeLimits: treeLimits, ContentLimits: contentLimits,
		Tree:   corpus.Tree{Truncated: tree.Truncated, DepthLimited: tree.DepthLimited, MaxDepth: tree.MaxDepth},
		Extras: map[string]string{}, Files: map[string]corpus.File{}, Skipped: map[string]string{},
	}
	for _, e := range tree.Entries {
		s.Tree.Entries = append(s.Tree.Entries, corpus.Entry{Path: e.Path, Type: e.Type, Size: e.Size, Mode: e.Mode, SHA: e.SHA})
	}
	for _, f := range crawler.SelectFiles(tree.Entries, crawler.DefaultSelectionBudget()) {
		s.Selected = append(s.Selected, f.Path)
	}
	usage := captureUsage{}
	if err := fetchInto(ctx, c, owner, name, sha, s.Selected, contentLimits, &s, &usage); err != nil {
		return corpus.Snapshot{}, err
	}

	var extraPaths []string
	for p, why := range extras {
		if _, done := s.Files[p]; !done {
			extraPaths = append(extraPaths, p)
		}
		s.Extras[p] = why
	}
	sort.Strings(extraPaths)
	if err := fetchInto(ctx, c, owner, name, sha, extraPaths, contentLimits, &s, &usage); err != nil {
		return corpus.Snapshot{}, err
	}
	verified, err := c.GetRepo(ctx, owner, name)
	if err != nil || !verified.Public || verified.ID != repo.ID || verified.Owner != owner || verified.Name != name {
		return corpus.Snapshot{}, fmt.Errorf("public repository identity changed or could not be revalidated")
	}
	if err := s.CheckSanitized(); err != nil {
		return corpus.Snapshot{}, err
	}
	return s, nil
}

// fetchInto reads paths at sha within limits and records every outcome,
// withholding anything that looks like a credential.
type captureUsage struct{ files, bytes int }

func fetchInto(ctx context.Context, c *githubclient.Client, owner, name, sha string, paths []string, limits githubclient.ContentLimits, s *corpus.Snapshot, usage *captureUsage) error {
	if len(paths) == 0 {
		return nil
	}
	regular := map[string]bool{}
	for _, e := range s.Tree.Entries {
		regular[e.Path] = e.Type == "blob" && (e.Mode == "100644" || e.Mode == "100755") && githubclient.ValidCommitID(e.SHA)
	}
	filtered := make([]string, 0, len(paths))
	remainingFiles := limits.MaxFiles - usage.files
	limits.MaxTotalBytes -= usage.bytes
	for _, p := range paths {
		if !regular[p] {
			s.Skipped[p] = "not a verified regular file in the captured Git tree"
			continue
		}
		if remainingFiles <= len(filtered) || limits.MaxTotalBytes <= 0 {
			s.Skipped[p] = "shared capture file/byte limit reached"
			continue
		}
		filtered = append(filtered, p)
	}
	if len(filtered) == 0 {
		return nil
	}
	limits.MaxFiles = remainingFiles
	// Charge attempted acquisition even when data is absent or later withheld.
	usage.files += len(filtered)
	got, err := c.GetFileContents(ctx, owner, name, sha, filtered, limits)
	if err != nil {
		return fmt.Errorf("contents: %w", err)
	}
	for _, f := range got.Files {
		usage.bytes += len(f.Content)
		if corpus.Secretish(f.Path, f.Content) {
			s.Skipped[f.Path] = "withheld from the corpus: looks like a credential"
			continue
		}
		s.Files[f.Path] = corpus.File{Content: f.Content, Size: f.Size, Truncated: f.Truncated}
	}
	for _, sk := range got.Skipped {
		s.Skipped[sk.Path] = sk.Reason
	}
	return nil
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "corpuscapture: "+format+"\n", args...)
	os.Exit(1)
}
