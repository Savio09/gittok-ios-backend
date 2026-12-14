package crawler

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func saturatedContributionTree(extra ...string) []githubclient.TreeEntry {
	names := []string{"package.json", "app.ts", "index.ts", "server.js", "main.py"}
	for n := 0; n < 20; n++ {
		names = append(names, fmt.Sprintf("packages/p%02d/package.json", n))
	}
	return blobs(append(names, extra...)...)
}
func TestContributionReservationExactSaturationAndOrder(t *testing.T) {
	tree := saturatedContributionTree("CONTRIBUTING.md")
	want := []string{"package.json"}
	for n := 0; n < 10; n++ {
		want = append(want, fmt.Sprintf("packages/p%02d/package.json", n))
	}
	want = append(want, "CONTRIBUTING.md", "app.ts", "index.ts", "main.py", "server.js")
	got := SelectFiles(tree, DefaultSelectionBudget())
	if !reflect.DeepEqual(paths(got), want) {
		t.Fatalf("saturation paths %v want %v", paths(got), want)
	}
	random := rand.New(rand.NewSource(42))
	for n := 0; n < 30; n++ {
		random.Shuffle(len(tree), func(i, j int) { tree[i], tree[j] = tree[j], tree[i] })
		if other := SelectFiles(tree, DefaultSelectionBudget()); !reflect.DeepEqual(got, other) {
			t.Fatal("tree order changed complete ranked output")
		}
	}
}
func TestContributionReservationEligibleScopes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra []string
		want  string
	}{
		{"root", []string{"docs/CONTRIBUTING.md", ".github/CONTRIBUTING.md", "CONTRIBUTING.txt", "packages/p00/CONTRIBUTING.md"}, "CONTRIBUTING.txt"},
		{"github", []string{"docs/CONTRIBUTING.md", ".github/CONTRIBUTING.md", "packages/p00/CONTRIBUTING.md"}, ".github/CONTRIBUTING.md"},
		{"docs", []string{"docs/CONTRIBUTING.md", "packages/p00/CONTRIBUTING.md"}, "docs/CONTRIBUTING.md"},
		{"component", []string{"packages/p00/CONTRIBUTING.md"}, "packages/p00/CONTRIBUTING.md"},
		{"component-name", []string{"modules/docs/package.json", "modules/docs/CONTRIBUTING.md"}, "modules/docs/CONTRIBUTING.md"},
		{"command-name", []string{"cmd/docs/go.mod", "cmd/docs/CONTRIBUTING.md"}, "cmd/docs/CONTRIBUTING.md"},
		{"deep-command-name", []string{"modules/docs/go.mod", "modules/docs/cmd/test/go.mod", "modules/docs/cmd/test/CONTRIBUTING.md"}, "modules/docs/cmd/test/CONTRIBUTING.md"},
		{"supporting", []string{"examples/pkg/package.json", "examples/pkg/CONTRIBUTING.md", "tests/CONTRIBUTING.md", "tools/package.json", "tools/CONTRIBUTING.md", "cmd/tool/testdata/go.mod", "cmd/tool/testdata/CONTRIBUTING.md", "docs/deep/CONTRIBUTING.md", ".github/deep/CONTRIBUTING.md"}, ""},
		{"undeclared", []string{"other/CONTRIBUTING.md"}, ""},
		{"directory-case", []string{"Docs/CONTRIBUTING.md", ".GitHub/CONTRIBUTING.md"}, ""},
		{"prefix", []string{"contributing-tools.js", "CONTRIBUTING.template.md", "contributing-notes"}, ""},
		{"lexical", []string{"CONTRIBUTING.md", "Contributing"}, "CONTRIBUTING.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := SelectFiles(saturatedContributionTree(tc.extra...), DefaultSelectionBudget())
			for _, p := range tc.extra {
				if slices.Contains([]string{"modules/docs/package.json", "cmd/docs/go.mod", "modules/docs/go.mod", "modules/docs/cmd/test/go.mod", "examples/pkg/package.json", "tools/package.json", "cmd/tool/testdata/go.mod"}, p) {
					continue
				}
				if contains(got, p) != (p == tc.want) {
					t.Fatalf("scope %s selection %v", p, paths(got))
				}
			}
			if len(got) != 16 {
				t.Fatalf("changed total bound %d", len(got))
			}
		})
	}
	for _, name := range []string{"Contributing", "CONTRIBUTING.MD", "contributing.markdown", "contributing.rst", "contributing.txt"} {
		if !contains(SelectFiles(saturatedContributionTree(name), DefaultSelectionBudget()), name) {
			t.Fatal("exact basename omitted", name)
		}
	}
}
func TestContributionReservationRejectsAmbiguousAndNonregularCandidates(t *testing.T) {
	for _, bad := range []githubclient.TreeEntry{{Path: "CONTRIBUTING.md", Type: "blob", Mode: "120000"}, {Path: "CONTRIBUTING.md", Type: "tree", Mode: "040000"}, {Path: "CONTRIBUTING.md", Type: "commit", Mode: "160000"}, {Path: "CONTRIBUTING.md", Type: "blob", Mode: "100600"}} {
		tree := append(saturatedContributionTree(".github/CONTRIBUTING.txt"), bad)
		got := SelectFiles(tree, DefaultSelectionBudget())
		if !contains(got, ".github/CONTRIBUTING.txt") || contains(got, "CONTRIBUTING.md") {
			t.Fatalf("invalid candidate reserved %+v: %v", bad, paths(got))
		}
	}
	for _, conflict := range []githubclient.TreeEntry{{Path: "CONTRIBUTING.md", Type: "blob", Mode: "100644"}, {Path: "CONTRIBUTING.md", Type: "tree", Mode: "040000"}} {
		tree := append(saturatedContributionTree("CONTRIBUTING.md", ".github/CONTRIBUTING.txt"), conflict)
		got := SelectFiles(tree, DefaultSelectionBudget())
		if !contains(got, ".github/CONTRIBUTING.txt") || contains(got, "CONTRIBUTING.md") {
			t.Fatal("ambiguous path won reservation", paths(got))
		}
	}
	for _, mode := range []string{"", "100644", "100755"} {
		tree := saturatedContributionTree()
		tree = append(tree, githubclient.TreeEntry{Path: "CONTRIBUTING.md", Type: "blob", Mode: mode})
		if !contains(SelectFiles(tree, DefaultSelectionBudget()), "CONTRIBUTING.md") {
			t.Fatal("regular candidate omitted", mode)
		}
	}
}
func TestContributionReservationTinyBudgetsKeepProtectedEntriesAndRootManifests(t *testing.T) {
	tree := blobs("go.mod", "package.json", "Dockerfile", "go.work", "CONTRIBUTING.md", "a/main.go", "b/main.go", "c/main.go", "extra.go")
	for _, entry := range []int{0, 1, 4} {
		for files := 1; files <= 6; files++ {
			b := SelectionBudget{MaxFiles: files, MaxEntry: entry, MaxSource: 1, MaxPerBase: 3}
			got := SelectFiles(tree, b)
			reserved := 3
			if entry > 0 && entry < reserved {
				reserved = entry
			}
			if files < reserved {
				reserved = files
			}
			roots := files - reserved
			if roots > 2 {
				roots = 2
			}
			if len(got) > files || contains(got, "CONTRIBUTING.md") != (files > reserved+roots) {
				t.Fatalf("budget %+v: %v", b, paths(got))
			}
			for n, p := range []string{"a/main.go", "b/main.go", "c/main.go"} {
				if n < reserved && !contains(got, p) {
					t.Fatal("entry displaced", b, p)
				}
			}
			for n, p := range []string{"go.mod", "package.json"} {
				if n < roots && !contains(got, p) {
					t.Fatal("root manifest displaced", b, p)
				}
			}
		}
	}
	many := blobs("go.mod", "package.json", "Cargo.toml", "pyproject.toml", "requirements.txt", "Gemfile", "pom.xml", "build.gradle", "composer.json", "pubspec.yaml", "setup.py", "CONTRIBUTING.md")
	if got := SelectFiles(many, SelectionBudget{MaxFiles: 6}); contains(got, "CONTRIBUTING.md") || len(got) != 6 {
		t.Fatal("guide displaced protected root manifest", paths(got))
	}
	for _, total := range []int{-1, 0} {
		got := SelectFiles(blobs("CONTRIBUTING.md", ".github/CONTRIBUTING.md", "docs/CONTRIBUTING.md", "lib/a.go", "lib/b.go"), SelectionBudget{MaxFiles: total, MaxPerBase: 1, MaxSource: 1})
		if len(got) != 2 || !contains(got, "CONTRIBUTING.md") {
			t.Fatal("nonpositive total bypassed other caps", paths(got))
		}
	}
}
func TestContributionReservationNoGuideMatchesLiteralPriorSelection(t *testing.T) {
	var cases []struct {
		Name     string
		Paths    []string
		Budget   SelectionBudget
		Selected []SelectedFile
	}
	raw, err := os.ReadFile("testdata/contribution_no_guide_v1.json")
	if err != nil || json.Unmarshal(raw, &cases) != nil {
		t.Fatal("baseline", err)
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			got := SelectFiles(blobs(tc.Paths...), tc.Budget)
			if !reflect.DeepEqual(got, tc.Selected) {
				t.Fatalf("no-guide selection changed: %+v want %+v", got, tc.Selected)
			}
		})
	}
}
