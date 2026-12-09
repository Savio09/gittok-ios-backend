package crawler

import (
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestStandaloneDocumentsAcquiredWithinExistingCaps(t *testing.T) {
	got := paths(SelectFiles(blobs("go.mod", "ARCHITECTURE.md", "SETUP.md", "TESTING.md"), DefaultSelectionBudget()))
	want := []string{"go.mod", "ARCHITECTURE.md", "SETUP.md", "TESTING.md"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("standalone source families missing: got %v want %v", got, want)
	}
	for _, name := range []string{"ARCHITECTURE.md", "SETUP.md", "TESTING.md"} {
		got := SelectFiles(saturatedContributionTree(name), DefaultSelectionBudget())
		if len(got) != 16 || !contains(got, name) {
			t.Fatalf("standalone reservation missing: %s %v", name, paths(got))
		}
		for _, protected := range []string{"package.json", "app.ts", "index.ts", "main.py", "server.js"} {
			if !contains(got, protected) {
				t.Fatal("protected source lost", protected)
			}
		}
	}
}

func TestStandaloneDocumentsExactRecognition(t *testing.T) {
	for _, family := range []struct {
		stem string
		want InstructionDocumentFamily
	}{{"ARCHITECTURE", DocumentArchitecture}, {"SETUP", DocumentSetup}, {"TESTING", DocumentTesting}, {"CONTRIBUTING", DocumentContribution}} {
		for _, ext := range []string{"", ".md", ".markdown", ".rst", ".txt"} {
			for _, stem := range []string{family.stem, strings.ToLower(family.stem)} {
				name := stem + ext
				if got := InstructionDocument("nested/" + name); got != family.want {
					t.Fatalf("%s family %q", name, got)
				}
				if IsContributionDocument(name) != (family.want == DocumentContribution) {
					t.Fatal("contribution contract broadened", name)
				}
			}
		}
	}
	for _, name := range []string{"INSTALL.md", "BUILDING.md", "HACKING.md", "TEST.md", "ARCH.md", "ARCHITECTURE.mdx", "SETUP.html", "TESTING.pdf", "ARCHITECTURE.template.md", "SETUP-extra.txt", "TESTING.go", "setup.py"} {
		if InstructionDocument(name) != DocumentNone {
			t.Fatal("unsupported family", name)
		}
	}
	if scoreTreeFile("setup.py").score != 100 || !scoreTreeFile("testing.go").isSource {
		t.Fatal("existing source/manifest meanings changed")
	}
}

func TestStandaloneDocumentsReservationScopeAndPriority(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra []string
		want  string
	}{
		{"root", []string{"ARCHITECTURE.txt", ".github/SETUP.md", "docs/TESTING.md"}, "ARCHITECTURE.txt"},
		{"github", []string{".github/SETUP.md", "docs/TESTING.md", "packages/p00/ARCHITECTURE.md"}, ".github/SETUP.md"},
		{"docs", []string{"docs/TESTING.md", "packages/p00/ARCHITECTURE.md"}, "docs/TESTING.md"},
		{"component", []string{"packages/p00/ARCHITECTURE.md"}, "packages/p00/ARCHITECTURE.md"},
		{"component-identity", []string{"modules/docs/go.mod", "modules/docs/SETUP.md"}, "modules/docs/SETUP.md"},
		{"supporting", []string{"examples/pkg/go.mod", "examples/pkg/SETUP.md", "tools/go.mod", "tools/TESTING.md", "docs/deep/ARCHITECTURE.md", "other/SETUP.md"}, ""},
		{"contribution-first", []string{"ARCHITECTURE.md", "SETUP.md", "TESTING.md", "packages/p00/CONTRIBUTING.md"}, "packages/p00/CONTRIBUTING.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := saturatedContributionTree(tc.extra...)
			got := SelectFiles(tree, DefaultSelectionBudget())
			count := 0
			for _, f := range got {
				if InstructionDocument(f.Path) != DocumentNone {
					count++
					if f.Path != tc.want {
						t.Fatal("wrong reserved guide", paths(got))
					}
				}
			}
			if count > 1 || (count == 1) != (tc.want != "") || len(got) != 16 {
				t.Fatal("reservation/cap", paths(got))
			}
			for n := 1; n <= 6; n++ {
				budget := DefaultSelectionBudget()
				budget.MaxFiles = n
				bounded := SelectFiles(tree, budget)
				if len(bounded) > n {
					t.Fatal("tiny cap grew")
				}
				if n <= 5 && tc.want != "" && contains(bounded, tc.want) {
					t.Fatal("guide displaced entry/root manifest", paths(bounded))
				}
			}
			slices.Reverse(tree)
			if !reflect.DeepEqual(got, SelectFiles(tree, DefaultSelectionBudget())) {
				t.Fatal("input order changed selection")
			}
		})
	}
	for _, bad := range []githubclient.TreeEntry{{Path: "ARCHITECTURE.md", Type: "blob", Mode: "120000"}, {Path: "ARCHITECTURE.md", Type: "tree", Mode: "040000"}, {Path: "ARCHITECTURE.md", Type: "commit", Mode: "160000"}, {Path: "ARCHITECTURE.md", Type: "blob", Mode: "100600"}} {
		tree := append(saturatedContributionTree("docs/TESTING.md"), bad)
		got := SelectFiles(tree, DefaultSelectionBudget())
		if !contains(got, "docs/TESTING.md") || contains(got, "ARCHITECTURE.md") {
			t.Fatal("unsafe reservation", paths(got))
		}
	}
	tree := append(saturatedContributionTree("ARCHITECTURE.md", "docs/TESTING.md"), githubclient.TreeEntry{Path: "ARCHITECTURE.md", Type: "blob"})
	if got := SelectFiles(tree, DefaultSelectionBudget()); !contains(got, "docs/TESTING.md") || contains(got, "ARCHITECTURE.md") {
		t.Fatal("duplicate reserved", paths(got))
	}
}
