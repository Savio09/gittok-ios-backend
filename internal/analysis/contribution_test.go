package analysis

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

const contributionProbeCommit = "0123456789abcdef0123456789abcdef01234567"

type contributionProbeSource struct {
	files                  map[string]string
	calls, refs, requested []string
	extra                  []githubclient.TreeEntry
}

func (f *contributionProbeSource) GetRepo(context.Context, string, string) (githubclient.Repo, error) {
	f.calls = append(f.calls, "metadata")
	return githubclient.Repo{ID: 42, Owner: "fixture", Name: "project", FullName: "fixture/project", DefaultBranch: "main", Public: true}, nil
}
func (f *contributionProbeSource) ResolveRef(context.Context, string, string, string) (string, error) {
	f.calls = append(f.calls, "resolve")
	return contributionProbeCommit, nil
}
func (f *contributionProbeSource) GetTree(_ context.Context, owner, name, ref string, _ githubclient.TreeLimits) (githubclient.FileTree, error) {
	f.calls = append(f.calls, "tree")
	f.refs = append(f.refs, ref)
	tree := githubclient.FileTree{Request: githubclient.TreeRequestPath(owner, name, ref)}
	paths := []string{"go.mod", "README.md", "CONTRIBUTING.md"}
	for _, p := range paths {
		if content, ok := f.files[p]; ok {
			tree.Entries = append(tree.Entries, githubclient.TreeEntry{Path: p, Type: "blob", Mode: "100644", Size: len(content)})
		}
	}
	tree.Entries = append(tree.Entries, f.extra...)
	return tree, nil
}
func (f *contributionProbeSource) GetFileContents(_ context.Context, _, _, ref string, paths []string, limits githubclient.ContentLimits) (githubclient.FetchedContents, error) {
	f.calls = append(f.calls, "contents")
	f.refs = append(f.refs, ref)
	f.requested = append([]string(nil), paths...)
	result := githubclient.FetchedContents{}
	for _, p := range paths {
		text := f.files[p]
		result.Files = append(result.Files, githubclient.FileContent{Path: p, Content: text, Size: len(text)})
	}
	return result, nil
}

// Actual acquisition and rendering share the retained source, commit and budget.
func TestContributionSourcePipeline(t *testing.T) {
	for _, present := range []bool{true, false} {
		name := "missing"
		if present {
			name = "acquired"
		}
		t.Run(name, func(t *testing.T) {
			source := &contributionProbeSource{files: map[string]string{"go.mod": "module example.test/library\n\ngo 1.24\n", "README.md": "# Library\n\nA reusable library for bounded examples.\n"}}
			if present {
				source.files["CONTRIBUTING.md"] = "# Contributing\n\nRun go test ./... before submitting changes to this module.\n"
			}
			service := NewService(source)
			service.publicOnly = true
			acquired, err := service.Acquire(context.Background(), "fixture", "project")
			if err != nil {
				t.Fatal(err)
			}
			got, err := service.render(context.Background(), acquired)
			if err != nil {
				t.Fatal(err)
			}
			if acquired.Outcome != OutcomeComplete || acquired.Inspection.Revision.Ref != contributionProbeCommit || !acquired.Inspection.Revision.Resolved {
				t.Fatal("acquisition did not preserve pinned complete source")
			}
			expected := []string{"metadata", "resolve", "tree", "contents", "metadata"}
			if !reflect.DeepEqual(source.calls, expected) || !reflect.DeepEqual(source.refs, []string{contributionProbeCommit, contributionProbeCommit}) {
				t.Fatalf("unexpected calls/refs %v %v", source.calls, source.refs)
			}
			if slices.Contains(acquired.Requested, "CONTRIBUTING.md") != present || slices.Contains(source.requested, "CONTRIBUTING.md") != present {
				t.Fatal("guide acquisition differs")
			}
			if present {
				found := false
				for _, f := range acquired.Inspection.Files {
					if f.Path == "CONTRIBUTING.md" {
						found = true
						if f.Content != source.files[f.Path] || f.Truncated {
							t.Fatal("guide bytes not retained exactly")
						}
					}
				}
				if !found {
					t.Fatal("guide not inspected")
				}
			}
			snapshot, ok := acquired.SourceSnapshot()
			if !ok {
				t.Fatal("source snapshot not sealed")
			}
			encoded, err := snapshot.Encode()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = DecodeSourceSnapshot(encoded, snapshot.Identity(), snapshot.PolicySHA256()); err != nil {
				t.Fatal(err)
			}
			guideCitations := 0
			unavailable := false
			for _, section := range got.Sections {
				unavailable = unavailable || section.Title == "Contribution documents"
				for _, claim := range section.Claims {
					if claim.Source.Ref == "CONTRIBUTING.md" {
						guideCitations++
					}
				}
			}
			expectedCitations := 0
			if present {
				expectedCitations = 1
			}
			if guideCitations != expectedCitations || !unavailable {
				t.Fatalf("missing contribution projection: citations%d section%v", guideCitations, unavailable)
			}
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("present=%v calls=%v refs=%v requested=%v retained_files=%d source_snapshot_bytes=%d guide_citations=%d contribution_unavailable_label=%v", present, source.calls, source.refs, source.requested, len(acquired.Inspection.Files), len(encoded), guideCitations, unavailable)
			if !present && !strings.Contains(string(raw), "Contribution guidance is unavailable in the inspected sources.") {
				t.Fatal("missing scoped unavailable label")
			}
		})
	}
}

func TestContributionCanonicalSelectionExcludesSymlinkDirectoryAndSubmodule(t *testing.T) {
	source := &contributionProbeSource{files: map[string]string{"README.md": "# Source\n\nA source description.\n"}, extra: []githubclient.TreeEntry{{Path: "CONTRIBUTING.md", Type: "blob", Mode: "120000"}, {Path: "CONTRIBUTING.txt", Type: "tree", Mode: "040000"}, {Path: "CONTRIBUTING.rst", Type: "commit", Mode: "160000"}}}
	service := NewService(source)
	service.publicOnly = true
	p, err := service.Preview(context.Background(), "fixture", "project")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(source.requested, []string{"README.md"}) {
		t.Fatalf("unsafe selection %v", source.requested)
	}
	for _, s := range p.Sections {
		for _, c := range s.Claims {
			if strings.Contains(c.Source.Ref, "CONTRIBUTING") {
				t.Fatal("excluded type produced document link")
			}
		}
	}
}

func TestContributionListedGuideOutsideConfiguredFileBudgetIsUnavailable(t *testing.T) {
	source := &contributionProbeSource{files: map[string]string{"go.mod": "module example.test/library\n\ngo 1.24\n", "README.md": "Readme text.\n", "CONTRIBUTING.md": "Guide text.\n"}}
	service := NewService(source)
	service.publicOnly = true
	limits := DefaultLimits()
	limits.MaxFiles = 1
	if err := service.UseLimits(limits); err != nil {
		t.Fatal(err)
	}
	p, err := service.Preview(context.Background(), "fixture", "project")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(source.requested, []string{"go.mod"}) {
		t.Fatalf("expanded acquisition budget %v", source.requested)
	}
	found := false
	for _, s := range p.Sections {
		if s.Title == "Contribution documents" {
			found = true
			if len(s.Claims) != 0 || s.Body != "Contribution guidance is unavailable in the inspected sources." {
				t.Fatal("listed file became acquired guidance")
			}
		}
	}
	if !found {
		t.Fatal("missing unavailable body")
	}
	if !reflect.DeepEqual(source.calls, []string{"metadata", "resolve", "tree", "contents", "metadata"}) {
		t.Fatal("extra acquisition")
	}
}
