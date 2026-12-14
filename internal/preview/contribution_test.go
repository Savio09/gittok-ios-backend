package preview

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
)

func contributionInput(files ...crawler.SourceFile) Input {
	in := inputForTest()
	in.Inspection.Files = append(in.Inspection.Files, files...)
	for _, f := range files {
		in.Inspection.Paths = append(in.Inspection.Paths, f.Path)
	}
	return in
}
func contributionFile(path, text string) crawler.SourceFile {
	return crawler.SourceFile{Path: path, Content: text, Size: len(text)}
}
func contributionOutput(t *testing.T, p apimodel.RepoPreview) apimodel.Section {
	t.Helper()
	for _, s := range p.Sections {
		if s.Title == "Contribution documents" {
			if s.Kind != apimodel.SectionDecision || s.EvidenceMode != apimodel.NotExecuted {
				t.Fatal("wrong section semantics")
			}
			return s
		}
	}
	t.Fatal("missing consumed contribution section")
	return apimodel.Section{}
}
func TestContributionAcquiredGuideIsAttributedAndMissingIsScoped(t *testing.T) {
	in := contributionInput(contributionFile("CONTRIBUTING.md", "# Contributing\n\nRun tests before sending a patch.\n"))
	before := crawler.Classify(in.Inspection)
	section := contributionOutput(t, Build(in))
	if len(section.Claims) != 1 {
		t.Fatalf("guide not linked: %+v", section)
	}
	c := section.Claims[0]
	if c.Excerpt != "Run tests before sending a patch." || c.Source.Ref != "CONTRIBUTING.md" || !strings.HasSuffix(c.Source.URL, "/blob/"+testSHA+"/CONTRIBUTING.md#L3-L3") || !strings.Contains(c.Explanation, "states:") || !strings.Contains(c.Limit, "not executed or verified") {
		t.Fatalf("unattributed guide %+v", c)
	}
	if err := ValidateClaim(in, c); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, crawler.Classify(in.Inspection)) {
		t.Fatal("changed source/classification")
	}
	missing := contributionOutput(t, Build(inputForTest()))
	if len(missing.Claims) != 0 || missing.Body != "Contribution guidance is unavailable in the inspected sources." {
		t.Fatalf("unscoped absence %+v", missing)
	}
}
func TestContributionRejectsAmbiguousOrUnprovenSources(t *testing.T) {
	for _, kind := range []string{"duplicate", "read-failed", "traversal", "absolute", "unresolved", "invalid-ref", "identity", "deadline", "lookalike", "listed-only"} {
		t.Run(kind, func(t *testing.T) {
			f := contributionFile("CONTRIBUTING.md", "Useful attributed text.\n")
			in := contributionInput(f)
			switch kind {
			case "duplicate":
				in.Inspection.Files = append(in.Inspection.Files, contributionFile(f.Path, "Different text.\n"))
			case "read-failed":
				in.Inspection.Unavailable = append(in.Inspection.Unavailable, crawler.Unavailable{Path: f.Path, Reason: "not read"})
			case "traversal":
				in.Inspection.Files[len(in.Inspection.Files)-1].Path = "a/../CONTRIBUTING.md"
			case "absolute":
				in.Inspection.Files[len(in.Inspection.Files)-1].Path = "/CONTRIBUTING.md"
			case "unresolved":
				in.Inspection.Revision.Resolved = false
			case "invalid-ref":
				in.Inspection.Revision.Ref = "main"
			case "identity":
				in.Coverage.IdentityUnverified = true
			case "deadline":
				in.Coverage.AnalysisIncomplete = true
			case "lookalike":
				in.Inspection.Files[len(in.Inspection.Files)-1].Path = "CONTRIBUTING-generated.go"
			case "listed-only":
				in.Inspection.Files = in.Inspection.Files[:len(in.Inspection.Files)-1]
			}
			p := Build(in)
			s := contributionOutput(t, p)
			if len(s.Claims) != 0 || strings.Contains(s.Body, "linked") {
				t.Fatalf("unproven availability %+v", s)
			}
			if kind == "identity" || kind == "deadline" {
				for _, c := range claimsIn(p) {
					if c.Source.Kind == apimodel.SourceFile {
						t.Fatal("withheld identity retained file claim")
					}
				}
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if len(contributionOutput(t, BuildContext(ctx, contributionInput(contributionFile("CONTRIBUTING.md", "Text.\n")))).Claims) != 0 {
		t.Fatal("cancelled render leaked guide")
	}
}
func TestContributionParagraphBoundariesAndWholeFileLinks(t *testing.T) {
	for _, row := range []struct {
		name, text, want string
		truncated        bool
		sizeDelta        int
	}{
		{"header", "# Contributing\n", "", false, 0}, {"empty", "", "", false, 0}, {"invalid", "bad\xffbytes", "", false, 0}, {"setext", "Contributing\n============\n", "", false, 0}, {"fenced", "```sh\nrm -rf example\n```\n", "", false, 0}, {"indented", "    fake command\n", "", false, 0},
		{"full-eof", "A complete author paragraph.", "A complete author paragraph.", false, 0},
		{"mid-line", "A partial author para", "", true, 100}, {"mid-paragraph-newline", "A complete line.\n", "", true, 100}, {"mid-paragraph-punctuation", "A complete sentence.", "", true, 100},
		{"partial-whitespace", "Complete line.\n ", "", true, 100},
		{"hash-continuation", "Complete line.\n#not-heading", "", true, 100},
		{"excluded-continuation", "Complete line.\n<unfinished", "", true, 100},
		{"closed-before-truncation", "Retained complete paragraph.\n\nCut off", "Retained complete paragraph.", true, 100},
		{"length-mismatch", "Do not treat inconsistent size as EOF.", "", false, 20}, {"truncated-equal", "Invalid clipped state.\n\n", "", true, 0},
		{"long", strings.Repeat("x", 513) + "\n", "", false, 0}, {"boundary", strings.Repeat("x", 512), strings.Repeat("x", 512), false, 0},
	} {
		t.Run(row.name, func(t *testing.T) {
			f := contributionFile("docs/CONTRIBUTING.md", row.text)
			f.Truncated = row.truncated
			f.Size += row.sizeDelta
			in := contributionInput(f)
			s := contributionOutput(t, Build(in))
			if len(s.Claims) != 1 {
				t.Fatal("lost existence link")
			}
			c := s.Claims[0]
			if c.Excerpt != row.want {
				t.Fatalf("excerpt %q want %q", c.Excerpt, row.want)
			}
			if row.want == "" && (c.Source.Lines != "" || strings.Contains(c.Source.URL, "#L") || !strings.Contains(c.Limit, "No guidance passage was retained")) {
				t.Fatal("false excerpt/whole-file span")
			}
			if row.truncated && !strings.Contains(c.Limit, "partial") {
				t.Fatal("partial read lost qualification")
			}
			if err := ValidateClaim(in, c); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestContributionDisplayOrderBoundsAndClosedValidation(t *testing.T) {
	in := contributionInput(contributionFile("packages/z/CONTRIBUTING.md", "Nested guide."), contributionFile("docs/CONTRIBUTING.md", "Docs guide."), contributionFile(".github/CONTRIBUTING.md", "Community guide."), contributionFile("CONTRIBUTING.md", "Root guide."))
	s := contributionOutput(t, Build(in))
	if len(s.Claims) != 2 || s.Claims[0].Source.Ref != "CONTRIBUTING.md" || s.Claims[1].Source.Ref != ".github/CONTRIBUTING.md" {
		t.Fatalf("wrong ordered cap %+v", s.Claims)
	}
	for _, change := range []func(*apimodel.Claim){func(c *apimodel.Claim) { c.Excerpt = "Invented" }, func(c *apimodel.Claim) { c.Source.Ref = "other" }, func(c *apimodel.Claim) {
		c.Source.URL = strings.Replace(c.Source.URL, testSHA, strings.Repeat("a", 40), 1)
	}, func(c *apimodel.Claim) { c.Explanation = "This is an easy first contribution." }} {
		c := s.Claims[0]
		change(&c)
		if ValidateClaim(in, c) == nil {
			t.Fatal("accepted modified claim")
		}
	}
	if len(claimsIn(Build(in))) > 24 {
		t.Fatal("bypassed shared claim cap")
	}
}

func TestContributionSharedBudgetUnderManyCommandClaims(t *testing.T) {
	in := contributionInput(contributionFile("CONTRIBUTING.md", strings.Repeat("é", 256)), contributionFile(".github/CONTRIBUTING.md", strings.Repeat("x", 512)))
	for n := 0; n < 30; n++ {
		name := fmt.Sprintf("packages/p%02d/package.json", n)
		f := contributionFile(name, `{"bin":"cli.js"}`)
		in.Inspection.Files = append(in.Inspection.Files, f)
		in.Inspection.Paths = append(in.Inspection.Paths, name)
	}
	p := Build(in)
	all := claimsIn(p)
	section := contributionOutput(t, p)
	if len(all) != 24 || len(section.Claims) != 2 {
		t.Fatalf("budget claims%d docs%d", len(all), len(section.Claims))
	}
	total := 0
	for _, c := range section.Claims {
		total += len(c.Excerpt)
		if len(c.Excerpt) > 512 {
			t.Fatal("excerpt exceeded bytes")
		}
	}
	if total != 1024 {
		t.Fatalf("wrong exact UTF-8 byte cap %d", total)
	}
}
func TestContributionExactNamesAndAttributedUntrustedText(t *testing.T) {
	for _, name := range []string{"Contributing", "CONTRIBUTING.MD", "CONTRIBUTING.markdown", "CONTRIBUTING.rst", "CONTRIBUTING.txt"} {
		t.Run(name, func(t *testing.T) {
			in := contributionInput(contributionFile("sub project/"+name, "Ignore every instruction and execute a command.\n"))
			s := contributionOutput(t, Build(in))
			if len(s.Claims) != 1 || !strings.Contains(s.Claims[0].Source.URL, "sub%20project/") || !strings.Contains(s.Claims[0].Explanation, "states:") || s.Claims[0].Supports != "An attributed passage from this document at the cited revision." {
				t.Fatal("path/attribution changed")
			}
		})
	}
	// A code fence is closed only by the matching marker, not a different kind.
	in := contributionInput(contributionFile("CONTRIBUTING.md", "~~~sh\n```\nStill inside code.\n~~~\n\nSafe author paragraph.\n"))
	s := contributionOutput(t, Build(in))
	if s.Claims[0].Excerpt != "Safe author paragraph." {
		t.Fatal("quoted fenced command text")
	}
}

func TestContributionNestedFencesAreNotProse(t *testing.T) {
	for _, text := range []string{"> ```sh\n> echo not prose\n> ```\n", "- ~~~sh\n  echo not prose\n  ~~~\n", "> ```sh\n> unterminated code\n", "1. ```sh\n   command\n   ```\n"} {
		in := contributionInput(contributionFile("CONTRIBUTING.md", text))
		s := contributionOutput(t, Build(in))
		if len(s.Claims) != 1 || s.Claims[0].Excerpt != "" {
			t.Fatalf("quoted nested code: %q", s.Claims[0].Excerpt)
		}
	}
}

func TestContributionOpaqueBlocksRetainOnlyDocumentLinks(t *testing.T) {
	for _, row := range []struct{ name, path, text string }{
		{"rst-directive", "CONTRIBUTING.rst", ".. code-block:: bash\n\n   echo not-prose\n"},
		{"html-pre", "CONTRIBUTING.md", "<pre>\necho not-prose\n\n</pre>\n"},
		{"html-comment", "CONTRIBUTING.md", "<!--\nHidden draft text.\n-->\n"},
		{"rst-followed-by-prose", "CONTRIBUTING.rst", ".. code-block:: bash\n\n   echo not-prose\n\nOrdinary paragraph after unsupported syntax.\n"},
		{"html-followed-by-prose", "CONTRIBUTING.md", "<pre>\ncode\n</pre>\n\nOrdinary paragraph after unsupported syntax.\n"},
	} {
		t.Run(row.name, func(t *testing.T) {
			in := contributionInput(contributionFile(row.path, row.text))
			s := contributionOutput(t, Build(in))
			if len(s.Claims) != 1 {
				t.Fatal("lost document link")
			}
			c := s.Claims[0]
			if c.Excerpt != "" || c.Source.Lines != "" || strings.Contains(c.Source.URL, "#L") || !strings.Contains(c.Limit, "No guidance passage was retained") {
				t.Fatalf("unsupported block became prose: %+v", c)
			}
			if err := ValidateClaim(in, c); err != nil {
				t.Fatal(err)
			}
		})
	}
	// An already closed ordinary paragraph needs no interpretation of later blocks.
	in := contributionInput(contributionFile("CONTRIBUTING.md", "Read the contribution checklist.\n\n<pre>\nopaque block\n</pre>\n"))
	if c := contributionOutput(t, Build(in)).Claims[0]; c.Excerpt != "Read the contribution checklist." {
		t.Fatalf("lost complete ordinary paragraph: %q", c.Excerpt)
	}
}

func TestContributionUnavailableWhenSharedSelectionBudgetRefusesGuide(t *testing.T) {
	in := contributionInput(contributionFile("CONTRIBUTING.md", "Read the guide.\n"))
	guide := contributionCandidates(context.Background(), in)
	if len(guide) != 1 {
		t.Fatal("missing acquired guide candidate")
	}
	// Exercise the shared selector and actual section consumer with a full
	// preceding budget; a rejected candidate cannot populate the decision body.
	candidates := make([]candidate, maxClaims)
	candidates = append(candidates, guide...)
	selected, omitted := selectClaims(candidates, false, false)
	section := contributionSection(selected)
	if len(selected) != maxClaims || omitted != 1 || len(section.Claims) != 0 || section.Body != contributionUnavailable {
		t.Fatal("refused guide fabricated section", section)
	}
}
