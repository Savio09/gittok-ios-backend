package walkthrough

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

func readySizeFixture(t *testing.T) Job {
	t.Helper()
	b, d, r := artifactInputsFixture()
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := composePreview(a, nil)
	return Job{ID: strings.Repeat("a", 32), State: "ready", Preview: &p}
}

func actualReadyBytes(t *testing.T, j Job) ([]byte, int) {
	t.Helper()
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(j); err != nil {
		t.Fatal(err)
	}
	sections, err := json.Marshal(j.Preview.Sections)
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), len(sections)
}

func TestReadyJobMeasuresCompleteEncodingAndOptionalFields(t *testing.T) {
	for _, withContext := range []bool{false, true} {
		j := readySizeFixture(t)
		j.Preview.Description = "<>&雪\n\"quoted\""
		j.Preview.Language, j.Preview.License = "TypeScript", "MIT"
		if !withContext {
			j.Preview.SourceContext = nil
		} else {
			stamp := time.Date(2030, 2, 3, 4, 5, 6, 123456789, time.FixedZone("offset", -7*3600))
			j.Preview.SourceContext.CapturedAt = &stamp
			j.Preview.SourceContext.MetadataObservedAt = &stamp
		}
		size, err := measureReadyJob(j)
		if err != nil {
			t.Fatal(err)
		}
		raw, sections := actualReadyBytes(t, j)
		if size.ResponseBytes != len(raw) || size.SectionsBytes != sections || size.RemainderBytes != len(raw)-sections {
			t.Fatalf("measurement %+v, actual %d/%d", size, len(raw), sections)
		}
		encoded, err := encodeReadyJob(j)
		if err != nil || !bytes.Equal(encoded, raw) {
			t.Fatalf("publication encoder differs: %v", err)
		}
	}
}

func TestReadyJobExactWholeResponseBoundary(t *testing.T) {
	j := readySizeFixture(t)
	// This is a size witness, not an Accepted: the checker grants no semantic authority.
	j.Preview.Sections = []apimodel.Section{{Kind: apimodel.SectionHow, Title: "Limit", Body: "a"}}
	raw, _ := json.Marshal(j.Preview.Sections)
	j.Preview.Sections[0].Body += strings.Repeat("a", maxRenderedSectionsBytes-len(raw))
	j.Preview.Description = "a"
	whole, sections := actualReadyBytes(t, j)
	j.Preview.Description += strings.Repeat("a", maxPublicRemainderBytes-(len(whole)-sections))
	whole, sections = actualReadyBytes(t, j)
	if len(whole) != maxPublicResponseBytes || sections != maxRenderedSectionsBytes {
		t.Fatal("fixture missed boundary")
	}
	size, err := measureReadyJob(j)
	if err != nil || size.ResponseBytes != maxPublicResponseBytes {
		t.Fatalf("exact limit: %+v %v", size, err)
	}
	encoded, err := encodeReadyJob(j)
	if err != nil || !bytes.Equal(encoded, whole) {
		t.Fatalf("exact-limit encoding: %v", err)
	}
	j.Preview.Description += "a"
	if _, err := measureReadyJob(j); err == nil {
		t.Fatal("description + newline exceeded total but was accepted")
	}
	if raw, err := encodeReadyJob(j); err == nil || len(raw) != 0 {
		t.Fatal("oversized response returned publication bytes")
	}
}

func TestReadyJobEnforcesPartitionsAndEnvelope(t *testing.T) {
	for name, change := range map[string]func(*Job){
		"missing preview":     func(j *Job) { j.Preview = nil },
		"missing sections":    func(j *Job) { j.Preview.Sections = nil },
		"empty sections":      func(j *Job) { j.Preview.Sections = []apimodel.Section{} },
		"wrong state":         func(j *Job) { j.State = "writing" },
		"wrong poll":          func(j *Job) { j.PollAfterMS = 1 },
		"stage":               func(j *Job) { j.Stage = "reviewing" },
		"message":             func(j *Job) { j.Message = "extra" },
		"long ID":             func(j *Job) { j.ID += "a" },
		"escaped ID":          func(j *Job) { j.ID = strings.Repeat("<", 32) },
		"sections partition":  func(j *Job) { j.Preview.Sections[0].Body = strings.Repeat("a", maxRenderedSectionsBytes) },
		"remainder partition": func(j *Job) { j.Preview.Description = strings.Repeat("a", maxPublicRemainderBytes) },
		"context partition": func(j *Job) {
			j.Preview.SourceContext.Sections[0].Body = strings.Repeat("<", maxPublicRemainderBytes/6+1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			j := readySizeFixture(t)
			change(&j)
			if _, err := measureReadyJob(j); err == nil {
				t.Fatal("invalid/oversized job accepted")
			}
			if raw, err := encodeReadyJob(j); err == nil || len(raw) != 0 {
				t.Fatal("invalid job emitted bytes")
			}
		})
	}
	j := readySizeFixture(t)
	j.Preview.Description = "a"
	raw, sections := actualReadyBytes(t, j)
	j.Preview.Description += strings.Repeat("a", maxPublicRemainderBytes-(len(raw)-sections))
	if _, err := measureReadyJob(j); err != nil {
		t.Fatal("exact remainder rejected", err)
	}
	j.Preview.Description += "a"
	if _, err := measureReadyJob(j); !errors.Is(err, errPublicRemainderSize) {
		t.Fatalf("remainder +1: %v", err)
	}
}

func TestPreviewFrameUnverifiedProjectionMatchesVerifiedAcceptance(t *testing.T) {
	g := composeRepository()
	inv, err := BeginInvestigation(context.Background(), g, g.repo.Owner, g.repo.Name, analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer inv.Close()
	if err := inv.Seed(); err != nil {
		t.Fatal(err)
	}
	b := inv.Snapshot()
	if b.provenance.Verified || b.Complete {
		t.Fatal("fixture already verified")
	}
	before, _ := json.Marshal(b.provenance)
	frame, state, err := projectPreviewFrame(b, nil, b.provenance.CapturedAt)
	if err != nil || state != compositionLimitedStorySource || frame.SourceContext.Scope != apimodel.SourceScopeStory {
		t.Fatalf("unverified projection downgraded: %s %v", state, err)
	}
	if len(frame.Sections) != 0 || frame.Description != "" {
		t.Fatal("frame invented narrative")
	}
	after, _ := json.Marshal(b.provenance)
	if !bytes.Equal(before, after) || b.provenance.Verified {
		t.Fatal("projection minted verification")
	}
	// An otherwise valid positive review cannot make unverified provenance eligible.
	unverified := acceptComposeBundle(t, b, 2)
	if _, err := sourceFromAccepted(unverified); err == nil {
		t.Fatal("final adapter lost verified requirement")
	}
	if err := inv.Verify(); err != nil {
		t.Fatal(err)
	}
	accepted := acceptComposeBundle(t, inv.Snapshot(), 2)
	expected, state := composePreview(accepted, nil)
	projected := attachNarrative(frame, accepted.Sections())
	if state != compositionLimitedStorySource || !reflect.DeepEqual(expected, projected) {
		t.Fatal("Verify changed intended rendered frame")
	}
	j := Job{ID: strings.Repeat("b", 32), State: "ready", Preview: &projected}
	if _, err := measureReadyJob(j); err != nil {
		t.Fatal(err)
	}
}

func TestPreviewFrameSelectedMetadataAndLegacyParity(t *testing.T) {
	accepted, source, _, g := composeFixture(t, 3)
	for _, selected := range []*analysis.SourceSnapshot{&source, nil} {
		expected, state := composePreview(accepted, selected)
		frame, got, err := projectPreviewFrame(accepted.capsule.inputs.Bundle, selected, accepted.capsule.acceptedAt)
		if err != nil || got != state || !reflect.DeepEqual(attachNarrative(frame, accepted.Sections()), expected) {
			t.Fatalf("projection differs: %s/%s %v", state, got, err)
		}
	}
	b, d, r := artifactInputsFixture()
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	frame, state, err := projectPreviewFrame(b, nil, a.capsule.acceptedAt)
	expected, _ := composePreview(a, nil)
	if err != nil || state != compositionMetadataOnly || !reflect.DeepEqual(attachNarrative(frame, a.Sections()), expected) {
		t.Fatal("explicit absent acquisition metadata frame differs", err)
	}
	// Legacy storyPreview uses the same description rule and must fit too.
	legacy := storyPreview(g.repo, accepted, accepted.capsule.inputs.Bundle.CapturedAt)
	legacyFrame := preview.Build(preview.Input{Repo: g.repo, CapturedAt: accepted.capsule.inputs.Bundle.CapturedAt})
	if !reflect.DeepEqual(attachNarrative(legacyFrame, accepted.Sections()), legacy) {
		t.Fatal("legacy narrative/description projection differs")
	}
	if _, err := measureReadyJob(Job{ID: strings.Repeat("c", 32), State: "ready", Preview: &legacy}); err != nil {
		t.Fatal(err)
	}
}

func TestPreviewFrameInvalidContextNeverFallsBackToShrink(t *testing.T) {
	accepted, source, _, _ := composeFixture(t, 1)
	for name, change := range map[string]func(*Bundle, *analysis.SourceSnapshot, *time.Time){
		"seal":     func(b *Bundle, _ *analysis.SourceSnapshot, _ *time.Time) { b.Files[0].Content += "changed" },
		"unlisted": func(b *Bundle, _ *analysis.SourceSnapshot, _ *time.Time) { b.provenance.Listed = false },
		"future": func(_ *Bundle, _ *analysis.SourceSnapshot, at *time.Time) {
			*at = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
		},
		"zero snapshot": func(_ *Bundle, s *analysis.SourceSnapshot, _ *time.Time) { *s = analysis.SourceSnapshot{} },
		"identity":      func(b *Bundle, _ *analysis.SourceSnapshot, _ *time.Time) { b.Identity.RepoID++ },
	} {
		t.Run(name, func(t *testing.T) {
			b := copyAcceptanceInputs(accepted.capsule.inputs.Bundle, accepted.capsule.inputs.Draft, accepted.capsule.inputs.Review).Bundle
			selected, at := source, accepted.capsule.acceptedAt
			change(&b, &selected, &at)
			p, _, err := projectPreviewFrame(b, &selected, at)
			if err == nil || !reflect.DeepEqual(p, apimodel.RepoPreview{}) {
				t.Fatal("invalid context downgraded or emitted a frame")
			}
		})
	}
	b := copyAcceptanceInputs(accepted.capsule.inputs.Bundle, accepted.capsule.inputs.Draft, accepted.capsule.inputs.Review).Bundle
	b.Files[0].Content += "changed"
	if _, _, err := projectPreviewFrame(b, nil, accepted.capsule.acceptedAt); err == nil {
		t.Fatal("invalid story provenance downgraded to metadata")
	}
}

func TestReadyJobSerializationErrorReturnsNoPublicationBytes(t *testing.T) {
	j := readySizeFixture(t)
	invalid := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	j.Preview.SourceContext.CapturedAt = &invalid
	if _, err := measureReadyJob(j); err == nil {
		t.Fatal("invalid context timestamp serialized")
	}
	if raw, err := encodeReadyJob(j); err == nil || len(raw) != 0 {
		t.Fatal("serialization error emitted partial bytes")
	}
}

func TestPreviewFrameProjectionDoesNotAuthorizeFailedVerification(t *testing.T) {
	g := composeRepository()
	inv, err := BeginInvestigation(context.Background(), g, g.repo.Owner, g.repo.Name, analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer inv.Close()
	if err := inv.Seed(); err != nil {
		t.Fatal(err)
	}
	b := inv.Snapshot()
	if _, _, err := projectPreviewFrame(b, nil, b.provenance.CapturedAt); err != nil {
		t.Fatal(err)
	}
	g.repo.Public = false
	if err := inv.Verify(); !errors.Is(err, ErrIdentityWithheld) {
		t.Fatal("verification did not withhold", err)
	}
	if _, _, err := projectPreviewFrame(inv.Snapshot(), nil, time.Now().UTC()); err == nil {
		t.Fatal("withheld source downgraded into a publishable frame")
	}
}
