package preview

import (
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestSummarizeSetupPrefersTestOverCIAndNeverFabricates(t *testing.T) {
	if got := SummarizeSetup(nil); got != nil {
		t.Fatalf("expected nil for empty steps, got %+v", got)
	}
	steps := []apimodel.SetupStep{
		{Kind: "runtime", Text: "Python >=3.9", Source: apimodel.Source{Kind: apimodel.SourceFile, Ref: "pyproject.toml"}},
		{Kind: "ci", Text: "pytest -q", Source: apimodel.Source{Kind: apimodel.SourceFile, Ref: ".github/workflows/ci.yml"}},
		{Kind: "test", Text: "pytest", Source: apimodel.Source{Kind: apimodel.SourceFile, Ref: "CONTRIBUTING.md"}},
	}
	got := SummarizeSetup(steps)
	if got == nil {
		t.Fatal("expected non-nil summary")
	}
	if got.Runtime != "Python >=3.9" || got.Command != "pytest" || got.SourceRef != "CONTRIBUTING.md" || got.EvidenceMode != apimodel.NotExecuted || got.Burden != "moderate" {
		t.Fatalf("unexpected summary: %+v", got)
	}
}

func TestBuildReadinessStatusTransitions(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	baseRepo := githubclient.Repo{
		ID: 42, Owner: "pocketbase", Name: "pocketbase", FullName: "pocketbase/pocketbase",
		License: "MIT", HasIssues: true, OpenIssues: 38, PushedAt: now.Add(-48 * time.Hour),
		Metadata: map[string]githubclient.MetadataField{
			"open_issues_count": {Value: "38"},
			"has_issues":        {Value: "true"},
		},
	}

	// Metadata-only -> partial (never claims ready without source evidence)
	partial := BuildReadiness(baseRepo, nil, now)
	if partial.Status != apimodel.ReadinessPartial {
		t.Fatalf("metadata-only status = %q, want partial", partial.Status)
	}
	for _, s := range partial.Signals {
		if s.Basis == apimodel.ReadinessBasisSource {
			t.Fatalf("metadata-only fabricated source signal: %+v", s)
		}
	}

	// With source evidence -> ready
	analyzed := &apimodel.RepoPreview{
		Kind: apimodel.KindBackend, KindEvidenceStatus: apimodel.EvidenceInferred,
		SetupGuide: []apimodel.SetupStep{
			{Kind: "test", Text: "go test ./...", Source: apimodel.Source{Kind: apimodel.SourceFile, Ref: "README.md"}},
		},
		Sections: []apimodel.Section{
			{
				Kind: apimodel.SectionDecision, Title: "Contribution documents",
				Claims: []apimodel.Claim{{Source: apimodel.Source{Kind: apimodel.SourceFile, Ref: "CONTRIBUTING.md"}}},
			},
		},
	}
	ready := BuildReadiness(baseRepo, analyzed, now)
	if ready.Status != apimodel.ReadinessReady {
		t.Fatalf("analyzed status = %q, want ready", ready.Status)
	}

	// Stale push -> unverified
	stale := baseRepo
	stale.PushedAt = now.Add(-120 * 24 * time.Hour)
	unverified := BuildReadiness(stale, analyzed, now)
	if unverified.Status != apimodel.ReadinessUnverified {
		t.Fatalf("stale status = %q, want unverified", unverified.Status)
	}

	// HydrateCard adds open_issues metric, kind, setup_summary, readiness
	card := FromMetadata(baseRepo)
	HydrateCard(&card, baseRepo, analyzed, now)
	if card.SetupSummary == nil || card.SetupSummary.Command != "go test ./..." {
		t.Fatalf("missing setup summary after HydrateCard: %+v", card.SetupSummary)
	}
	if card.Readiness == nil || card.Readiness.Status != apimodel.ReadinessReady {
		t.Fatalf("missing readiness after HydrateCard: %+v", card.Readiness)
	}
	if metricValue(card, "open_issues") != "38" {
		t.Fatalf("missing open_issues metric: %+v", card.Metrics)
	}
}
