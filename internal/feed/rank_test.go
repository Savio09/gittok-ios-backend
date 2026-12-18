package feed

import (
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

func TestRankForUserAppliesMixTimeAndFeedback(t *testing.T) {
	items := []apimodel.RepoPreview{
		{
			Slug: "acme/heavy-go", Language: "Go", Kind: apimodel.KindBackend,
			SetupSummary: &apimodel.SetupSummary{Burden: "heavy", EvidenceMode: apimodel.NotExecuted},
		},
		{
			Slug: "acme/light-rust-cli", Language: "Rust", Kind: apimodel.KindCLI,
			Readiness:    &apimodel.ContributionReadiness{Status: apimodel.ReadinessReady},
			SetupSummary: &apimodel.SetupSummary{Burden: "low", EvidenceMode: apimodel.NotExecuted},
		},
		{
			Slug: "acme/skip-me", Language: "Rust", Kind: apimodel.KindCLI,
			Readiness: &apimodel.ContributionReadiness{Status: apimodel.ReadinessReady},
		},
	}

	// MixMostlyNew + learning Rust + under_2h + skip acme/skip-me + setup_too_heavy feedback
	profile := &apimodel.Profile{
		Known:        []string{"Go"},
		Learning:     []string{"Rust"},
		Mix:          apimodel.MixMostlyNew,
		ProjectTypes: []string{"cli"},
		Experience:   apimodel.ExpSmallPRs,
		TimePerWeek:  apimodel.TimeUnder2h,
	}
	events := []store.TriageEventRecord{
		{Slug: "acme/skip-me", Action: "skip", Reasons: []string{"setup_too_heavy"}},
	}

	ranked := RankForUser(items, profile, events)
	if len(ranked) != 2 {
		t.Fatalf("expected skipped repo suppressed (2 items), got %d", len(ranked))
	}
	if ranked[0].Slug != "acme/light-rust-cli" {
		t.Fatalf("expected light-rust-cli first, got %s", ranked[0].Slug)
	}
	if len(ranked[0].Signals) == 0 || ranked[0].Fit == nil || ranked[0].Fit.Summary == "" {
		t.Fatalf("expected truthful signals and fit summary, got signals=%+v fit=%+v", ranked[0].Signals, ranked[0].Fit)
	}

	// Flipping Mix to MixMostlyFamiliar with no setup_too_heavy skip puts Go ahead when CLI isn't preferred
	familiarProfile := &apimodel.Profile{
		Known:    []string{"Go"},
		Learning: []string{"Rust"},
		Mix:      apimodel.MixMostlyFamiliar,
	}
	familiar := RankForUser(items[:2], familiarProfile, nil)
	if familiar[0].Slug != "acme/heavy-go" {
		t.Fatalf("expected heavy-go first under MixMostlyFamiliar, got %s", familiar[0].Slug)
	}
}
