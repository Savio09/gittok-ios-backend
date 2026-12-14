package apimodel

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSourceContextWireKeepsNarrativeAndObservationTimeSeparate(t *testing.T) {
	observed := time.Date(2024, 1, 2, 3, 4, 5, 123000000, time.UTC)
	captured := observed.Add(time.Second)
	for _, scope := range []SourceContextScope{SourceScopeSelected, SourceScopeStory, SourceScopeMetadata} {
		t.Run(string(scope), func(t *testing.T) {
			p := RepoPreview{ID: "o/r", GitHubID: 12, Owner: "o", Name: "r", Slug: "o/r", Presentation: "walkthrough", Kind: KindFrontend, EvidenceMode: NotExecuted,
				Sections:      []Section{{ID: "scene-1", Kind: SectionIdea, Title: "Accepted", Storyboard: &Storyboard{Version: 1, Beats: []StoryboardBeat{{ID: "beat-1", ClaimID: "purpose"}}}}},
				SourceContext: &SourceContext{Scope: scope, Commit: strings.Repeat("a", 40), Sections: []Section{{Kind: SectionSetup, Title: "Setup", EvidenceMode: NotExecuted}, {Kind: SectionDecision, Title: "Coverage notes", Body: "Some files could not be read in full.", EvidenceMode: NotExecuted}}},
			}
			if scope != SourceScopeMetadata {
				p.SourceContext.CapturedAt, p.SourceContext.MetadataObservedAt = &captured, &observed
			}
			raw, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			if scope == SourceScopeMetadata {
				if strings.Contains(string(raw), "captured_at") || strings.Contains(string(raw), "metadata_observed_at") {
					t.Fatal("absent observations serialized as recorded")
				}
			} else if !strings.Contains(string(raw), `"metadata_observed_at":"2024-01-02T03:04:05.123Z"`) {
				t.Fatal("observation timestamp wire format changed")
			}
			var restored RepoPreview
			if err := json.Unmarshal(raw, &restored); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(restored, p) {
				t.Fatal("context or independent narrative changed in round trip")
			}
		})
	}
}

func TestLegacyPreviewOmitsSourceContext(t *testing.T) {
	p := RepoPreview{ID: "o/r", Sections: []Section{{Kind: SectionIdea, Title: "Source report"}}}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "source_context") {
		t.Fatal("legacy source report gained context")
	}
	var restored RepoPreview
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.SourceContext != nil || !reflect.DeepEqual(restored.Sections, p.Sections) {
		t.Fatal("legacy sections changed")
	}
}
