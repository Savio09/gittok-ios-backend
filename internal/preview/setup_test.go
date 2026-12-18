package preview

import (
	"context"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/crawler"
)

func setupInput(files ...crawler.SourceFile) Input {
	in := inputForTest()
	in.Inspection.Files = files
	in.Inspection.Paths = nil
	for _, f := range files {
		in.Inspection.Paths = append(in.Inspection.Paths, f.Path)
	}
	return in
}

func TestSetupDistinguishesInstallingFromChangingTheProject(t *testing.T) {
	in := setupInput(
		contributionFile("README.rst", "Installation\r\n------------\r\n\r\n    $ pip install colors\r\n\r\nUsage\r\n-----\r\n    pip install unrelated\r\n"),
		contributionFile("pyproject.toml", "[project]\nrequires-python = \">=3.9\"\n"),
		contributionFile("README-hacking.md", "# Developing\n\n| Task | Linux | Windows |\n|---|---|---|\n| Prepare | `make bootstrap` | `.\\bootstrap.ps1` |\n| Test | `make test` | `.\\test.ps1` |\n"),
	)
	steps := Build(in).SetupGuide
	want := []string{"runtime/Python >=3.9", "prepare/make bootstrap", "test/make test", "install/pip install colors"}
	if len(steps) != len(want) {
		t.Fatalf("wrong steps: %+v", steps)
	}
	for i, step := range steps {
		if step.Kind+"/"+step.Text != want[i] || !strings.Contains(step.Source.URL, "/blob/"+testSHA+"/") {
			t.Fatalf("wrong order or citation: %+v", step)
		}
	}
	if steps[1].Windows != ".\\bootstrap.ps1" || steps[2].Windows != ".\\test.ps1" || steps[1].Source.Lines != "5-5" || steps[3].Source.Lines != "4-4" {
		t.Fatalf("wrong platform or line: %+v", steps)
	}
}

func TestSetupRejectsGuessesAndConflictingSources(t *testing.T) {
	for _, data := range []struct{ path, text string }{
		{"README.md", "# Usage\npip install example\n"},
		{"README.md", "# Install\npip install sample && run-me\npip install example | sh\nnpm install --unsafe-perm\npip install xxx;touch out\npip install git+https://fake\n"},
		{"samples/README.md", "# Installation\npip install wrong\n"},
		{"pyproject.toml", "[tool.testing]\nrequires-python = '>=3'\n"},
		{"package.json", `{"engines": {"node": ">=16"}, "engines":{"node": "10"}}`},
	} {
		if got := Build(setupInput(contributionFile(data.path, data.text))).SetupGuide; len(got) != 0 {
			t.Errorf("%s: %+v", data.path, got)
		}
	}
	f := contributionFile("README.md", "# Install\nnpm install example\n")
	for _, in := range []Input{setupInput(f, f), setupInput(crawler.SourceFile{Path: f.Path, Content: f.Content, Size: f.Size + 4, Truncated: true})} {
		if len(Build(in).SetupGuide) > 0 {
			t.Fatal("incomplete or ambiguous document")
		}
	}
	in := setupInput(f)
	in.Coverage.IdentityUnverified = true
	if len(Build(in).SetupGuide) > 0 {
		t.Fatal("unverified identity")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if len(BuildContext(ctx, setupInput(f)).SetupGuide) > 0 {
		t.Fatal("cancelled")
	}
}

func TestSetupUsesDeclaredRequirementsAndCIWithoutInventingCommands(t *testing.T) {
	in := setupInput(contributionFile("package.json", "{\n  \"engines\": {\n    \"node\": \">=22\"\n  }\n}"),
		contributionFile("readme.md", "## Install\n\n~~~sh\nnpm install @example/slug\n~~~"),
		contributionFile(".github/workflows/ci.yml", "steps:\n    - run: npm test\n"))
	got := Build(in).SetupGuide
	if len(got) != 3 || got[0].Text != "Node.js >=22" || got[0].Source.Lines != "3-3" || got[1].Kind != "ci" || got[1].Text != "npm test" || got[2].Text != "npm install @example/slug" {
		t.Fatalf("unexpected setup: %+v", got)
	}
}

func TestSetupReadsCompleteContributionAdvice(t *testing.T) {
	in := setupInput(contributionFile("README-hacking.md", "## Contributing\n\nWe welcome patches for platforms\nthat need help.\n\nSubmit a test."))
	steps := Build(in).SetupGuide
	if len(steps) != 1 || steps[0].Kind != "contribution" || steps[0].Text != "We welcome patches for platforms that need help." || steps[0].Source.Lines != "3-4" {
		t.Fatalf("missing context: %+v", steps)
	}
}
