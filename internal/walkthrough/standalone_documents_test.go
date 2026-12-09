package walkthrough

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// The optional export writes the exact tested public projection for reciprocal
// native decoding. It never changes expected values or records live sources.
func exportStandaloneFixture(t *testing.T, name string, p apimodel.RepoPreview) {
	t.Helper()
	dir := os.Getenv("GITTOK_STANDALONE_FIXTURE_DIR")
	if dir == "" {
		return
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".json"), append(raw, '\n'), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestStandaloneDocumentsCompositionAndReciprocalFixtures(t *testing.T) {
	for _, mode := range []string{"mixed", "standalone", "unavailable", "refused"} {
		t.Run(mode, func(t *testing.T) {
			g := composeRepository()
			switch mode {
			case "mixed":
				g.files["ARCHITECTURE.md"] = "# Architecture\n\nThe document separates the browser from its data adapter.\n"
			case "standalone":
				delete(g.files, "CONTRIBUTING.md")
				g.files["SETUP.md"] = "# Setup\n\nThe document recommends installing the declared dependencies.\n"
				g.files["TESTING.md"] = "# Testing\n\nThe document recommends running the declared test script.\n"
			case "unavailable":
				delete(g.files, "CONTRIBUTING.md")
			case "refused":
				delete(g.files, "CONTRIBUTING.md")
				g.files["SETUP.md"] = "A benign first paragraph.\n\nSynthetic value: " + "gh" + "p_" + strings.Repeat("A", 30)
			}
			g.entries = nil
			for name, text := range g.files {
				g.entries = append(g.entries, githubclient.TreeEntry{Path: name, Type: "blob", Mode: "100644", Size: len(text)})
			}
			tr := &composeTransport{g: g, commit: strings.Repeat("a", 40)}
			service := analysis.NewPublicService(githubclient.WithHTTPClient(&http.Client{Transport: tr}), githubclient.WithMaxRetries(0))
			if mode == "refused" {
				p, err := service.Preview(context.Background(), g.repo.Owner, g.repo.Name)
				if err != nil {
					t.Fatal(err)
				}
				for _, section := range p.Sections {
					if section.Title == "Contribution documents" && (len(section.Claims) != 0 || section.Body != "Contribution guidance is unavailable in the inspected sources.") {
						t.Fatal("refused document linked")
					}
				}
				raw, _ := json.Marshal(p)
				if strings.Contains(string(raw), "gh"+"p_"+strings.Repeat("A", 30)) {
					t.Fatal("synthetic marker leaked")
				}
				exportStandaloneFixture(t, "standalone-source-refused", p)
				return
			}
			acquired, err := service.Acquire(context.Background(), g.repo.Owner, g.repo.Name)
			if err != nil {
				t.Fatal(err)
			}
			source, ok := acquired.SourceSnapshot()
			if !ok {
				t.Fatal("missing actual source")
			}
			inv, err := BeginInvestigation(context.Background(), g, g.repo.Owner, g.repo.Name, analysis.DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			defer inv.Close()
			if err := inv.Seed(); err != nil {
				t.Fatal(err)
			}
			if err := inv.Verify(); err != nil {
				t.Fatal(err)
			}
			accepted := acceptComposeBundle(t, inv.Snapshot(), 3)
			before, reads := tr.calls, len(g.reads)
			p, disposition := composePreview(accepted, &source)
			if disposition != compositionMatchedSource || !reflect.DeepEqual(p.Sections, accepted.Sections()) {
				t.Fatal("document replaced accepted narrative")
			}
			if tr.calls != before || len(g.reads) != reads {
				t.Fatal("composition caused acquisition")
			}
			var documents []apimodel.Claim
			setup := false
			for _, section := range p.SourceContext.Sections {
				if section.Title == "Contribution documents" {
					documents = section.Claims
					if mode == "unavailable" && section.Body != "Contribution guidance is unavailable in the inspected sources." {
						t.Fatal("unavailable wording changed")
					}
				}
				if section.Kind == apimodel.SectionSetup {
					for _, c := range section.Claims {
						setup = setup || c.Source.Ref == "package.json"
					}
				}
			}
			if !setup {
				t.Fatal("declared setup lost")
			}
			var labels []string
			for _, c := range documents {
				labels = append(labels, c.Label)
				if !strings.Contains(c.Limit, "not executed or verified") || !strings.Contains(c.Source.URL, "/blob/"+strings.Repeat("a", 40)+"/") {
					t.Fatal("qualified pinned evidence lost")
				}
			}
			var want []string
			switch mode {
			case "mixed":
				want = []string{"Contribution document", "Architecture document"}
			case "standalone":
				want = []string{"Setup document", "Testing document"}
			}
			if !reflect.DeepEqual(labels, want) {
				t.Fatalf("labels %v want %v", labels, want)
			}
			exportStandaloneFixture(t, "standalone-walkthrough-"+mode, p)
		})
	}
}
