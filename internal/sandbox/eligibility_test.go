package sandbox

import (
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

func TestEvaluateEligibility(t *testing.T) {
	cases := []struct {
		name       string
		preview    *apimodel.RepoPreview
		paths      []string
		wantElig   string
		wantRecipe string
	}{
		{
			name:       "python library",
			preview:    &apimodel.RepoPreview{Kind: apimodel.KindLibrary, Language: "Python"},
			paths:      []string{"pyproject.toml", "colorama/__init__.py"},
			wantElig:   "eligible_library",
			wantRecipe: "python-import-probe-v1",
		},
		{
			name:       "node cli",
			preview:    &apimodel.RepoPreview{Kind: apimodel.KindCLI, Language: "JavaScript"},
			paths:      []string{"package.json", "cli.js"},
			wantElig:   "eligible_cli",
			wantRecipe: "node-cli-probe-v1",
		},
		{
			name:       "go cli",
			preview:    &apimodel.RepoPreview{Kind: apimodel.KindCLI, Language: "Go"},
			paths:      []string{"go.mod", "cmd/app/main.go"},
			wantElig:   "eligible_cli",
			wantRecipe: "go-inspect-probe-v1",
		},
		{
			name:       "mobile disqualified",
			preview:    &apimodel.RepoPreview{Kind: apimodel.KindMobile, Language: "Swift"},
			paths:      []string{"App.xcodeproj/project.pbxproj"},
			wantElig:   "static_only",
			wantRecipe: "",
		},
		{
			name:       "external secrets/compose disqualified",
			preview:    &apimodel.RepoPreview{Kind: apimodel.KindBackend, Language: "Python"},
			paths:      []string{"pyproject.toml", "docker-compose.yml"},
			wantElig:   "static_only",
			wantRecipe: "",
		},
		{
			name:       "static web eligible",
			preview:    &apimodel.RepoPreview{Kind: apimodel.KindFrontend, Language: "HTML"},
			paths:      []string{"index.html", "app.js"},
			wantElig:   "eligible_web",
			wantRecipe: "static-web-v1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := EvaluateEligibility(tc.preview, nil, tc.paths)
			if got.Eligibility != tc.wantElig || got.Recipe != tc.wantRecipe {
				t.Fatalf("got (%q, %q), want (%q, %q) (reason=%q)", got.Eligibility, got.Recipe, tc.wantElig, tc.wantRecipe, got.Reason)
			}
			if got.Status != "not_executed" || got.EvidenceMode != apimodel.NotExecuted {
				t.Fatalf("initial status must be not_executed: %+v", got)
			}
			if got.Reason == "" {
				t.Fatalf("expected non-empty reason")
			}
		})
	}
}
