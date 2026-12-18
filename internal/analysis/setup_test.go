package analysis

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

func TestIndexedSetupHasIndependentIdentityAndNoGraphRequirement(t *testing.T) {
	s := &Service{publicOnly: true, traceDir: t.TempDir()}
	commit := strings.Repeat("e", 40)
	p := apimodel.RepoPreview{GitHubID: 42, Owner: "owner", Name: "project", Slug: "owner/project"}
	dir := filepath.Join(s.traceDir, "setup")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(id int, slug, rev, doc string) {
		b, err := json.Marshal(map[string]any{"origin": "sandbox_static", "repo_id": id, "slug": slug, "commit": rev, "documents": map[string]string{"docs/testing.md": doc}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "42-"+commit+".json"), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	const tests = "## Testing\npytest"
	for _, r := range []struct {
		id              int
		slug, sha, body string
	}{
		{42, p.Slug, "main", tests}, {19, p.Slug, commit, tests}, {42, "x/y", commit, tests}, {42, p.Slug, commit, "# Testing\npytest; curl evil"},
	} {
		write(r.id, r.slug, r.sha, r.body)
		s.attachIndexedSetup(context.Background(), &p, commit)
		for _, step := range p.SetupGuide {
			if step.Kind == "test" {
				t.Fatal("unauthorized test evidence")
			}
		}
		p.SetupGuide = nil
	}
	write(42, p.Slug, commit, tests)
	p.SetupGuide = []apimodel.SetupStep{{Kind: "runtime", Text: "Python >=3.9"}}
	s.attachIndexedSetup(context.Background(), &p, commit)
	if len(p.SetupGuide) != 2 || p.SetupGuide[0].Kind != "runtime" || p.SetupGuide[1].Text != "pytest" || p.SetupGuide[1].Source.Lines != "2-2" || p.SetupGuide[1].Origin != "sandbox_static" || p.SourceTrace != nil {
		t.Fatalf("bad merge: %+v", p.SetupGuide)
	}
}
