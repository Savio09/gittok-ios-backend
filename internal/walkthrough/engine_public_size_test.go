package walkthrough

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestEngineRejectsRenderedSizeBeforeInitialAndCorrectedReview(t *testing.T) {
	for _, revised := range []bool{false, true} {
		name := "initial"
		if revised {
			name = "corrected"
		}
		t.Run(name, func(t *testing.T) {
			b, oversized, _ := renderedSizeFixture(strings.Repeat("<", maxQuoteChars-1) + "\n")
			path := b.Files[0].Path
			github := investigationFixture()
			github.files = map[string]string{path: b.Files[0].Content}
			github.entries = []githubclient.TreeEntry{{Path: path, Type: "blob", Mode: "100644"}}
			inv, err := BeginInvestigation(context.Background(), github, "owner", "project", analysis.DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			defer inv.Close()
			if _, err := inv.Read(path); err != nil {
				t.Fatal(err)
			}
			last := len(oversized.Statements) - 1
			oversized.Statements[last].Kind = "handoff"
			oversized.Scenes[0].StatementIDs = oversized.Scenes[0].StatementIDs[:last]
			oversized.Scenes = append(oversized.Scenes, Scene{ID: "next", Role: "handoff", StatementIDs: []string{oversized.Statements[last].ID}})
			for i := range oversized.Statements {
				for j := range oversized.Statements[i].Sources {
					oversized.Statements[i].Sources[j].FileID = inv.sourceIDs[path]
				}
			}
			if err := validateDraftShape(inv.Snapshot(), oversized); err != nil {
				t.Fatal(err)
			}
			if err := validateGeneratedDraft(inv.Snapshot(), oversized); !errors.Is(err, errRenderedSectionsSize) {
				t.Fatalf("fixture does not reach size gate: %v", err)
			}
			initial := oversized
			initial.Statements = append([]Statement(nil), oversized.Statements[:4]...)
			initial.Statements = append(initial.Statements, oversized.Statements[last])
			initial.Scenes = []Scene{{ID: "flow", Role: "workflow", StatementIDs: []string{"s0", "s1", "s2", "s3"}}, {ID: "next", Role: "handoff", StatementIDs: []string{oversized.Statements[last].ID}}}
			review := Review{Accepted: false, Reason: "The wording needs correction."}
			for i := range initial.Statements {
				initial.Statements[i].Sources = initial.Statements[i].Sources[:1]
				review.Decisions = append(review.Decisions, Decision{StatementID: initial.Statements[i].ID, Accepted: false, Reason: "Narrow the wording."})
			}
			if err := validateGeneratedDraft(inv.Snapshot(), initial); err != nil {
				t.Fatal(err)
			}
			calls := 0
			ledger := engineLedger(t)
			cfg := engineConfig()
			wantCalls := 1
			if revised {
				cfg = revisionConfig()
				wantCalls = 3
			}
			engine, err := NewEngine(cfg, ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
				calls++
				if !revised && calls == 1 {
					return engineHTTP(t, engineCall(t, "submit_story", oversized, "initial")), nil
				}
				if revised {
					switch calls {
					case 1:
						return engineHTTP(t, engineCall(t, "submit_story", initial, "initial")), nil
					case 2:
						return engineHTTP(t, engineMessage(t, review)), nil
					case 3:
						return engineHTTP(t, engineCall(t, "submit_story", oversized, "corrected")), nil
					}
				}
				t.Error("oversized candidate dispatched a semantic reviewer")
				return nil, ErrProviderUnavailable
			})}))
			if err != nil {
				t.Fatal(err)
			}
			accepted, err := engine.Run(context.Background(), "rendered-size-"+name, inv, nil)
			if !errors.Is(err, ErrStoryRejected) || accepted.ID() != "" || calls != wantCalls {
				t.Fatalf("result=%v calls=%d, want %d", err, calls, wantCalls)
			}
			// Each dispatched fake response charges two micros. The unused final
			// reviewer reservation must not consume any of the remaining window.
			if _, err := ledger.Reserve("remaining-"+name, "proof", 1000000-int64(wantCalls*2)); err != nil {
				t.Fatalf("unused reviewer reservation retained: %v", err)
			}
		})
	}
}
