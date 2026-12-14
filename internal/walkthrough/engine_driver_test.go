package walkthrough

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

type observedEngineCalls struct {
	directEngineCalls
	plans       [][]engineCallPlan
	prepared    []enginePreparedCall
	finished    []*int64
	before      func() error
	afterBefore func()
	finishErr   error
	releases    int
}

func (d *observedEngineCalls) ReservePlans(ctx context.Context, job string, plans []engineCallPlan) ([]generation.Reservation, error) {
	d.plans = append(d.plans, append([]engineCallPlan(nil), plans...))
	return d.directEngineCalls.ReservePlans(ctx, job, plans)
}
func (d *observedEngineCalls) BeforeDispatch(ctx context.Context, res generation.Reservation, p enginePreparedCall) error {
	d.prepared = append(d.prepared, p)
	if d.before != nil {
		if err := d.before(); err != nil {
			return err
		}
	}
	err := d.directEngineCalls.BeforeDispatch(ctx, res, p)
	if err == nil && d.afterBefore != nil {
		d.afterBefore()
	}
	return err
}
func (d *observedEngineCalls) Finish(res generation.Reservation, actual *int64) error {
	if actual == nil {
		d.finished = append(d.finished, nil)
	} else {
		copy := *actual
		d.finished = append(d.finished, &copy)
	}
	if d.finishErr != nil {
		return d.finishErr
	}
	return d.directEngineCalls.Finish(res, actual)
}
func (d *observedEngineCalls) ReleaseUnused(res generation.Reservation) error {
	d.releases++
	return d.directEngineCalls.ReleaseUnused(res)
}

func TestOwnedEngineDispatchFailureIsAccountedByBoundDriver(t *testing.T) {
	inv, _, _, _ := engineInvestigation(t)
	defer inv.Close()
	ledger, _ := accountingTestLedger(t, nil)
	calls := 0
	engine, err := NewEngine(engineConfig(), ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("lost response") })}))
	if err != nil {
		t.Fatal(err)
	}
	driver := &observedEngineCalls{directEngineCalls: directEngineCalls{ledger}}
	_, err = engine.runOwned(inv.Context(), "owned-driver", inv, nil, driver, ownedPresentationTest(t, engine, inv), nil)
	if err == nil || calls != 1 {
		t.Fatalf("expected one unknown provider attempt: %d %v", calls, err)
	}
	if len(driver.plans) != 1 || len(driver.prepared) != 1 || len(driver.finished) != 1 || driver.finished[0] != nil || driver.releases != 0 {
		t.Fatalf("real Engine bypassed owned accounting: plans%d dispatch%d finish%d releases%d", len(driver.plans), len(driver.prepared), len(driver.finished), driver.releases)
	}
	plan := driver.plans[0][0]
	prepared := driver.prepared[0]
	if plan.PolicySHA256 != ownedPresentationTest(t, engine, inv).descriptor.GenerationSHA256 || plan.Role != "writer" || plan.PreparedSHA256 != prepared.SHA256 || plan.MaxInputBytes != prepared.InputBytes || plan.MaxOutputTokens != prepared.OutputTokens {
		t.Fatal("exact prepared plan lost")
	}
}

func reserveTestRevisionPair(e *Engine, job string, used int, rewrite, review int64) (*reservedCall, *reservedCall, error) {
	plans := [2]engineCallPlan{
		e.callPlan(used+1, "rewrite", e.cfg.MaxInputBytes, e.cfg.MaxOutputTokens, rewrite, ""),
		e.callPlan(used+2, "reviewer", e.cfg.MaxInputBytes, e.cfg.MaxOutputTokens, review, ""),
	}
	return e.reserveRevisionPair(context.Background(), job, plans)
}

func TestOwnedEngineRevisionPlansBothCallsAndLateBindsReview(t *testing.T) {
	inv, _, draft, review := engineInvestigation(t)
	for _, path := range []string{"README.md", "src/report.rs"} {
		if _, err := inv.Read(path); err != nil {
			t.Fatal(err)
		}
	}
	ledger := engineLedger(t)
	calls := 0
	engine, err := NewEngine(revisionConfig(), ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1, 3:
			return engineHTTP(t, engineCall(t, "submit_story", draft, fmt.Sprintf("submit-%d", calls))), nil
		case 2:
			return engineHTTP(t, engineMessage(t, revisionRejected(review))), nil
		case 4:
			return engineHTTP(t, engineMessage(t, review)), nil
		default:
			t.Fatal("unexpected retry")
			return nil, ErrProviderUnavailable
		}
	})}))
	if err != nil {
		t.Fatal(err)
	}
	driver := &observedEngineCalls{directEngineCalls: directEngineCalls{ledger}}
	accepted, err := engine.runOwned(inv.Context(), "owned-pair", inv, nil, driver, ownedPresentationTest(t, engine, inv), nil)
	if err != nil || accepted.ID() == "" || calls != 4 {
		t.Fatalf("owned revision failed: calls%d %v", calls, err)
	}
	if len(driver.plans) != 3 || len(driver.plans[2]) != 2 || len(driver.prepared) != 4 || len(driver.finished) != 4 || driver.releases != 0 {
		t.Fatal("pair plans/dispatch/settlement did not flow through bound driver")
	}
	pair := driver.plans[2]
	if pair[0].Role != "rewrite" || pair[0].PreparedSHA256 != driver.prepared[2].SHA256 || pair[1].Role != "reviewer" || pair[1].PreparedSHA256 != "" {
		t.Fatal("pair used invented future request or omitted known rewrite")
	}
	if pair[1].MaxInputBytes < driver.prepared[3].InputBytes || pair[1].MaxOutputTokens < driver.prepared[3].OutputTokens || pair[1].MaximumMicros < driver.prepared[3].MaximumMicros {
		t.Fatal("review escaped funded envelope")
	}
	for _, actual := range driver.finished {
		if actual == nil || *actual != 2 {
			t.Fatal("verified calls not accounted")
		}
	}
}

func TestOwnedEngineAuthorizationUncertaintyNeverRefundsRewrite(t *testing.T) {
	inv, _, draft, review := engineInvestigation(t)
	for _, path := range []string{"README.md", "src/report.rs"} {
		if _, err := inv.Read(path); err != nil {
			t.Fatal(err)
		}
	}
	ledger, path := accountingTestLedger(t, nil)
	calls := 0
	engine, err := NewEngine(revisionConfig(), ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "initial")), nil
		}
		return engineHTTP(t, engineMessage(t, revisionRejected(review))), nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	driver := &observedEngineCalls{directEngineCalls: directEngineCalls{ledger}}
	lost := errors.New("authorization acknowledgement lost")
	driver.before = func() error {
		if len(driver.prepared) == 3 {
			return lost
		}
		return nil
	}
	var stats providerHTTPStats
	accepted, err := engine.runOwned(inv.Context(), "uncertain-pair", inv, nil, driver, ownedPresentationTest(t, engine, inv), &stats)
	if stats.attempts != 2 {
		t.Fatalf("unused paired reservations counted as HTTP: %+v", stats)
	}
	if !errors.Is(err, lost) || accepted.ID() != "" || calls != 2 {
		t.Fatalf("uncertain authorization dispatched: %d %v", calls, err)
	}
	if len(driver.finished) != 3 || driver.finished[2] != nil || driver.releases != 1 {
		t.Fatal("uncertain rewrite was refunded or unknown completion lost")
	}
	entries := accountingEntries(t, path)
	if len(entries) != 4 || entries[2].Settled || !entries[3].Settled || entries[3].Actual != 0 {
		t.Fatal("only unused review may settle zero")
	}
}

func TestOwnedEnginePostAuthorizationCancelKeepsMaximum(t *testing.T) {
	ledger, path := accountingTestLedger(t, nil)
	calls := 0
	e, err := NewEngine(engineConfig(), ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) { calls++; return nil, ErrProviderUnavailable })}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	driver := &observedEngineCalls{directEngineCalls: directEngineCalls{ledger}, afterBefore: cancel}
	e.driver = driver
	e.callPolicySHA256 = strings.Repeat("d", 64)
	_, err = e.respond(ctx, "cancel-after-ack", &engineBudget{}, responseRequest{Instructions: "bounded"}, false)
	if !errors.Is(err, context.Canceled) || calls != 0 || len(driver.finished) != 1 || driver.finished[0] != nil || driver.releases != 0 {
		t.Fatalf("canceled authorization lost uncertainty: %v", err)
	}
	entries := accountingEntries(t, path)
	if len(entries) != 1 || entries[0].Settled {
		t.Fatal("canceled authorized call refunded")
	}
}

func TestOwnedEngineFinishFailureStopsAndOverflowBlocks(t *testing.T) {
	for _, mode := range []string{"verified", "unknown", "overflow"} {
		t.Run(mode, func(t *testing.T) {
			ledger, _ := accountingTestLedger(t, nil)
			calls := 0
			e, err := NewEngine(engineConfig(), ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
				calls++
				if mode == "unknown" {
					return nil, ErrProviderUnavailable
				}
				input := int64(100)
				if mode == "overflow" {
					input = 1 << 62
				}
				raw := fmt.Sprintf(`{"status":"completed","output":[{}],"usage":{"input_tokens":%d,"output_tokens":0,"total_tokens":%d}}`, input, input)
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(raw)), Header: http.Header{}}, nil
			})}))
			if err != nil {
				t.Fatal(err)
			}
			failure := errors.New("accounting acknowledgement lost")
			driver := &observedEngineCalls{directEngineCalls: directEngineCalls{ledger}}
			if mode != "overflow" {
				driver.finishErr = failure
			}
			e.driver = driver
			e.callPolicySHA256 = strings.Repeat("e", 64)
			var stats providerHTTPStats
			e.providerHTTP = &stats
			budget := engineBudget{}
			_, err = e.respond(context.Background(), "finish-"+mode, &budget, responseRequest{Instructions: "bounded"}, false)
			if err == nil || calls != 1 || stats.attempts != 1 || stats.requestBytes <= 0 || len(driver.finished) != 1 {
				t.Fatalf("completion retried or omitted: %v", err)
			}
			if mode == "overflow" {
				if driver.finished[0] == nil || *driver.finished[0] != math.MaxInt64 || !errors.Is(err, generation.ErrLedgerBlocked) {
					t.Fatal("overflow became unblocked unknown")
				}
			} else {
				if !errors.Is(err, failure) || budget.spent != driver.plans[0][0].MaximumMicros {
					t.Fatal("failed settlement released budget or lost cause")
				}
				if (driver.finished[0] == nil) != (mode == "unknown") {
					t.Fatal("verified/unknown completion conflated")
				}
			}
		})
	}
}
