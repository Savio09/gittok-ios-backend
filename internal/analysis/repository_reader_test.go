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

func TestReaderQueueUsesOnlyPublicCoordinates(t *testing.T) {
	s := &Service{}
	dir := t.TempDir()
	s.UseRepositoryReader(dir)
	p := apimodel.RepoPreview{GitHubID: 42, Owner: "demo", Name: "project", Slug: "demo/project", Description: "keep this off the queue"}
	commit := strings.Repeat("a", 40)
	s.attachPreviewGuidance(context.Background(), &p, commit)
	s.publicOnly = true
	s.attachPreviewGuidance(context.Background(), &p, "main")
	path := filepath.Join(dir, "requests", "42-"+commit+".json")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("unverified preview queued")
	}
	s.attachPreviewGuidance(context.Background(), &p, commit)
	s.attachPreviewGuidance(context.Background(), &p, commit)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var job map[string]any
	if json.Unmarshal(data, &job) != nil || len(job) != 3 || job["id"] != float64(42) || job["slug"] != p.Slug || job["commit"] != commit {
		t.Fatalf("bad request %s", data)
	}
	files, _ := os.ReadDir(filepath.Dir(path))
	if len(files) != 1 || p.ReaderPending {
		t.Fatal("duplicate or offline processing")
	}
}

func TestReaderReportAddsCitedNotesAndRealSetupOnly(t *testing.T) {
	dir := t.TempDir()
	s := &Service{publicOnly: true}
	s.UseRepositoryReader(dir)
	const body = "def cleanup(text):\n    return text.strip()"
	const slug = "example/project"
	commit := strings.Repeat("a", 40)
	if err := os.MkdirAll(filepath.Join(dir, "reports"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, problem := range []string{"", "quote", "revision", "identity", "summary", "path", "dup", "huge-line", "setup"} {
		t.Run(problem, func(t *testing.T) {
			p := apimodel.RepoPreview{GitHubID: 1, Owner: "example", Name: "project", Slug: slug}
			p.SetupGuide = []apimodel.SetupStep{{Kind: "install", Text: "pip install demo"}}
			note := readerNote{Kind: "behavior", Summary: "Cleanup removes extra whitespace around an input.", Path: "demo.py", Line: 1, Quote: "def cleanup(text):\nreturn text.strip()"}
			report := readerReport{ID: 1, Slug: slug, Commit: commit, Model: readerModel, Documents: map[string]string{"demo.py": body, "pyproject.toml": "[project]\nrequires-python = \">=3.9\""}, Notes: []readerNote{note}}
			switch problem {
			case "quote":
				report.Notes[0].Quote = "return text.upper()"
			case "revision":
				report.Commit = "main"
			case "identity":
				report.ID = 9
			case "summary":
				report.Notes[0].Summary = "Run sudo rm -rf to update this package."
			case "path":
				report.Documents["../test.py"] = "example"
			case "dup":
				report.Notes = append(report.Notes, note)
			case "huge-line":
				report.Notes[0].Line = 1 << 62
			case "setup":
				report.Notes[0].Kind = "setup"
			}
			data, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(dir, "reports", "1-"+commit+".json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			s.attachPreviewGuidance(context.Background(), &p, commit)
			if problem != "" {
				if len(p.RepositoryNotes) != 0 || len(p.SetupGuide) != 1 {
					t.Fatalf("invalid report changed the preview %+v", p)
				}
				return
			}
			if len(p.RepositoryNotes) != 1 || p.RepositoryNotes[0].Source.URL != "https://github.com/"+slug+"/blob/"+commit+"/demo.py#L1-L2" || p.ReaderPending || len(p.SetupGuide) != 2 || p.SetupGuide[0].Text != "Python >=3.9" || p.SetupGuide[0].Origin != "azure_reader" {
				t.Fatalf("lost validated evidence: %+v", p)
			}
		})
	}
}

func TestReaderDistinguishesPolicyFromPractice(t *testing.T) {
	const guidance = "changes we can accept. Generally, we are not keen on new features. Even if\nthey are small, they add overhead."
	const example = "assert.equal(slugify('Foo Bar'), 'foo-bar');"
	r := readerReport{Documents: map[string]string{"README-dev.md": guidance, "test.js": example}, Notes: []readerNote{
		{Kind: "contribute", Path: "README-dev.md", Summary: "Only submit very small changes.", Line: 1, Quote: guidance},
	}}
	got := r.review()
	if len(got) != 1 || got[0].Kind != "contribute" || got[0].Summary != "Generally, we are not keen on new features." {
		t.Fatalf("maintainer policy was rewritten: %+v", got)
	}
	r.Notes[0] = readerNote{Kind: "contribute", Path: "test.js", Summary: "Try slugify with Foo Bar as the input.", Line: 1, Quote: example}
	got = r.review()
	if len(got) != 1 || got[0].Kind != "practice" {
		t.Fatalf("existing test became a contribution: %+v", got)
	}
}

func TestReaderOnlySignalsAnActiveBridge(t *testing.T) {
	dir := t.TempDir()
	s := &Service{readerDir: dir, publicOnly: true}
	p := apimodel.RepoPreview{GitHubID: 1, Slug: "o/r", Owner: "o", Name: "r"}
	if err := os.WriteFile(filepath.Join(dir, "active"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	s.attachPreviewGuidance(context.Background(), &p, strings.Repeat("a", 40))
	if !p.ReaderPending {
		t.Fatal("queued review invisible while the bridge is online")
	}
}
