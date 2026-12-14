package walkthrough

import (
	"errors"
	"fmt"
	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestFrozenContextOwnedAbsentRestoresStoryScope(t *testing.T) {
	for _, partial := range []bool{false, true} {
		o, q, _, _ := receiptWorkerFixture(t, partial)
		response, err := o.readReceipt(intentCaller(q.creator.principal), q.creator.id)
		if err != nil {
			t.Fatal(err)
		}
		job := decodeDurableReceipt(t, response)
		if job.Preview == nil || job.Preview.SourceContext == nil || job.Preview.SourceContext.Scope != apimodel.SourceScopeStory {
			t.Fatal("owned receipt lost its frozen story source context")
		}
	}
}
func TestFrozenContextCandidateChecksCompletePublicStructure(t *testing.T) {
	job := readySizeFixture(t)
	frame := *job.Preview
	sections := frame.Sections
	frame.Sections = nil
	frame.Metrics = make([]apimodel.Metric, 10001)
	candidate := withReadyReceiptMetadata(t, job)
	projected := attachNarrative(frame, sections)
	candidate.Preview = &projected
	if _, err := measureReadyJob(candidate); err != nil {
		t.Fatalf("fixture must fit byte partitions: %v", err)
	}
	if err := measureLegacyCandidate(frame, sections); err == nil {
		t.Fatal("candidate public collection overflow reached semantic review gate")
	}
}

func ownedPresentationTest(t *testing.T, e *Engine, inv *Investigation) ownedPresentation {
	t.Helper()
	d, err := e.contentDescriptor(inv.Snapshot().Identity, inv.limits, strings.Repeat("a", 64), "frozen-test")
	if err != nil {
		t.Fatal(err)
	}
	return ownedPresentation{descriptor: d, selectedAt: time.Now().UTC()}
}

func TestFrozenContextInvalidSelectionAndCapacityRefuseBeforeReserve(t *testing.T) {
	snapshot := artifactContextFixture(t, analysis.DefaultLimits())
	for _, kind := range []string{"zero selected", "future selected", "wrong policy", "capacity"} {
		t.Run(kind, func(t *testing.T) {
			inv, _, _, _ := engineInvestigation(t)
			if kind == "capacity" {
				inv.limits.MaxFiles = 40
				inv.limits.MaxTotalBytes = 2 << 20
				inv.limits.MaxFileBytes = 256 << 10
				for n := 0; n < 40; n++ {
					p := fmt.Sprintf("path%02d.go", n)
					inv.eligible[p] = true
					inv.tree.Entries = append(inv.tree.Entries, githubclient.TreeEntry{Path: p, Type: "blob", Mode: "100644"})
				}
			}
			ledger := engineLedger(t)
			engine, err := NewEngine(engineConfig(), ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
				t.Error("invalid context dispatched")
				return nil, ErrProviderUnavailable
			})}))
			if err != nil {
				t.Fatal(err)
			}
			p := ownedPresentationTest(t, engine, inv)
			selected := snapshot
			if kind == "zero selected" {
				selected = analysis.SourceSnapshot{}
			}
			if kind == "future selected" {
				selected = fixedComposeSource(t, snapshot, time.Now().Add(time.Hour))
			}
			if kind != "capacity" {
				p.source = &selected
			}
			if kind != "wrong policy" && kind != "capacity" {
				p.descriptor, err = engine.contentDescriptor(inv.Snapshot().Identity, inv.limits, snapshot.PolicySHA256(), "frozen-test")
				if err != nil {
					t.Fatal(err)
				}
			}
			driver := &observedEngineCalls{directEngineCalls: directEngineCalls{ledger}}
			accepted, err := engine.runOwned(inv.Context(), "invalid-context", inv, nil, driver, p, nil)
			if kind == "capacity" && (!errors.Is(err, errArtifactCapacity) || !strings.Contains(err.Error(), "encoded bytes")) {
				t.Fatalf("fixture must exceed encoded capacity, not fail unrelated validation: %v", err)
			}
			if err == nil || accepted.ID() != "" || len(driver.plans) != 0 {
				t.Fatalf("invalid selection/capacity reserved: %v plans%d", err, len(driver.plans))
			}
		})
	}
}
func TestFrozenContextFinalFrameMustRemainExact(t *testing.T) {
	accepted, source, _, _ := composeFixture(t, 2)
	for _, selected := range []*analysis.SourceSnapshot{nil, &source} {
		p := ownedPresentation{source: selected}
		frame, _, err := projectPreviewFrame(accepted.capsule.inputs.Bundle, selected, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		if err := p.final(accepted, frame); err != nil {
			t.Fatal("unchanged complete projection refused", err)
		}
		frame.Language = "changed public projection"
		if err := p.final(accepted, frame); err == nil {
			t.Fatal("changed public frame accepted")
		}
	}
}

func TestFrozenContextCorrectedStructureReleasesPrepaidReview(t *testing.T) {
	inv, _, draft, review := engineInvestigation(t)
	if err := inv.Seed(); err != nil {
		t.Fatal(err)
	}
	bundle := inv.Snapshot()
	grounded, err := groundDraft(bundle, draft)
	if err != nil {
		t.Fatal(err)
	}
	frame, _, err := projectPreviewFrame(bundle, nil, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	frame.Metrics = make([]apimodel.Metric, 10001)
	ledger := engineLedger(t)
	calls := 0
	engine, err := NewEngine(revisionConfig(), ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		return engineHTTP(t, engineCall(t, "submit_story", draft, "corrected")), nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	result, _, err := engine.revise(inv.Context(), "structure-review", bundle, grounded, revisionRejected(review), frame, &engineBudget{}, func(string) {})
	if !errors.Is(err, ErrStoryRejected) || len(result.Statements) != 0 || calls != 1 {
		t.Fatalf("corrected structure reached reviewer: calls%d %v", calls, err)
	}
	if _, err := ledger.Reserve("remaining-structure", "proof", 999998); err != nil {
		t.Fatal("unused reviewer charge retained", err)
	}
}
