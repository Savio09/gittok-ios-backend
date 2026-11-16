package walkthrough

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

func adminReconciliationSnapshot() controlSnapshot {
	s := controlSnapshotFixture()
	s.Accounting = &controlAccountingCheckpoint{Version: 1, LedgerID: s.LedgerID, WindowID: s.Migration.WindowID, InventorySHA256: s.Migration.InventorySHA256, OwnerStartRevision: s.Revision}
	return s
}

func TestStoreAdminReconciliationProjectionOverflowAndExactAmounts(t *testing.T) {
	for _, bucket := range []string{"held_review_required", "settled_review_required", "settled_without_review"} {
		for _, overflow := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/overflow=%v", bucket, overflow), func(t *testing.T) {
				s := adminReconciliationSnapshot()
				amounts := []int64{math.MaxInt64 - 1, 1}
				if overflow {
					amounts = []int64{math.MaxInt64, 1, 2}
				}
				for n, amount := range amounts {
					row := controlAccountingObservation{Key: fmt.Sprintf("%064x", n+1), MaximumMicros: amount, ReviewRequired: bucket != "settled_without_review"}
					if bucket != "held_review_required" {
						row.Settled = true
						row.ActualMicros = amount
					}
					s.Accounting.Entries = append(s.Accounting.Entries, row)
				}
				for n, other := range []string{"held_review_required", "settled_review_required", "settled_without_review"} {
					if other == bucket {
						continue
					}
					row := controlAccountingObservation{Key: fmt.Sprintf("%064x", 100+n), MaximumMicros: 5, ReviewRequired: other != "settled_without_review"}
					if other != "held_review_required" {
						row.Settled = true
						row.ActualMicros = 3
					}
					s.Accounting.Entries = append(s.Accounting.Entries, row)
				}
				if err := validateControlAccounting(s.Accounting, s); err != nil {
					t.Fatal("fixture invalid", err)
				}
				before := cloneControlSnapshot(s)
				report := projectStoreAdminReconciliation(s)
				if report == nil {
					t.Fatal("valid report omitted")
				}
				if !reflect.DeepEqual(s, before) {
					t.Fatal("projection mutated checkpoint")
				}
				raw, err := json.Marshal(report)
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(raw, &fields); err != nil {
					t.Fatal(err)
				}
				if len(fields) != 4 || string(fields["global_review_required_rows"]) != "0" {
					t.Fatalf("unexpected report %s", raw)
				}
				for _, name := range []string{"held_review_required", "settled_review_required", "settled_without_review"} {
					var b map[string]json.RawMessage
					if err := json.Unmarshal(fields[name], &b); err != nil {
						t.Fatal(err)
					}
					amountKey := "recorded_micros"
					if name == "held_review_required" {
						amountKey = "held_maximum_micros"
					}
					if len(b) != 3 || b["rows"] == nil || b[amountKey] == nil || b["amount_overflow"] == nil {
						t.Fatalf("bucket shape %s", fields[name])
					}
					var count int
					var flag bool
					json.Unmarshal(b["rows"], &count)
					json.Unmarshal(b["amount_overflow"], &flag)
					if name != bucket {
						wantAmount := "3"
						if name == "held_review_required" {
							wantAmount = "5"
						}
						if count != 1 || flag || string(b[amountKey]) != wantAmount {
							t.Fatal("overflow contaminated independent bucket")
						}
						continue
					}
					if count != len(amounts) || flag != overflow {
						t.Fatal("lost count/overflow")
					}
					if overflow {
						if string(b[amountKey]) != "null" {
							t.Fatal("overflow not explicit null")
						}
					} else {
						var amount int64
						if err := json.Unmarshal(b[amountKey], &amount); err != nil || amount != math.MaxInt64 {
							t.Fatal("exact MaxInt64 changed")
						}
					}
				}
			})
		}
	}
	s := adminReconciliationSnapshot()
	s.Accounting.Entries = []controlAccountingObservation{{Key: strings.Repeat("a", 64), MaximumMicros: 9, Settled: true}}
	report := projectStoreAdminReconciliation(s)
	if report == nil || report.SettledWithoutReview.Rows != 1 || report.SettledWithoutReview.RecordedMicros == nil || *report.SettledWithoutReview.RecordedMicros != 0 {
		t.Fatal("zero settlement confused with absence")
	}
	*report.SettledWithoutReview.RecordedMicros = 123
	if s.Accounting.Entries[0].ActualMicros != 0 {
		t.Fatal("report aliases checkpoint")
	}
}

func TestStoreAdminReconciliationProjectionRefusalIsNotZero(t *testing.T) {
	for name, change := range map[string]func(*controlSnapshot){
		"missing":              func(s *controlSnapshot) { s.Accounting = nil },
		"snapshot-version":     func(s *controlSnapshot) { s.Version = 2 },
		"checkpoint-version":   func(s *controlSnapshot) { s.Accounting.Version = 2 },
		"owner-revision":       func(s *controlSnapshot) { s.Revision++ },
		"zero-revision":        func(s *controlSnapshot) { s.Revision = 0; s.Accounting.OwnerStartRevision = 0 },
		"ledger":               func(s *controlSnapshot) { s.Accounting.LedgerID = strings.Repeat("b", 32) },
		"window":               func(s *controlSnapshot) { s.Accounting.WindowID = "other" },
		"digest":               func(s *controlSnapshot) { s.Accounting.InventorySHA256 = "PRIVATE_DIGEST" },
		"identity":             func(s *controlSnapshot) { s.StoreID = "PRIVATE_STORE" },
		"negative":             func(s *controlSnapshot) { s.Accounting.Entries[0].ActualMicros = -1 },
		"above-maximum":        func(s *controlSnapshot) { s.Accounting.Entries[0].ActualMicros = 11 },
		"unsettled-unreviewed": func(s *controlSnapshot) { s.Accounting.Entries[0].Settled = false },
		"global-unreviewed":    func(s *controlSnapshot) { s.Accounting.Entries[0].GlobalReviewRequired = true },
		"duplicate":            func(s *controlSnapshot) { s.Accounting.Entries = append(s.Accounting.Entries, s.Accounting.Entries[0]) },
		"over-cap": func(s *controlSnapshot) {
			for n := 1; n <= maxControlRecords; n++ {
				s.Accounting.Entries = append(s.Accounting.Entries, controlAccountingObservation{Key: fmt.Sprintf("%064x", n+1), MaximumMicros: 1, Settled: true})
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := adminReconciliationSnapshot()
			s.Accounting.Entries = []controlAccountingObservation{{Key: fmt.Sprintf("%064x", 1), MaximumMicros: 10, Settled: true}}
			change(&s)
			before, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			if got := projectStoreAdminReconciliation(s); got != nil {
				t.Fatal("malformed projection invented observation")
			}
			after, err := json.Marshal(s)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("projection changed invalid input")
			}
		})
	}
}

func TestStoreAdminReconciliationFinalizerWithholdsAfterCleanupError(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprint(failed), func(t *testing.T) {
			report := projectStoreAdminReconciliation(adminReconciliationSnapshot())
			original := StoreAdminResult{LedgerID: strings.Repeat("a", 32), Revision: 8, Reconciliation: report, BackupPath: "PRIVATE_BACKUP", BackupDisposition: StoreAdminBackupVerified, Reclamation: &StoreAdminReclamation{DeletedFiles: 1}}
			result := original
			cleanup := errors.New("PRIVATE_CLOSE_ERROR")
			var err error
			if failed {
				err = cleanup
			}
			finalizeStoreAdminResult(&result, &err)
			if failed {
				if result.Reconciliation != nil || !errors.Is(err, cleanup) || !errors.Is(err, ErrStoreAdminRefused) {
					t.Fatal("cleanup error exposed report or lost cause")
				}
			} else if err != nil || result.Reconciliation != report {
				t.Fatal("successful report withheld")
			}
			result.Reconciliation = report
			if !reflect.DeepEqual(original, result) {
				t.Fatal("finalizer changed existing partial result")
			}
		})
	}
}

func TestStoreAdminReconciliationRetainsUnknownAndRestoredGlobalAttribution(t *testing.T) {
	f := reconciledOpenFixture(t)
	opened, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if err := opened.Close(); err != nil {
		t.Fatal(err)
	}
	prior := reconciledFixtureSnapshot(t, f)
	e := controlExecutionFixture()
	call := controlCallFixture()
	call.Disposition = "dispatching"
	call.PreparedSHA256 = strings.Repeat("b", 64)
	e.Calls = []controlCall{call}
	held := reconciliationReserve(t, f, e.ID, call.ID, call.MaximumMicros, false)
	prior.Executions = []controlExecution{e}
	for n, state := range []string{"cancelled", "expired"} {
		i := controlAttachedIntentFixture(e, n+1)
		i.State = state
		i.Interest = "cancelled"
		i.Terminal = i.Updated
		prior.Intents = append(prior.Intents, i)
	}
	writeReconciledFixture(t, f, prior)
	options := reclaimAdminOptions(t, f)
	options.Operation = StoreAdminReconcileControl
	options.DeclareHistoryComplete = false
	if err := f.artifacts.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.ledger.Close(); err != nil {
		t.Fatal(err)
	}
	reconcile := func(wantHeld, wantSettled, wantGlobal int) controlSnapshot {
		t.Helper()
		before := controlLedgerBytes(t, f.ledgerPath)
		old := reconciledFixtureSnapshot(t, f)
		result, err := AdministerStore(options)
		if err != nil {
			t.Fatal(err)
		}
		next := reconciledFixtureSnapshot(t, f)
		r := result.Reconciliation
		if result.Revision != old.Revision+1 || result.Revision != next.Revision || r == nil || r.HeldReviewRequired.Rows != wantHeld || r.SettledReviewRequired.Rows != wantSettled || r.SettledWithoutReview.Rows != 0 || r.GlobalReviewRequiredRows != wantGlobal {
			t.Fatalf("unexpected observation %+v", r)
		}
		if *r.HeldReviewRequired.HeldMaximumMicros != int64(wantHeld)*20 || *r.SettledReviewRequired.RecordedMicros != int64(wantSettled)*10 {
			t.Fatal("amount mismatch")
		}
		row := next.Accounting.Entries[0]
		if len(next.Accounting.Entries) != 1 || !row.ReviewRequired || row.Settled != (wantSettled == 1) || row.GlobalReviewRequired != (wantGlobal == 1) || !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
			t.Fatal("report disagrees with acknowledged reducer or changed ledger")
		}
		return next
	}
	first := reconcile(1, 0, 0)
	if first.Executions[0].Calls[0].Disposition != "unknown" || first.Executions[0].Calls[0].ActualMicros != nil || first.Intents[0].State != "cancelled" || first.Intents[1].State != "expired" {
		t.Fatal("reconciliation erased uncertainty or rewrote terminal receipt")
	}
	ledger, err := generation.OpenLedger(f.ledgerPath, generation.LedgerLimits{WindowID: options.WindowID, MaxWindowMicros: options.MaxWindowMicros, MaxReservations: options.MaxReservations}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Settle(held, 10); err != nil {
		t.Fatal(err)
	}
	if err := ledger.Close(); err != nil {
		t.Fatal(err)
	}
	settled := reconcile(0, 1, 0)
	if settled.Executions[0].Calls[0].Disposition != "unknown" || settled.Executions[0].Calls[0].ActualMicros != nil {
		t.Fatal("late ledger settlement fabricated verified call")
	}
	retained := settled.Executions
	settled.Executions = nil
	settled.Intents = nil
	writeReconciledFixture(t, f, settled)
	global := reconcile(0, 1, 1)
	global.Executions = retained
	writeReconciledFixture(t, f, global)
	reconcile(0, 1, 1)
	reconcile(0, 1, 1)
	// A structurally valid but contradictory checkpoint must be refused without
	// exposing a report, even though it preserves valid row-level scalar types.
	bad := reconciledFixtureSnapshot(t, f)
	bad.Accounting.Entries[0].MaximumMicros++
	writeReconciledFixture(t, f, bad)
	before := controlLedgerBytes(t, f.ledgerPath)
	result, err := AdministerStore(options)
	if err == nil || result.Reconciliation != nil || !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("contradictory checkpoint reported financial observation")
	}
}
