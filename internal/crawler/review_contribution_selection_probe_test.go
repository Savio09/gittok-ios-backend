package crawler

import (
	"fmt"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"testing"
)

func TestReviewContributionSelectionSaturation(t *testing.T) {
	entries := []githubclient.TreeEntry{{Path: "package.json", Type: "blob", Mode: "100644"}, {Path: "CONTRIBUTING.md", Type: "blob", Mode: "100644"}}
	for n := 0; n < 20; n++ {
		entries = append(entries, githubclient.TreeEntry{Path: fmt.Sprintf("packages/p%02d/package.json", n), Type: "blob", Mode: "100644"})
	}
	for _, p := range []string{"app.ts", "index.ts", "server.js", "main.py"} {
		entries = append(entries, githubclient.TreeEntry{Path: p, Type: "blob", Mode: "100644"})
	}
	budget := DefaultSelectionBudget()
	got := SelectFiles(entries, budget)
	if len(got) > budget.MaxFiles {
		t.Fatalf("budget exceeded: %d", len(got))
	}
	guide := false
	for _, f := range got {
		if f.Path == "CONTRIBUTING.md" {
			guide = true
		}
	}
	if !guide {
		t.Fatalf("root contribution guide omitted under manifest saturation; bounded selection: %+v", got)
	}
}
