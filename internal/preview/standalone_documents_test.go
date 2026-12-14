package preview

import (
	"context"
	"fmt"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestStandaloneDocumentsAttributed(t *testing.T) {
	for _, tc := range []struct{ path, label string }{{"ARCHITECTURE.md", "Architecture document"}, {"SETUP.md", "Setup document"}, {"TESTING.md", "Testing document"}} {
		t.Run(tc.path, func(t *testing.T) {
			in := contributionInput(contributionFile(tc.path, "# Document\n\nAn attributed author paragraph.\n"))
			section := contributionOutput(t, Build(in))
			if len(section.Claims) != 1 {
				t.Fatalf("missing standalone document: %+v", section)
			}
			c := section.Claims[0]
			if c.Label != tc.label || c.Source.Ref != tc.path || c.Excerpt != "An attributed author paragraph." || !strings.Contains(c.Source.URL, "/blob/"+testSHA+"/") || !strings.Contains(c.Limit, "not executed or verified") {
				t.Fatalf("unqualified document %+v", c)
			}
			if err := ValidateClaim(in, c); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStandaloneDocumentsChoiceAndRefusal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []crawler.SourceFile
		want  []string
	}{
		{"contribution-retained", []crawler.SourceFile{contributionFile("docs/CONTRIBUTING.md", "Contribution."), contributionFile("CONTRIBUTING.md", "Root contribution."), contributionFile("ARCHITECTURE.md", "Architecture."), contributionFile("TESTING.md", "Testing.")}, []string{"CONTRIBUTING.md", "ARCHITECTURE.md"}},
		{"different-families", []crawler.SourceFile{contributionFile("ARCHITECTURE.md", "Root architecture."), contributionFile(".github/ARCHITECTURE.md", "Other architecture."), contributionFile("docs/TESTING.md", "Testing.")}, []string{"ARCHITECTURE.md", "docs/TESTING.md"}},
		{"same-family-fallback", []crawler.SourceFile{contributionFile("ARCHITECTURE.md", "Root architecture."), contributionFile("docs/ARCHITECTURE.md", "Other architecture.")}, []string{"ARCHITECTURE.md", "docs/ARCHITECTURE.md"}},
		{"refused-first", []crawler.SourceFile{contributionFile("ARCHITECTURE.md", "Safe paragraph.\n\n"+refusalMarker()), contributionFile("CONTRIBUTING.md", "Contribution."), contributionFile("SETUP.md", "Setup.")}, []string{"CONTRIBUTING.md", "SETUP.md"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := contributionInput(tc.files...)
			p := Build(in)
			section := contributionOutput(t, p)
			var got []string
			for _, c := range section.Claims {
				got = append(got, c.Source.Ref)
				if err := ValidateClaim(in, c); err != nil {
					t.Fatal(err)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("document choice %v want %v", got, tc.want)
			}
			slices.Reverse(tc.files)
			if other := contributionOutput(t, Build(contributionInput(tc.files...))); !reflect.DeepEqual(section, other) {
				t.Fatal("input order changed evidence")
			}
		})
	}
	for _, name := range []string{"ARCHITECTURE.md", "SETUP.md", "TESTING.md"} {
		for _, text := range []string{"Safe paragraph.\n\nLater " + refusalMarker(), "```\n" + refusalMarker() + "\n```", strings.Repeat("prose ", 100) + refusalMarker()} {
			in := contributionInput(contributionFile(name, text))
			p := Build(in)
			assertRefusedFileClaims(t, in, p, name)
			if section := contributionOutput(t, p); len(section.Claims) != 0 || section.Body != contributionUnavailable {
				t.Fatal("refused presence claim")
			}
		}
	}
}

func TestStandaloneDocumentsSourceAndParagraphBoundaries(t *testing.T) {
	for _, name := range []string{"ARCHITECTURE.md", "SETUP.md", "TESTING.md"} {
		for _, mode := range []string{"empty", "header", "code", "long", "utf8", "partial", "inconsistent", "complete", "duplicate", "unavailable", "traversal", "absolute", "unresolved", "identity", "incomplete", "listed", "cancelled"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				f := contributionFile(name, "An author paragraph.")
				switch mode {
				case "empty":
					f = contributionFile(name, "")
				case "header":
					f = contributionFile(name, "# Header\n")
				case "code":
					f = contributionFile(name, "```sh\ncommand\n```\n")
				case "long":
					f = contributionFile(name, strings.Repeat("x", 513))
				case "utf8":
					f = contributionFile(name, "bad\xff")
				case "partial":
					f.Truncated = true
					f.Size += 10
				case "inconsistent":
					f.Size += 10
				}
				in := contributionInput(f)
				switch mode {
				case "duplicate":
					in.Inspection.Files = append(in.Inspection.Files, f)
				case "unavailable":
					in.Inspection.Unavailable = append(in.Inspection.Unavailable, crawler.Unavailable{Path: name, Reason: "not read"})
				case "traversal":
					in.Inspection.Files[len(in.Inspection.Files)-1].Path = "a/../" + name
				case "absolute":
					in.Inspection.Files[len(in.Inspection.Files)-1].Path = "/" + name
				case "unresolved":
					in.Inspection.Revision.Ref = "main"
				case "identity":
					in.Coverage.IdentityUnverified = true
				case "incomplete":
					in.Coverage.AnalysisIncomplete = true
				case "listed":
					in.Inspection.Files = in.Inspection.Files[:len(in.Inspection.Files)-1]
				}
				ctx := context.Background()
				if mode == "cancelled" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					cancel()
				}
				section := contributionOutput(t, BuildContext(ctx, in))
				valid := slices.Contains([]string{"empty", "header", "code", "long", "utf8", "partial", "inconsistent", "complete"}, mode)
				if (len(section.Claims) == 1) != valid {
					t.Fatalf("unexpected availability %+v", section)
				}
				if !valid {
					if section.Body != contributionUnavailable {
						t.Fatal("unscoped unavailable")
					}
					return
				}
				c := section.Claims[0]
				if (c.Excerpt != "") != (mode == "complete") {
					t.Fatal("invented paragraph", c.Excerpt)
				}
				if mode == "partial" && !strings.Contains(c.Limit, "partial read") {
					t.Fatal("missing partial qualification")
				}
				if err := ValidateClaim(in, c); err != nil {
					t.Fatal(err)
				}
				c.Label = "Verified setup"
				if ValidateClaim(in, c) == nil {
					t.Fatal("accepted modified label")
				}
			})
		}
	}
}

func TestStandaloneDocumentsSharedClaimBudgetAndSetup(t *testing.T) {
	before := Build(inputForTest())
	in := contributionInput(contributionFile("ARCHITECTURE.md", strings.Repeat("é", 256)), contributionFile("SETUP.md", strings.Repeat("x", 512)), contributionFile("TESTING.md", "Tests."))
	for n := 0; n < 30; n++ {
		f := contributionFile(fmt.Sprintf("packages/p%02d/package.json", n), `{"bin":"cli.js"}`)
		in.Inspection.Files = append(in.Inspection.Files, f)
		in.Inspection.Paths = append(in.Inspection.Paths, f.Path)
	}
	p := Build(in)
	section := contributionOutput(t, p)
	if len(claimsIn(p)) != 24 || len(section.Claims) != 2 {
		t.Fatal("shared/document cap changed")
	}
	for _, c := range section.Claims {
		if len(c.Excerpt) != 512 {
			t.Fatal("byte cap changed")
		}
	}
	base := Build(contributionInput(contributionFile("SETUP.md", "Unverified setup prose.")))
	for _, s := range before.Sections {
		if s.Kind == apimodel.SectionSetup {
			for _, other := range base.Sections {
				if other.Kind == apimodel.SectionSetup && !reflect.DeepEqual(s, other) {
					t.Fatal("standalone prose replaced declared setup")
				}
			}
		}
	}
	if s := contributionSection(nil); s.Body != contributionUnavailable || len(s.Claims) != 0 {
		t.Fatal("availability from candidates instead of survivors")
	}
}
