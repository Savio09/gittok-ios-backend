package walkthrough

import (
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestAccountingDiagnosticsEnabledDisabledFinancialEquivalence(t *testing.T) {
	for _, scenario := range []string{"ready", "unknown", "unused-reviewer", "budget"} {
		t.Run(scenario, func(t *testing.T) {
			var previous controlExecution
			var previousCalls int
			for _, enabled := range []bool{false, true} {
				_, source, draft, review := engineInvestigation(t)
				var logs diagnosticLog
				var logger *slog.Logger
				if enabled {
					logger = slog.New(slog.NewJSONHandler(&logs, nil))
				}
				calls := 0
				o, _ := workerFixture(t, source, func(c *offlineAdmissionConfig) {
					if scenario == "unused-reviewer" {
						c.Engine = revisionConfig()
					}
					if scenario == "budget" {
						c.Engine.InputMicrosPerMillion = 1000000
						c.Engine.OutputMicrosPerMillion = 2000000
					}
				}, func(*http.Request) (*http.Response, error) {
					calls++
					if scenario == "unknown" || scenario == "unused-reviewer" && calls == 3 {
						return nil, errors.New("PRIVATE_UNKNOWN_RESPONSE")
					}
					if calls == 1 {
						return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
					}
					if scenario == "unused-reviewer" {
						return engineHTTP(t, engineMessage(t, revisionRejected(review))), nil
					}
					return engineHTTP(t, engineMessage(t, review)), nil
				}, logger)
				q := workerAdmit(t, o, 1)
				e := waitWorkerClean(t, q)
				inventory, err := o.ledger.Inventory()
				if err != nil {
					t.Fatal(err)
				}
				snapshot, err := o.runtime.owner.store.Snapshot()
				if err != nil {
					t.Fatal(err)
				}
				if !controlCheckpointMatchesInventory(snapshot.Accounting, inventory) {
					t.Fatal("checkpoint/ledger divergence")
				}
				for _, call := range e.Calls {
					row, found, err := inventory.Find(q.id, call.ID)
					if err != nil {
						t.Fatal(err)
					}
					if found != (call.Disposition != "not_reserved") {
						t.Fatal("reservation cardinality changed")
					}
					if found && (row.MaximumMicros != call.MaximumMicros || row.Settled != (call.Disposition == "settled") || row.Settled && row.ActualMicros != *call.ActualMicros) {
						t.Fatalf("financial mismatch: %+v %+v", row, call)
					}
				}
				if !enabled {
					previous, previousCalls = e, calls
					if logs.text() != "" {
						t.Fatal("nil logger emitted")
					}
					continue
				}
				if calls != previousCalls || e.State != previous.State || e.Reason != previous.Reason || e.APIAttempts != previous.APIAttempts || !reflect.DeepEqual(e.Calls, previous.Calls) {
					t.Fatalf("diagnostics changed financial execution: before=%+v after=%+v", previous.Calls, e.Calls)
				}
				if len(accountingRecords(t, logs.text())) == 0 {
					t.Fatal("enabled diagnostics missing")
				}
			}
		})
	}
}

func TestAccountingDiagnosticsBudgetRefusalDoesNotRelabelHeldCall(t *testing.T) {
	// Calibrate the actual bounded plan, then fund the rewrite but not its
	// pre-reserved reviewer. No fake accounting projection supplies the evidence.
	var baseline controlExecution
	for _, partial := range []bool{false, true} {
		_, source, draft, review := engineInvestigation(t)
		var logs diagnosticLog
		calls := 0
		o, _ := workerFixture(t, source, func(c *offlineAdmissionConfig) {
			c.Engine = revisionConfig()
			if partial {
				first, second, rewrite, reviewer := baseline.Calls[0], baseline.Calls[1], baseline.Calls[2], baseline.Calls[3]
				spent := *first.ActualMicros + *second.ActualMicros
				scale := int64(10000)/(spent+rewrite.MaximumMicros+reviewer.MaximumMicros) + 2
				if max(first.MaximumMicros, *first.ActualMicros+second.MaximumMicros, spent+rewrite.MaximumMicros)*scale >= 10000 {
					t.Fatal("fixture cannot exercise partial pair refusal")
				}
				c.Engine.InputMicrosPerMillion *= scale
				c.Engine.OutputMicrosPerMillion *= scale
			}
		}, func(*http.Request) (*http.Response, error) {
			calls++
			switch calls {
			case 1, 3:
				return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
			case 2:
				return engineHTTP(t, engineMessage(t, revisionRejected(review))), nil
			default:
				return engineHTTP(t, engineMessage(t, review)), nil
			}
		}, slog.New(slog.NewJSONHandler(&logs, nil)))
		q := workerAdmit(t, o, 1)
		e := waitWorkerClean(t, q)
		if !partial {
			if e.State != executionReady {
				t.Fatal("calibration failed")
			}
			baseline = e
			continue
		}
		if calls != 2 || len(e.Calls) != 4 || e.Reason != "budget_exhausted" || e.Calls[3].Disposition != "not_reserved" {
			t.Fatalf("did not refuse planned reviewer: %+v", e)
		}
		records := accountingRecords(t, logs.text())
		refused := 0
		for _, r := range records {
			if r["row_state"] == "not_reserved" {
				refused++
				if r["call_ordinal"] != float64(4) {
					t.Fatalf("existing call relabeled as absent: %+v", r)
				}
			}
		}
		if refused != 1 || len(records) != 7 {
			t.Fatalf("wrong accounting cardinality: %+v", records)
		}
		// Existing engine cleanup must retain its ordinary settled-zero outcome.
		inventory, err := o.ledger.Inventory()
		if err != nil {
			t.Fatal(err)
		}
		row, found, err := inventory.Find(q.id, e.Calls[2].ID)
		if err != nil || !found || !row.Settled || row.ActualMicros != 0 {
			t.Fatalf("refusal changed held rewrite cleanup: %+v %v", row, err)
		}
	}
}

func TestAccountingDiagnosticsJoinedAndReusedReceiptsDoNotReplay(t *testing.T) {
	_, source, draft, review := engineInvestigation(t)
	var logs diagnosticLog
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	calls := 0
	o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			close(entered)
			<-release
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	}, slog.New(slog.NewJSONHandler(&logs, nil)))
	q := workerAdmit(t, o, 1)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("writer not dispatched")
	}
	second := startIntent(t, o.runtime, 2)
	joined, err := o.adapter.acquireAndAdmit(*second.probe)
	if err != nil || joined.kind != githubclient.AdmissionAttached || joined.observation.intent.ExecutionID != q.id {
		t.Fatalf("join failed: %+v %v", joined, err)
	}
	unblock()
	e := waitWorkerClean(t, q)
	if e.State != executionReady || !e.Reusable {
		t.Fatal("fixture not reusable")
	}
	before := logs.text()
	third := startIntent(t, o.runtime, 3)
	reused, err := o.adapter.acquireAndAdmit(*third.probe)
	if err != nil || reused.observation.intent.ExecutionID != q.id || reused.observation.intent.State != "ready" {
		t.Fatalf("reuse failed: %+v %v", reused, err)
	}
	if calls != 2 || logs.text() != before || len(accountingRecords(t, before)) != 4 || strings.Count(before, `"msg":"walkthrough_queued"`) != 1 {
		t.Fatal("join or reuse duplicated diagnostics/work")
	}
}

func TestAccountingDiagnosticsBudgetRefusalReportsEachNewPlannedCall(t *testing.T) {
	_, source, draft, review := engineInvestigation(t)
	feedback := revisionRejected(review)
	feedback.Reason = strings.Repeat("PRIVATE_FEEDBACK ", 90)
	for n := range feedback.Decisions {
		feedback.Decisions[n].Reason = strings.Repeat("PRIVATE_FEEDBACK ", 90)
	}
	var logs diagnosticLog
	calls := 0
	o, _ := workerFixture(t, source, func(c *offlineAdmissionConfig) {
		c.Engine = revisionConfig()
		c.Engine.InputMicrosPerMillion = 300000
		c.Engine.OutputMicrosPerMillion = 600000
	}, func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, feedback)), nil
	}, slog.New(slog.NewJSONHandler(&logs, nil)))
	q := workerAdmit(t, o, 1)
	e := waitWorkerClean(t, q)
	if calls != 2 || len(e.Calls) != 4 || e.Reason != "budget_exhausted" || e.Calls[2].Disposition != "not_reserved" || e.Calls[3].Disposition != "not_reserved" {
		t.Fatalf("did not refuse both planned calls: %+v", e.Calls)
	}
	records := accountingRecords(t, logs.text())
	if len(records) != 6 {
		t.Fatalf("wrong cardinality: %+v", records)
	}
	a, b := records[4], records[5]
	if a["call_ordinal"] != float64(3) || b["call_ordinal"] != float64(4) || a["row_state"] != "not_reserved" || b["row_state"] != "not_reserved" || a["control_revision"] != b["control_revision"] {
		t.Fatalf("one checkpoint lost its new planned calls: %+v", records)
	}
	inventory, err := o.ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	if len(inventory.Entries()) != 2 {
		t.Fatal("refused pair created rows")
	}
	if strings.Contains(logs.text(), "PRIVATE_FEEDBACK") {
		t.Fatal("feedback leaked")
	}
}
