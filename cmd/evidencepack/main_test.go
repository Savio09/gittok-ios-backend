package main

import (
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/crawler"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// Slice 8a: the command selects key files through the canonical crawler
// selector, so the pack and the analysis path never diverge.
func TestKeyFilePathsUseCanonicalSelector(t *testing.T) {
	entries := []githubclient.TreeEntry{
		{Path: "go.mod", Type: "blob"},
		{Path: "README.md", Type: "blob"},
		{Path: "cmd/app/main.go", Type: "blob"},
		{Path: "internal/foo/foo.go", Type: "blob"},
		{Path: "Dockerfile", Type: "blob"},
		{Path: "docs", Type: "tree"},
	}
	got := keyFilePaths(entries)

	selected := crawler.SelectFiles(entries, crawler.DefaultSelectionBudget())
	want := make([]string, len(selected))
	for i, s := range selected {
		want[i] = s.Path
	}

	if len(got) != len(want) {
		t.Fatalf("keyFilePaths = %v, canonical = %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("path[%d] = %q, canonical = %q", i, got[i], want[i])
		}
	}
}

// Slice 8b: the pack surfaces the crawler's verdict and, crucially, the
// limitations a bounded fetch imposed — a skipped key file is incompleteness,
// not a silent negative.
func TestRenderPackShowsClassificationAndLimitations(t *testing.T) {
	repo := githubclient.Repo{Owner: "o", Name: "r", FullName: "o/r"}
	tree := githubclient.FileTree{Entries: []githubclient.TreeEntry{{Path: "go.mod", Type: "blob"}}}
	fetched := githubclient.FetchedContents{}
	class := crawler.Classification{
		Kind:   "other",
		Status: crawler.VerdictInconclusive,
		Observations: []crawler.Observation{{Path: "go.mod", Detail: "present",
			Witness: crawler.Witness{Kind: crawler.WitnessField, Path: "go.mod", Field: []string{"module"}}}},
		Secondary:   []crawler.Observation{{Path: "ui/package.json", Detail: "depends on react", Component: "ui", Role: "frontend"}},
		Limitations: []string{"cmd/service/main.go was not inspected"},
	}

	md := renderPack(repo, tree, []string{"go.mod"}, fetched, class)

	for _, want := range []string{"Classification", "inconclusive", "cmd/service/main.go was not inspected", "`ui` (frontend): `ui/package.json`", "witness: go.mod field module"} {
		if !strings.Contains(md, want) {
			t.Errorf("rendered pack missing %q", want)
		}
	}
}

func TestPackPreservesPinnedRevisionAndCoverage(t *testing.T) {
	repo := githubclient.Repo{Owner: "o", Name: "r", ID: 12}
	files := githubclient.FetchedContents{Files: []githubclient.FileContent{{Path: "dir/a b.go", Content: "package x\n", Size: 10}}}
	sha := strings.Repeat("a", 40)
	p := packProvenance{Revision: crawler.Revision{Ref: sha, Resolved: true}, CapturedAt: time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC), Outcome: "partial", Limitations: []string{"file budget reached"}}
	got := renderPack(repo, githubclient.FileTree{}, []string{"dir/a b.go"}, files, crawler.Classification{}, p)
	for _, want := range []string{sha, "2026-11-10T00:00:00Z", "https://github.com/o/r/blob/" + sha + "/dir/a%20b.go", "file budget reached", "partial"} {
		if !strings.Contains(got, want) {
			t.Fatalf("pack missing %q", want)
		}
	}
	legacy := renderPack(repo, githubclient.FileTree{}, nil, files, crawler.Classification{})
	if strings.Contains(legacy, "/blob/") || !strings.Contains(legacy, "Revision unavailable") {
		t.Fatal("unresolved source was given fabricated provenance")
	}
}
