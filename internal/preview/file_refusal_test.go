package preview

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/corpus"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func refusalMarker() string { return "gh" + "p_" + strings.Repeat("A", 30) }
func assertRefusedFileClaims(t *testing.T, in Input, p apimodel.RepoPreview, refused string) {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), refusalMarker()) {
		t.Fatal("recognized synthetic file content serialized")
	}
	for _, c := range claimsIn(p) {
		for _, source := range allSources(c) {
			if source.Kind == apimodel.SourceFile && source.Ref == refused {
				t.Fatal("refused file still authorizes a claim")
			}
		}
		if err := ValidateClaim(in, c); err != nil {
			t.Fatal("surviving safe claim invalid", err)
		}
	}
}
func TestFileRefusalChecksWholeRetainedGuideBeforeAnyCitation(t *testing.T) {
	marker := refusalMarker()
	for _, tc := range []struct {
		name, text string
		truncated  bool
	}{
		{"quoted", "Patch with " + marker + ".\n", false},
		{"after-paragraph", "A safe first paragraph.\n\nSensitive later paragraph " + marker + ".\n", false},
		{"fence-only", "```\n" + marker + "\n```\n", false},
		{"oversized", strings.Repeat("prose ", 100) + marker + "\n", false},
		{"retained-truncated", "A safe first paragraph.\n\n" + marker + "\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !corpus.Secretish("CONTRIBUTING.md", tc.text) {
				t.Fatal("fixture misses detector")
			}
			bad := contributionFile("CONTRIBUTING.md", tc.text)
			bad.Truncated = tc.truncated
			if tc.truncated {
				bad.Size += 100
			}
			in := contributionInput(bad)
			p := Build(in)
			assertRefusedFileClaims(t, in, p, bad.Path)
			if section := contributionOutput(t, p); len(section.Claims) != 0 || section.Body != contributionUnavailable {
				t.Fatal("refused guide gained fallback presence claim")
			}
			in = contributionInput(bad, contributionFile("docs/CONTRIBUTING.md", "Keep this exact safe passage.\n"))
			p = Build(in)
			assertRefusedFileClaims(t, in, p, bad.Path)
			section := contributionOutput(t, p)
			if len(section.Claims) != 1 || section.Claims[0].Excerpt != "Keep this exact safe passage." || section.Claims[0].Source.Ref != "docs/CONTRIBUTING.md" || !strings.Contains(section.Claims[0].Source.URL, "/blob/"+testSHA+"/") {
				t.Fatal("safe independent guidance changed")
			}
		})
	}
	// Unread tails are outside the detector's retained-content observation.
	safe := contributionFile("CONTRIBUTING.md", "Safe complete paragraph.\n\n")
	safe.Truncated = true
	safe.Size += len(marker)
	if section := contributionOutput(t, Build(contributionInput(safe))); len(section.Claims) != 1 || section.Claims[0].Excerpt != "Safe complete paragraph." {
		t.Fatal("unread bytes treated as observed")
	}
}
func TestFileRefusalDropsWholeManifestAndAggregateProof(t *testing.T) {
	for _, text := range []string{
		`{"name":"x","scripts":{"build":"echo ` + refusalMarker() + `"}}`,
		`{"name":"x","dependencies":{"react":"` + refusalMarker() + `"}}`,
		`{"name":"x","dependencies":{"react":"19"},"note":"` + refusalMarker() + `"}`,
	} {
		in := synthetic([]string{"package.json", "README.md"}, map[string]string{"package.json": text, "README.md": "# Project\n\nIndependent safe prose.\n"})
		p := Build(in)
		assertRefusedFileClaims(t, in, p, "package.json")
		found := false
		for _, c := range claimsIn(p) {
			found = found || c.Source.Ref == "README.md" && c.Excerpt == "Independent safe prose."
		}
		if !found {
			t.Fatal("safe independent declaration lost")
		}
	}
}

func TestFileRefusalWithholdsRefusedAdditionalAndScopeProof(t *testing.T) {
	for _, scope := range []bool{false, true} {
		in := excludedRoleInput()
		refused := "apps/sidecar/package.json"
		if scope {
			in = synthetic([]string{"go.mod", "lib.go"}, map[string]string{"go.mod": "module example.com/lib\n", "lib.go": "package lib\nfunc F() {}\n"})
			refused = "lib.go"
		}
		prior, ok := kindProof(Build(in))
		if !ok {
			t.Fatal("fixture needs complete prior proof")
		}
		for i := range in.Inspection.Files {
			f := &in.Inspection.Files[i]
			if f.Path == refused {
				if scope {
					f.Content += "// " + refusalMarker() + "\n"
				} else {
					f.Content = strings.TrimSuffix(f.Content, "}") + `,"note":"` + refusalMarker() + `"}`
				}
				f.Size = len(f.Content)
			}
		}
		p := Build(in)
		assertRefusedFileClaims(t, in, p, refused)
		if p.Kind != apimodel.KindOther || p.KindEvidenceStatus != apimodel.EvidenceUnknown {
			t.Fatal("refused additional/scope premise retained aggregate kind")
		}
		if _, ok = kindProof(p); ok || ValidateClaim(in, prior) == nil {
			t.Fatal("old aggregate proof remains valid")
		}
	}
}
func TestFileRefusalRejectsAmbiguousReadsAndHistoricalGuideClaims(t *testing.T) {
	safe := contributionFile("CONTRIBUTING.md", "A safe guide.\n")
	for _, presence := range []bool{false, true} {
		base := safe
		if presence {
			base = contributionFile(safe.Path, "# Guide\n")
		}
		old := contributionOutput(t, Build(contributionInput(base))).Claims[0]
		base.Content += "\n" + refusalMarker() + "\n"
		base.Size = len(base.Content)
		if ValidateClaim(contributionInput(base), old) == nil {
			t.Fatal("old sensitive/presence claim accepted")
		}
	}
}

func TestFileRefusalRejectsAmbiguousReads(t *testing.T) {
	safe := contributionFile("CONTRIBUTING.md", "A safe guide.\n")
	for _, mode := range []string{"safe-first", "unsafe-first", "safe-duplicates", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			in := contributionInput(safe, contributionFile("docs/CONTRIBUTING.md", "Independent guidance.\n"))
			duplicate := safe
			duplicate.Content = refusalMarker()
			duplicate.Size = len(duplicate.Content)
			switch mode {
			case "safe-first":
				in.Inspection.Files = append(in.Inspection.Files, duplicate)
			case "unsafe-first":
				in.Inspection.Files = append([]crawler.SourceFile{duplicate}, in.Inspection.Files...)
			case "safe-duplicates":
				in.Inspection.Files = append(in.Inspection.Files, safe)
			case "unavailable":
				in.Inspection.Unavailable = append(in.Inspection.Unavailable, crawler.Unavailable{Path: safe.Path})
			}
			if source, quote, err := fileSource(in, crawler.Witness{Path: safe.Path}); err == nil || source != (apimodel.Source{}) || quote != "" {
				t.Fatal("ambiguous read authorized whole-file claim")
			}
			p := Build(in)
			assertRefusedFileClaims(t, in, p, safe.Path)
			if section := contributionOutput(t, p); len(section.Claims) != 1 || section.Claims[0].Source.Ref != "docs/CONTRIBUTING.md" {
				t.Fatal("unrelated guide lost")
			}
		})
	}
}
func TestFileRefusalPreservesExistingPathDetectorAndMetadataScope(t *testing.T) {
	for _, path := range []string{".env", ".env.example", ".env.sample", ".env.template", "safe.txt"} {
		for _, content := range []string{"safe content", refusalMarker()} {
			in := contributionInput(contributionFile(path, content))
			source, quote, err := fileSource(in, crawler.Witness{Path: path})
			if corpus.Secretish(path, content) {
				if err == nil || source != (apimodel.Source{}) || quote != "" || strings.Contains(err.Error(), content) || strings.Contains(err.Error(), path) {
					t.Fatal("path/content refusal changed or exposed diagnostics")
				}
			} else if err != nil || source.Ref != path {
				t.Fatal("existing safe/example path rejected")
			}
		}
	}
	in := inputForTest()
	in.Repo.Description = refusalMarker()
	in.Repo.Metadata["description"] = githubclient.MetadataField{Value: refusalMarker()}
	if Build(in).Description != refusalMarker() {
		t.Fatal("file refusal widened to provider metadata")
	}
}

func TestFileRefusalActualDuplicateInspectionCannotAuthorizeDerivedFields(t *testing.T) {
	safe := githubclient.FileContent{Path: "package.json", Content: `{"dependencies":{"react":"19"}}`}
	unsafe := githubclient.FileContent{Path: safe.Path, Content: `{"dependencies":{"react":"` + refusalMarker() + `"}}`}
	readme := githubclient.FileContent{Path: "README.md", Content: "# Project\n\nIndependent prose.\n"}
	for _, mode := range []string{"safe-first", "unsafe-first", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			fetched := githubclient.FetchedContents{Files: []githubclient.FileContent{safe, unsafe, readme}}
			if mode == "unsafe-first" {
				fetched.Files[0], fetched.Files[1] = fetched.Files[1], fetched.Files[0]
			}
			if mode == "unavailable" {
				fetched.Files = []githubclient.FileContent{safe, readme}
				fetched.Skipped = []githubclient.SkippedFile{{Path: safe.Path, Reason: "404"}}
			}
			for i := range fetched.Files {
				fetched.Files[i].Size = len(fetched.Files[i].Content)
			}
			in := inputForTest()
			in.Inspection = crawler.NewInspection("", crawler.Revision{Ref: testSHA, Resolved: true}, githubclient.FileTree{Entries: []githubclient.TreeEntry{{Path: safe.Path, Type: "blob"}, {Path: readme.Path, Type: "blob"}}}, fetched)
			p := Build(in)
			assertRefusedFileClaims(t, in, p, safe.Path)
			found := false
			for _, claim := range claimsIn(p) {
				found = found || claim.Source.Ref == readme.Path && claim.Excerpt == "Independent prose."
			}
			if !found {
				t.Fatal("ambiguous path suppressed independent fact")
			}
		})
	}
	in := synthetic([]string{safe.Path, readme.Path}, map[string]string{safe.Path: safe.Content, readme.Path: readme.Content})
	prior := claimsIn(Build(in))
	count := 0
	for i := range in.Inspection.Files {
		file := &in.Inspection.Files[i]
		if file.Path == safe.Path {
			file.Content = strings.TrimSuffix(file.Content, "}") + `,"note":"` + refusalMarker() + `"}`
			file.Size = len(file.Content)
		}
	}
	for _, claim := range prior {
		if claim.Source.Ref == safe.Path {
			count++
			if ValidateClaim(in, claim) == nil {
				t.Fatal("historical derived file claim accepted after content refusal")
			}
		}
	}
	if count == 0 {
		t.Fatal("fixture lacks prior derived claims")
	}
}
