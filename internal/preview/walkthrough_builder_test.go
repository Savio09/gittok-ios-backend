package preview

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestBuildCodeWalkthroughAllKinds(t *testing.T) {
	commit := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cases := []struct {
		name            string
		kind            apimodel.RepoKind
		wantSurfaceKind string
	}{
		{"cli", apimodel.KindCLI, "terminal"},
		{"backend", apimodel.KindBackend, "request"},
		{"frontend", apimodel.KindFrontend, "browser"},
		{"mobile", apimodel.KindMobile, "browser"},
		{"library", apimodel.KindLibrary, "comparison"},
		{"other", apimodel.KindOther, "comparison"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &apimodel.RepoPreview{
				ID:          "acme/" + tc.name,
				GitHubID:    12345,
				Owner:       "acme",
				Name:        tc.name + "-tool",
				Slug:        "acme/" + tc.name + "-tool",
				Kind:        tc.kind,
				Language:    "Go",
				Description: "Fast developer utility for " + tc.name + " workflows",
				GitHubURL:   "https://github.com/acme/" + tc.name + "-tool",
				SetupSummary: &apimodel.SetupSummary{
					Runtime:   "Go 1.23",
					Command:   "go test ./...",
					SourceRef: "go.mod",
				},
				Readiness: &apimodel.ContributionReadiness{
					Status: apimodel.ReadinessReady,
					Signals: []apimodel.ReadinessSignal{
						{Key: "tests", Label: "Tests present", State: apimodel.ReadinessPass, Basis: apimodel.ReadinessBasisSource},
					},
				},
			}
			arch := &apimodel.CodeArchitecture{
				Lens:              tc.kind,
				Summary:           "Go " + tc.name + " architecture",
				ReadmeIndependent: true,
				EvidenceMode:      apimodel.NotExecuted,
				Commit:            commit,
				Modules: []apimodel.ArchitectureModule{
					{Name: "cmd", Path: "cmd/app", Role: "CLI entrypoint", FileCount: 2, URL: "https://github.com/acme/x/blob/" + commit + "/cmd/app"},
					{Name: "core", Path: "internal/core", Role: "Core logic", FileCount: 5, URL: "https://github.com/acme/x/blob/" + commit + "/internal/core"},
				},
				EntryPoints: []apimodel.CodeSurface{
					{Kind: "command", Label: tc.name + "-tool", Path: "cmd/app/main.go", URL: "https://github.com/acme/x/blob/" + commit + "/cmd/app/main.go"},
				},
				Highlights: []apimodel.CodeSurface{
					{Kind: "route", Label: "GET /v1/health", Detail: "health handler", Path: "internal/core/server.go"},
				},
			}
			in := &Input{
				Repo: githubclient.Repo{Owner: p.Owner, Name: p.Name, Language: "Go"},
				Inspection: crawler.Inspection{
					Revision: crawler.Revision{Resolved: true, Ref: commit},
					Files: []crawler.SourceFile{
						{Path: "README.md", Content: "# Should NEVER be read by walkthrough builder"},
						{Path: "cmd/app/main.go", Content: "package main\n\nfunc main() {\n\tprintln(\"hello\")\n}\n"},
					},
				},
			}

			nw := BuildCodeWalkthrough(p, arch, in)
			if nw == nil {
				t.Fatalf("expected non-nil NarratedWalkthrough")
			}
			if nw.Tier != "code_derived" || nw.EvidenceMode != apimodel.NotExecuted {
				t.Fatalf("unexpected tier/mode: %+v", nw)
			}
			if len(nw.Sections) < 4 || len(nw.Sections) > 5 {
				t.Fatalf("expected 4-5 beats, got %d", len(nw.Sections))
			}

			// Verify Beat 2 uses the repo-type-adaptive visual kind.
			if got := nw.Sections[1].Claims[0].Visual.Kind; got != tc.wantSurfaceKind {
				t.Fatalf("beat 2 visual kind = %q, want %q", got, tc.wantSurfaceKind)
			}
			// Verify Beat 4 uses verbatim source from cmd/app/main.go (never README.md).
			if got := nw.Sections[3].Claims[0].Visual.Kind; got != "source" {
				t.Fatalf("beat 4 visual kind = %q, want source", got)
			}
			if got := nw.Sections[3].Claims[0].Source.Ref; got != "cmd/app/main.go" {
				t.Fatalf("beat 4 source ref = %q, want cmd/app/main.go", got)
			}

			seenBeats := map[string]bool{}
			seenClaims := map[string]bool{}
			for _, sec := range nw.Sections {
				if sec.EvidenceMode != apimodel.NotExecuted {
					t.Fatalf("section %s evidence_mode = %q", sec.ID, sec.EvidenceMode)
				}
				if sec.Storyboard == nil || sec.Storyboard.Version != 1 || len(sec.Storyboard.Beats) != 1 || len(sec.Claims) != 1 {
					t.Fatalf("invalid storyboard structure in section %s", sec.ID)
				}
				beat := sec.Storyboard.Beats[0]
				claim := sec.Claims[0]
				if seenBeats[beat.ID] || seenClaims[claim.ID] || beat.ClaimID != claim.ID {
					t.Fatalf("duplicate or mismatched beat/claim IDs in %s", sec.ID)
				}
				seenBeats[beat.ID] = true
				seenClaims[claim.ID] = true
				if !ValidateStoryVisual(claim.Visual, claim) {
					t.Fatalf("ValidateStoryVisual failed for section %s: visual=%+v supports=%q", sec.ID, claim.Visual, claim.Supports)
				}
				if strings.ContainsAny(claim.Supports, "/`") {
					t.Fatalf("speech hygiene violation in %s: %q", sec.ID, claim.Supports)
				}
			}

			// Verify README-independence: stripping README.md yields identical walkthrough.
			inNoReadme := *in
			inNoReadme.Inspection.Files = []crawler.SourceFile{in.Inspection.Files[1]}
			nwNoReadme := BuildCodeWalkthrough(p, arch, &inNoReadme)
			if !reflect.DeepEqual(nw, nwNoReadme) {
				t.Fatalf("walkthrough changed when README.md was removed")
			}
		})
	}
}
