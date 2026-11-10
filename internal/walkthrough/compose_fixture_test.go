package walkthrough

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

// These synthetic wire fixtures use actual public acquisition and composition.
// Only test clocks are normalized and resealed so CI can reproduce their bytes.
// They are not human-test evidence or captures of a real public repository.
func fixedComposeSource(t *testing.T, source analysis.SourceSnapshot, captured time.Time) analysis.SourceSnapshot {
	t.Helper()
	raw, err := source.Encode()
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Payload json.RawMessage `json:"payload"`
		SHA256  string          `json:"sha256"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	input, err := source.PreviewInput()
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []struct {
		key           string
		before, after time.Time
	}{
		{"captured_at", input.CapturedAt, captured}, {"metadata_observed_at", input.MetadataObservedAt, captured.Add(-time.Second)},
	} {
		before, _ := json.Marshal(change.before)
		after, _ := json.Marshal(change.after)
		needle := append([]byte(`"`+change.key+`":`), before...)
		replacement := append([]byte(`"`+change.key+`":`), after...)
		if bytes.Count(envelope.Payload, needle) != 1 {
			t.Fatal("fixture clock field is not unique")
		}
		envelope.Payload = bytes.Replace(envelope.Payload, needle, replacement, 1)
	}
	envelope.SHA256 = sha256Digest(envelope.Payload)
	raw, err = json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	normalized, err := analysis.DecodeSourceSnapshot(raw, source.Identity(), source.PolicySHA256())
	if err != nil {
		t.Fatal(err)
	}
	return normalized
}

func TestComposedWireFixtures(t *testing.T) {
	original, source, _, _ := composeFixture(t, 1)
	captured := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	source = fixedComposeSource(t, source, captured)
	inputs := copyAcceptanceInputs(original.capsule.inputs.Bundle, original.capsule.inputs.Draft, original.capsule.inputs.Review)
	b := inputs.Bundle
	b.CapturedAt = captured
	b.provenance.MetadataObservedAt = captured.Add(-time.Second)
	b.provenance.CapturedAt = captured.Add(time.Second)
	b.provenance.BundleSHA256 = acquiredBundleDigest(b)
	draft, review := inputs.Draft, inputs.Review
	handoff := draft.Statements[0]
	handoff.ID, handoff.Kind, handoff.Text = "handoff", "handoff", "Fixture handoff"
	draft.Statements = append(draft.Statements, handoff)
	review.Decisions = append(review.Decisions, Decision{StatementID: "handoff", Accepted: true, Reason: "Synthetic wire fixture."})
	for i := range draft.Statements {
		s := &draft.Statements[i]
		s.Visual = &apimodel.StoryVisual{Kind: "concept", Title: s.Text, Lines: []string{s.Text}, Cue: "Fixture"}
	}
	draft.Scenes = []Scene{
		{ID: "purpose", Role: "purpose", StatementIDs: []string{"purpose"}},
		{ID: "workflow", Role: "workflow", StatementIDs: []string{"action", "mechanism", "result"}},
		{ID: "handoff", Role: "handoff", StatementIDs: []string{"handoff"}},
	}
	accepted, err := Accept(b, draft, review)
	if err != nil {
		t.Fatal(err)
	}
	accepted.capsule.acceptedAt = captured.Add(2 * time.Second)
	if err := validateSourceProvenance(b.provenance, b, accepted.capsule.acceptedAt, false); err != nil {
		t.Fatal(err)
	}
	wrong, _ := acquireComposeSource(t, composeRepository(), strings.Repeat("b", 40))
	wrong = fixedComposeSource(t, wrong, captured)
	withoutProvenance := b
	withoutProvenance.provenance = nil
	metadata, err := Accept(withoutProvenance, draft, review)
	if err != nil {
		t.Fatal(err)
	}
	metadata.capsule.acceptedAt = accepted.capsule.acceptedAt
	input, err := source.PreviewInput()
	if err != nil {
		t.Fatal(err)
	}
	checkComposedWireFixture(t, "source-report", preview.Build(input))
	for _, tc := range []struct {
		name     string
		accepted Accepted
		source   *analysis.SourceSnapshot
		scope    apimodel.SourceContextScope
	}{
		{"selected", accepted, &source, apimodel.SourceScopeSelected},
		{"limited", accepted, nil, apimodel.SourceScopeStory},
		{"mismatched", accepted, &wrong, apimodel.SourceScopeStory},
		{"metadata", metadata, nil, apimodel.SourceScopeMetadata},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := composePreview(tc.accepted, tc.source)
			if got.SourceContext == nil || got.SourceContext.Scope != tc.scope || len(got.Sections) != 3 {
				t.Fatal("wrong fixture composition")
			}
			for _, section := range got.Sections {
				if section.Storyboard == nil {
					t.Fatal("wire fixture must retain complete visual playback")
				}
			}
			checkComposedWireFixture(t, "walkthrough-"+tc.name, got)
		})
	}
}

func checkComposedWireFixture(t *testing.T, name string, got apimodel.RepoPreview) {
	t.Helper()
	raw, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	path := filepath.Join("testdata", "source-context", name+".json")
	if os.Getenv("GITTOK_UPDATE_CONTEXT_FIXTURES") == "1" {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0644); err != nil {
			t.Fatal(err)
		}
	}
	expected, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, expected) {
		t.Fatalf("fixture drift: %s; review producer change before regenerating", path)
	}
}
