package walkthrough

import (
	"context"
	"errors"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
)

func accountingRecords(t *testing.T, text string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, r := range diagnosticRecords(t, text) {
		if r["msg"] != "walkthrough_accounting_observed" && r["msg"] != "walkthrough_accounting_unavailable" {
			continue
		}
		allowed := "|time|level|msg|execution_id|"
		if r["msg"] == "walkthrough_accounting_unavailable" {
			allowed += "reason|"
			if r["reason"] != "acknowledgement_failed" && r["reason"] != "projection_unavailable" {
				t.Fatalf("unbounded reason: %+v", r)
			}
		} else {
			allowed += "call_ordinal|role|control_revision|row_state|disposition|"
			if r["role"] != "writer" && r["role"] != "reviewer" {
				t.Fatalf("unbounded role: %+v", r)
			}
			if r["call_ordinal"].(float64) < 1 || r["control_revision"].(float64) < 1 {
				t.Fatalf("missing acknowledgement: %+v", r)
			}
			switch r["row_state"] {
			case "held":
				allowed += "held_maximum_micros|review_required|global_review_required|"
				if r["held_maximum_micros"].(float64) <= 0 || (r["disposition"] != "reserved" && r["disposition"] != "unknown") {
					t.Fatalf("bad hold: %+v", r)
				}
			case "settled":
				allowed += "recorded_micros|review_required|global_review_required|"
				if r["recorded_micros"].(float64) < 0 || (r["disposition"] != "settled" && r["disposition"] != "unknown") {
					t.Fatalf("bad settlement: %+v", r)
				}
			case "not_reserved":
				if r["disposition"] != "not_reserved" {
					t.Fatalf("unproved absence: %+v", r)
				}
			default:
				t.Fatalf("unbounded row state: %+v", r)
			}
			if r["row_state"] != "not_reserved" {
				if _, ok := r["review_required"].(bool); !ok {
					t.Fatalf("missing uncertainty: %+v", r)
				}
				if _, ok := r["global_review_required"].(bool); !ok {
					t.Fatalf("missing global uncertainty: %+v", r)
				}
			}
		}
		for k := range r {
			if !strings.Contains(allowed, "|"+k+"|") {
				t.Fatalf("unapproved accounting field %s", k)
			}
		}
		out = append(out, r)
	}
	return out
}

func TestAccountingDiagnosticsActualAcknowledgements(t *testing.T) {
	for _, scenario := range []string{"ready", "unknown", "unused-reviewer", "budget"} {
		t.Run(scenario, func(t *testing.T) {
			_, source, draft, review := engineInvestigation(t)
			var logs diagnosticLog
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
					return nil, errors.New("PRIVATE_PROVIDER_FAILURE")
				}
				if calls == 1 {
					return engineHTTP(t, engineCall(t, "submit_story", draft, "PRIVATE_STORY")), nil
				}
				if scenario == "unused-reviewer" {
					return engineHTTP(t, engineMessage(t, revisionRejected(review))), nil
				}
				return engineHTTP(t, engineMessage(t, review)), nil
			}, slog.New(slog.NewJSONHandler(&logs, nil)))
			q := workerAdmit(t, o, 1)
			e := waitWorkerClean(t, q)
			records := accountingRecords(t, logs.text())
			want := map[string]int{"ready": 4, "unknown": 2, "unused-reviewer": 8, "budget": 1}[scenario]
			if len(records) != want {
				t.Fatalf("accounting observations=%d want=%d: %+v", len(records), want, records)
			}
			inventory, err := o.ledger.Inventory()
			if err != nil {
				t.Fatal(err)
			}
			revision := float64(0)
			for _, r := range records {
				if r["execution_id"] != q.id || r["control_revision"].(float64) <= revision {
					t.Fatalf("wrong acknowledged revision: %+v", r)
				}
				revision = r["control_revision"].(float64)
				ordinal := int(r["call_ordinal"].(float64))
				call := e.Calls[ordinal-1]
				wantRole := call.Role
				if wantRole == "rewrite" {
					wantRole = "writer"
				}
				if r["role"] != wantRole {
					t.Fatalf("wrong role: %+v", r)
				}
				if r["row_state"] == "held" && r["held_maximum_micros"] != float64(call.MaximumMicros) {
					t.Fatalf("wrong maximum: %+v", r)
				}
			}
			for _, call := range e.Calls {
				var last map[string]any
				for _, r := range records {
					if r["call_ordinal"] == float64(call.Ordinal) {
						last = r
					}
				}
				row, found, err := inventory.Find(q.id, call.ID)
				if err != nil {
					t.Fatal(err)
				}
				if !found {
					if last["row_state"] != "not_reserved" {
						t.Fatalf("missing row claimed charge: %+v", last)
					}
					continue
				}
				if row.Settled {
					if last["row_state"] != "settled" || last["recorded_micros"] != float64(row.ActualMicros) {
						t.Fatalf("wrong recorded amount: %+v", last)
					}
				} else if last["row_state"] != "held" || last["review_required"] != true {
					t.Fatalf("lost unknown hold: %+v", last)
				}
			}
			if scenario == "unused-reviewer" && (e.Calls[3].ActualMicros == nil || *e.Calls[3].ActualMicros != 0 || calls != 3) {
				t.Fatal("unused reviewer did not settle at zero")
			}
			for _, private := range []string{"PRIVATE_", "responses-v1", "explicit-test", "src/report", "owner", "project", "operator:test"} {
				if strings.Contains(logs.text(), private) {
					t.Fatalf("leaked %s", private)
				}
			}
		})
	}
}

// This uses the existing actual checkpoint hook: the ledger name disappears
// after operational inventory/persistence and is restored by the handler. Any
// additional durable Inventory read in between would poison the real ledger.
func TestAccountingDiagnosticsNoExtraDurableRead(t *testing.T) {
	_, source, draft, review := engineInvestigation(t)
	var logs diagnosticLog
	var path string
	var moved bool
	calls := 0
	var o *offlineAdmissionOwner
	logger := slog.New(diagnosticHandler{Handler: slog.NewJSONHandler(&logs, nil), before: func(ctx context.Context, r slog.Record) {
		if r.Message != "walkthrough_accounting_observed" {
			return
		}
		if ctx != context.Background() {
			t.Error("diagnostic exposed worker context")
		}
		s := o.runtime.owner.store
		s.mu.Lock()
		revision := s.snapshot.Revision
		owned := len(o.runtime.queues) > 0
		s.unlockControl()
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "control_revision" && a.Value.Uint64() != revision {
				t.Error("revision did not come from acknowledged snapshot")
			}
			return true
		})
		if moved {
			if err := os.Rename(path+".diagnostic-held", path); err != nil {
				t.Error(err)
			}
			moved = false
		}
		if !owned {
			t.Error("delivery escaped queue ownership")
		}
	}})
	var f controlOwnersFixture
	o, f = workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	}, logger)
	path = f.ledgerPath
	s := o.runtime.owner.store
	fired := false
	s.mu.Lock()
	s.testHook = func(at controlStorePhase, _ *os.File) error {
		if at == controlBeforeReturn && !fired {
			for _, q := range o.runtime.queues {
				if q.worker != nil && q.worker.calls != nil && q.worker.calls.disposition == "reserved" {
					if err := os.Rename(path, path+".diagnostic-held"); err != nil {
						return err
					}
					moved, fired = true, true
				}
			}
		}
		return nil
	}
	s.unlockControl()
	// Restore the test's storage fault even if a future regression suppresses delivery.
	t.Cleanup(func() {
		if moved {
			_ = os.Rename(path+".diagnostic-held", path)
		}
	})
	e := waitWorkerClean(t, workerAdmit(t, o, 1))
	if !fired || moved || e.State != executionReady || calls != 2 {
		t.Fatalf("observation read/poisoned ledger: fired=%v moved=%v state=%s calls=%d", fired, moved, e.State, calls)
	}
	if _, err := o.ledger.Inventory(); err != nil {
		t.Fatalf("observation poisoned ledger: %v", err)
	}
	if len(accountingRecords(t, logs.text())) != 4 {
		t.Fatal("lost acknowledged observations")
	}
}

func TestAccountingDiagnosticsProjectionFailureDoesNotChangeExecution(t *testing.T) {
	_, source, draft, review := engineInvestigation(t)
	var logs diagnosticLog
	calls := 0
	o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	}, slog.New(slog.NewJSONHandler(&logs, nil)))
	s := o.runtime.owner.store
	fired := false
	s.mu.Lock()
	s.testHook = func(at controlStorePhase, _ *os.File) error {
		if at == controlBeforeReturn && !fired {
			for _, q := range o.runtime.queues {
				if q.worker != nil && q.worker.calls != nil && q.worker.calls.disposition == "reserved" {
					// Corrupt only the diagnostic input after the real checkpoint has persisted.
					q.worker.calls.after = generation.AccountingInventory{}
					fired = true
				}
			}
		}
		return nil
	}
	s.unlockControl()
	q := workerAdmit(t, o, 1)
	e := waitWorkerClean(t, q)
	records := accountingRecords(t, logs.text())
	if !fired || e.State != executionReady || calls != 2 || len(records) != 4 || records[0]["reason"] != "projection_unavailable" || len(q.worker.calls.pendingObservations) != 0 {
		t.Fatalf("projection affected work: state=%s calls=%d records=%+v", e.State, calls, records)
	}
	if _, err := o.ledger.Inventory(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Snapshot(); err != nil {
		t.Fatal(err)
	}
}

func TestAccountingDiagnosticsOuterBudgetUncertaintyDropsPendingAmounts(t *testing.T) {
	_, source, _, _ := engineInvestigation(t)
	var logs diagnosticLog
	calls := 0
	o, _ := workerFixture(t, source, func(c *offlineAdmissionConfig) {
		c.Engine.InputMicrosPerMillion = 1000000
		c.Engine.OutputMicrosPerMillion = 2000000
	}, func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("PRIVATE_UNEXPECTED_DISPATCH")
	}, slog.New(slog.NewJSONHandler(&logs, nil)))
	s := o.runtime.owner.store
	fired := false
	s.mu.Lock()
	s.testHook = func(at controlStorePhase, _ *os.File) error {
		if at == controlBeforeReturn && !fired {
			for _, q := range o.runtime.queues {
				if q.worker != nil && q.worker.calls != nil && q.worker.calls.disposition == "not_reserved" {
					// Inner persistence succeeded, but restoration will fail in the outer turn.
					delete(o.runtime.policy.targets, canonicalAdmissionTarget(q.identity.RepoID))
					o.runtime.policy.limits.MaxTracked = 0
					fired = true
				}
			}
		}
		return nil
	}
	s.unlockControl()
	q := workerAdmit(t, o, 1)
	waitWorkerClean(t, q)
	records := accountingRecords(t, logs.text())
	if !fired || calls != 0 || len(records) != 1 || records[0]["reason"] != "acknowledgement_failed" || len(q.worker.calls.pendingObservations) != 0 {
		t.Fatalf("outer uncertainty emitted acknowledgement: %+v", records)
	}
	s.mu.Lock()
	failed := s.failed
	s.unlockControl()
	if !failed {
		t.Fatal("test did not reach real outer uncertainty")
	}
}

func TestAccountingDiagnosticsSettledRowPreservesIndependentReviewUncertainty(t *testing.T) {
	// Supplement the owned-worker tests with the historical combination the live
	// worker does not enumerate: an unknown disposition on a settled ledger row.
	_, source, draft, review := engineInvestigation(t)
	calls := 0
	o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	})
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
	call := e.Calls[0]
	call.Disposition, call.ActualMicros = "unknown", nil
	row, found, err := inventory.Find(q.id, call.ID)
	if err != nil || !found {
		t.Fatal("missing actual settled row")
	}
	for n := range snapshot.Accounting.Entries {
		entry := &snapshot.Accounting.Entries[n]
		if entry.Key == row.Key {
			entry.ReviewRequired, entry.GlobalReviewRequired = true, true
		}
	}
	observation, ok := projectAccountingObservation(call, inventory, snapshot.Accounting, q.id, snapshot.Revision)
	if !ok {
		t.Fatal("lost valid settled/unknown combination")
	}
	var logs diagnosticLog
	d := &workerDiagnostics{id: q.id, logger: slog.New(slog.NewJSONHandler(&logs, nil))}
	d.accountingObserved(observation)
	records := accountingRecords(t, logs.text())
	if len(records) != 1 || records[0]["row_state"] != "settled" || records[0]["disposition"] != "unknown" || records[0]["recorded_micros"] != float64(row.ActualMicros) || records[0]["review_required"] != true || records[0]["global_review_required"] != true {
		t.Fatalf("settlement erased uncertainty: %+v", records)
	}
	call.Disposition = "reserved"
	if _, ok := projectAccountingObservation(call, inventory, snapshot.Accounting, q.id, snapshot.Revision); ok {
		t.Fatal("inconsistent reserved/settled projection accepted")
	}
	call = e.Calls[0]
	call.Role = "PRIVATE_ROLE"
	if _, ok := projectAccountingObservation(call, inventory, snapshot.Accounting, q.id, snapshot.Revision); ok {
		t.Fatal("untrusted role projected")
	}
	if _, ok := projectAccountingObservation(e.Calls[0], generation.AccountingInventory{}, snapshot.Accounting, q.id, snapshot.Revision); ok {
		t.Fatal("unavailable inventory fabricated zero")
	}
}
