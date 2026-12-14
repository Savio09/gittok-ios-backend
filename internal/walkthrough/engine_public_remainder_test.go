package walkthrough

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

// Tune only retained metadata; neither provider request size nor the narrative
// budget accounts for this public legacy card field.
func legacyRemainderInvestigation(t *testing.T, targetRemainder int) (*Investigation, *investigationFake, Draft, Review) {
	t.Helper()
	template, g, draft, review := engineInvestigation(t)
	// Mirror writer selectors: grounding must materialize complete source lines.
	for i := range draft.Statements {
		for j := range draft.Statements[i].Sources {
			draft.Statements[i].Sources[j].Quote = ""
		}
	}
	for _, p := range []string{"README.md", "src/report.rs"} {
		if _, err := template.Read(p); err != nil {
			t.Fatal(err)
		}
	}
	grounded, err := groundDraft(template.Snapshot(), draft)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateGeneratedDraft(template.Snapshot(), grounded); err != nil {
		t.Fatal(err)
	}
	sections, err := renderDraftSections(template.Snapshot(), grounded)
	if err != nil {
		t.Fatal(err)
	}
	repo := template.Repo()
	repo.Language = "a"
	repo.Metadata = map[string]githubclient.MetadataField{"language": {Value: repo.Language}}
	p := attachNarrative(preview.Build(preview.Input{Repo: repo, CapturedAt: template.Snapshot().CapturedAt}), sections)
	size, err := measureReadyJob(Job{ID: strings.Repeat("f", 32), State: "ready", Preview: &p})
	if err != nil || targetRemainder < size.RemainderBytes {
		t.Fatalf("invalid remainder fixture: %+v %v", size, err)
	}
	repo.Language += strings.Repeat("a", targetRemainder-size.RemainderBytes)
	repo.Metadata["language"] = githubclient.MetadataField{Value: repo.Language}
	template.Close()
	g.repo = repo
	inv, err := BeginInvestigation(context.Background(), g, repo.Owner, repo.Name, analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(inv.Close)
	for _, p := range []string{"README.md", "src/report.rs"} {
		if _, err := inv.Read(p); err != nil {
			t.Fatal(err)
		}
	}
	return inv, g, draft, review
}

func TestEngineLegacyRemainderGatesInitialAndCorrectedReview(t *testing.T) {
	for _, tc := range []struct {
		name               string
		revision, overflow bool
		headroom           int // Includes the 73-byte maximum receipt metadata allowance.
	}{
		{"initial overflow", false, true, 72},
		{"corrected overflow", true, true, 123},
		{"initial fits near limit", false, false, 74},
		{"corrected fits near limit", true, false, 174},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv, _, initial, review := legacyRemainderInvestigation(t, maxPublicRemainderBytes-tc.headroom)
			corrected := initial
			corrected.Statements = append([]Statement(nil), initial.Statements...)
			corrected.Statements[0].Text += " " + strings.Repeat("x", 99)
			selected := initial
			if tc.revision {
				selected = corrected
			}
			grounded, err := groundDraft(inv.Snapshot(), selected)
			if err != nil {
				t.Fatal(err)
			}
			if err := validateGeneratedDraft(inv.Snapshot(), grounded); err != nil {
				t.Fatalf("candidate must pass narrative gates: %v", err)
			}
			// Positive fixture review establishes the separate final Accept control.
			control, err := Accept(inv.Snapshot(), grounded, review)
			if err != nil {
				t.Fatal(err)
			}
			public := storyPreview(inv.Repo(), control, inv.Snapshot().CapturedAt)
			_, sizeErr := measureReadyJob(withReadyReceiptMetadata(t, Job{ID: strings.Repeat("e", 32), State: "ready", Preview: &public}))
			if tc.overflow != errors.Is(sizeErr, errPublicRemainderSize) {
				t.Fatalf("wrong failing condition: %v", sizeErr)
			}
			ledger := engineLedger(t)
			cfg := engineConfig()
			if tc.revision {
				cfg = revisionConfig()
			}
			calls, reviewerCalls := 0, 0
			engine, err := NewEngine(cfg, ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				var request responseRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Fatal(err)
				}
				if request.Instructions == reviewerInstructions {
					reviewerCalls++
				}
				switch calls {
				case 1:
					return engineHTTP(t, engineCall(t, "submit_story", initial, "initial")), nil
				case 2:
					if tc.revision {
						return engineHTTP(t, engineMessage(t, revisionRejected(review))), nil
					}
					return engineHTTP(t, engineMessage(t, review)), nil
				case 3:
					return engineHTTP(t, engineCall(t, "submit_story", corrected, "corrected")), nil
				case 4:
					return engineHTTP(t, engineMessage(t, review)), nil
				default:
					return nil, ErrProviderUnavailable
				}
			})}))
			if err != nil {
				t.Fatal(err)
			}
			jobID := "legacy-" + strings.ReplaceAll(tc.name, " ", "-")
			accepted, err := engine.Run(context.Background(), jobID, inv, nil)
			wantCalls, wantReviews := 2, 1
			if tc.revision {
				wantCalls, wantReviews = 4, 2
			}
			if tc.overflow {
				wantCalls--
				wantReviews--
				if !errors.Is(err, ErrStoryRejected) || accepted.ID() != "" {
					t.Fatalf("oversized remainder not rejected: %v", err)
				}
			} else {
				if err != nil || accepted.ID() == "" {
					t.Fatalf("fitting candidate rejected: %v", err)
				}
				final := storyPreview(inv.Repo(), accepted, inv.Snapshot().CapturedAt)
				if !reflect.DeepEqual(public, final) {
					t.Fatalf("accepted legacy frame differs: control=%s accepted=%s sections=%t language=%t metrics=%t description=%t", control.ID(), accepted.ID(), reflect.DeepEqual(public.Sections, final.Sections), public.Language == final.Language, reflect.DeepEqual(public.Metrics, final.Metrics), public.Description == final.Description)
				}
			}
			if calls != wantCalls || reviewerCalls != wantReviews {
				t.Fatalf("calls/reviewers=%d/%d want %d/%d", calls, reviewerCalls, wantCalls, wantReviews)
			}
			if _, err := ledger.Reserve("remaining-"+jobID, "proof", 1000000-int64(wantCalls*2)); err != nil {
				t.Fatalf("unused review reservation retained: %v", err)
			}
		})
	}
}

func TestLegacyFrameInputsRemainFrozenAcrossProviderVerification(t *testing.T) {
	inv, g, draft, review := legacyRemainderInvestigation(t, 4096)
	original, at := inv.Repo(), inv.Snapshot().CapturedAt
	copy := inv.Repo()
	copy.Language = "changed copy"
	copy.Metadata["language"] = githubclient.MetadataField{Value: copy.Language}
	copy.Topics = append(copy.Topics, "changed")
	if !reflect.DeepEqual(original, inv.Repo()) {
		t.Fatal("Repo return aliases retained metadata")
	}
	calls := 0
	engine, err := NewEngine(engineConfig(), engineLedger(t), WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "initial")), nil
		}
		g.mu.Lock()
		g.repo.Language = strings.Repeat("<", maxPublicRemainderBytes)
		g.repo.Metadata = map[string]githubclient.MetadataField{"language": {Value: g.repo.Language}}
		g.mu.Unlock()
		return engineHTTP(t, engineMessage(t, review)), nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := engine.Run(context.Background(), "legacy-frozen", inv, nil)
	if err != nil || accepted.ID() == "" || calls != 2 {
		t.Fatalf("stable frame failed: %v calls=%d", err, calls)
	}
	if !reflect.DeepEqual(original, inv.Repo()) || !at.Equal(inv.Snapshot().CapturedAt) {
		t.Fatal("Verify refreshed render-affecting metadata/time")
	}
	expected := storyPreview(original, accepted, at)
	actual := storyPreview(inv.Repo(), accepted, inv.Snapshot().CapturedAt)
	if !reflect.DeepEqual(expected, actual) || actual.SourceContext != nil {
		t.Fatal("legacy presentation changed after verification")
	}
}

func TestLegacyFrameExtractionPreservesPresentationBytes(t *testing.T) {
	b, d, r := artifactInputsFixture()
	repo := githubclient.Repo{ID: b.Identity.RepoID, Owner: b.Identity.Owner, Name: b.Identity.Name, Language: "Go", License: "MIT", Stars: 12, PushedAt: time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)}
	repo.Metadata = map[string]githubclient.MetadataField{"language": {Value: repo.Language}, "license.spdx_id": {Value: repo.License}, "stargazers_count": {Value: "12"}, "pushed_at": {Value: repo.PushedAt.Format(time.RFC3339)}}
	for _, idea := range []bool{false, true} {
		draft := d
		draft.Scenes = append([]Scene(nil), d.Scenes...)
		if idea {
			draft.Scenes = append(draft.Scenes, Scene{ID: "idea", Role: "purpose", StatementIDs: []string{"purpose"}})
		}
		a, err := Accept(b, draft, r)
		if err != nil {
			t.Fatal(err)
		}
		p := storyPreview(repo, a, b.CapturedAt)
		if p.SourceContext != nil || p.Presentation != "walkthrough" {
			t.Fatal("legacy presentation mode changed")
		}
		want := a.Sections()[0].Body
		if idea {
			want = "Fixture purpose"
		}
		if p.Description != want {
			t.Fatal("legacy description selection changed")
		}
		raw, err := encodeReadyJob(Job{ID: strings.Repeat("d", 32), State: "ready", Preview: &p})
		if err != nil {
			t.Fatal(err)
		}
		wantHash := "7bd1e3c66f82735dd9139f343f23f6306d570bc5839e01e59b611b7ac89022dd"
		if idea {
			wantHash = "831dd0adf0dddca0b6502c19da683c7b0354cb4bcf031fe481d12aacb07eae47"
		}
		if sha256Digest(raw) != wantHash {
			t.Fatal("legacy ready bytes changed")
		}
	}
}
