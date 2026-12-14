package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/walkthrough"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func assertReconciliationJSON(t *testing.T, report map[string]any, heldRows int, held int64, reviewedRows int, reviewed int64, settledRows int, settled int64, global int) {
	t.Helper()
	if len(report) != 4 || report["global_review_required_rows"] != json.Number(fmt.Sprint(global)) {
		t.Fatalf("unexpected report fields: %+v", report)
	}
	for _, tc := range []struct {
		name, amount string
		rows         int
		value        int64
	}{
		{"held_review_required", "held_maximum_micros", heldRows, held},
		{"settled_review_required", "recorded_micros", reviewedRows, reviewed},
		{"settled_without_review", "recorded_micros", settledRows, settled},
	} {
		b, ok := report[tc.name].(map[string]any)
		if !ok || len(b) != 3 || b["rows"] != json.Number(fmt.Sprint(tc.rows)) || b[tc.amount] != json.Number(fmt.Sprint(tc.value)) || b["amount_overflow"] != false {
			t.Fatalf("unexpected bucket %s: %+v", tc.name, b)
		}
	}
}

func TestCommandReconciliationHistoricalRowsDeliveryAndRefusals(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	artifacts, backup := filepath.Join(dir, "PRIVATE_artifacts"), t.TempDir()
	if err := os.Chmod(backup, 0700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{artifacts} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	ledgerPath, controlPath := filepath.Join(dir, "PRIVATE_ledger"), filepath.Join(dir, "PRIVATE_control")
	limits := generation.LedgerLimits{WindowID: "PRIVATE_WINDOW", MaxWindowMicros: 1000, MaxReservations: 32}
	if err := generation.InitializeLedger(ledgerPath, limits, limits.WindowID); err != nil {
		t.Fatal(err)
	}
	openLedger := func() *generation.Ledger {
		t.Helper()
		l, err := generation.OpenLedger(ledgerPath, limits, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	ledger := openLedger()
	inv, err := ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	var late generation.Reservation
	for n, row := range []struct {
		maximum, actual int64
		settled         bool
	}{{30, 0, false}, {40, 0, false}, {20, 7, true}, {10, 0, true}} {
		r, err := ledger.Reserve(fmt.Sprintf("PRIVATE_JOB_%d", n), "PRIVATE_CALL", row.maximum)
		if err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			late = r
		}
		if row.settled {
			if err := ledger.Settle(r, row.actual); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := ledger.Close(); err != nil {
		t.Fatal(err)
	}
	options := walkthrough.StoreAdminOptions{Operation: walkthrough.StoreAdminInitArtifacts, LedgerPath: ledgerPath, ArtifactDirectory: artifacts, ExpectedLedgerID: inv.LedgerID(), WindowID: limits.WindowID, MaxWindowMicros: 1000, MaxReservations: 32, DeclareNew: true}
	initialized, err := walkthrough.AdministerStore(options)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(controlPath, []byte(`{"version":2,"records":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(controlPath+".lock", nil, 0600); err != nil {
		t.Fatal(err)
	}
	options.Operation = walkthrough.StoreAdminMigrateLegacy
	options.DeclareNew = false
	options.ExpectedArtifactID = initialized.ArtifactID
	options.ControlPath = controlPath
	options.BackupDirectory = backup
	options.FailureCooldown = time.Minute
	migrated, err := walkthrough.AdministerStore(options)
	if err != nil || migrated.Reconciliation != nil {
		t.Fatalf("migration result: %+v %v", migrated, err)
	}
	args := []string{"-operation", "reconcile-control", "-ledger", ledgerPath, "-ledger-id", inv.LedgerID(), "-window", limits.WindowID, "-budget-micros", "1000", "-reservations", "32", "-artifacts", artifacts, "-control", controlPath, "-artifact-id", initialized.ArtifactID}
	ledgerBytes := func() []byte {
		t.Helper()
		a, err := os.ReadFile(ledgerPath)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(ledgerPath + ".lock")
		if err != nil {
			t.Fatal(err)
		}
		return append(append(a, 0), b...)
	}
	revision := func() uint64 {
		t.Helper()
		raw, err := os.ReadFile(controlPath)
		if err != nil {
			t.Fatal(err)
		}
		var e struct {
			Snapshot struct {
				Revision uint64 `json:"revision"`
			} `json:"snapshot"`
		}
		if err := json.Unmarshal(raw, &e); err != nil {
			t.Fatal(err)
		}
		return e.Snapshot.Revision
	}
	decode := func(raw []byte) map[string]any {
		t.Helper()
		var r map[string]any
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if err := d.Decode(&r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	invoke := func(heldRows int, held int64, reviewedRows int, reviewed int64) {
		t.Helper()
		before, rev := ledgerBytes(), revision()
		var out, errs bytes.Buffer
		if code := run(args, &out, &errs); code != 0 {
			t.Fatalf("reconcile=%d %s", code, &errs)
		}
		r := decode(out.Bytes())
		digest, validDigest := r["inventory_sha256"].(string)
		if !validDigest || len(digest) != 64 || len(r) != 7 || r["status"] != "acknowledged" || r["ledger_id"] != inv.LedgerID() || r["artifact_id"] != initialized.ArtifactID || r["control_id"] != migrated.ControlID || r["revision"] != json.Number(fmt.Sprint(rev+1)) || revision() != rev+1 {
			t.Fatalf("invalid acknowledgement %+v", r)
		}
		report, ok := r["reconciliation"].(map[string]any)
		if !ok {
			t.Fatal("missing report")
		}
		assertReconciliationJSON(t, report, heldRows, held, reviewedRows, reviewed, 2, 7, 2)
		if strings.Contains(out.String()+errs.String(), "PRIVATE_") || !bytes.Equal(before, ledgerBytes()) {
			t.Fatal("private evidence leaked or ledger changed")
		}
	}
	invoke(2, 70, 0, 0)
	// A later settlement changes the ledger in fixture setup only; reconciliation
	// must retain the existing review obligation and never settle on its own.
	ledger = openLedger()
	if err := ledger.Settle(late, 11); err != nil {
		t.Fatal(err)
	}
	if err := ledger.Close(); err != nil {
		t.Fatal(err)
	}
	invoke(1, 30, 1, 11)
	invoke(1, 30, 1, 11)
	before, rev := ledgerBytes(), revision()
	writer := &reconciliationBlockedWriter{entered: make(chan struct{}), release: make(chan struct{})}
	unblock := sync.OnceFunc(func() { close(writer.release) })
	defer unblock()
	done := make(chan int, 1)
	var errs bytes.Buffer
	go func() { done <- run(args, writer, &errs) }()
	select {
	case <-writer.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("writer not reached")
	}
	// Inspect opens/closes the actual ledger and artifact owners without another
	// reconciliation. The control lock is separately acquired without creation.
	inspect := options
	inspect.Operation = walkthrough.StoreAdminInspectArtifacts
	inspect.ExpectedArtifactID = ""
	inspect.ControlPath = ""
	inspect.BackupDirectory = ""
	inspect.FailureCooldown = 0
	if _, err := walkthrough.AdministerStore(inspect); err != nil {
		t.Fatalf("output retained dependency owners: %v", err)
	}
	lock, err := os.OpenFile(controlPath+".lock", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		t.Fatal("output retained control owner", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if revision() != rev+1 || !bytes.Equal(before, ledgerBytes()) {
		t.Fatal("blocked output changed acknowledgement")
	}
	unblock()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("writer release code=%d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("writer did not return")
	}
	report := decode(writer.Bytes())["reconciliation"].(map[string]any)
	assertReconciliationJSON(t, report, 1, 30, 1, 11, 2, 7, 2)
	rev = revision()
	if code := run(args, reclaimFailedWriter{}, &errs); code != 1 || revision() != rev+1 || !bytes.Equal(before, ledgerBytes()) {
		t.Fatal("output failure changed committed result or ledger")
	}
	for _, kind := range []string{"wrong-identity", "pending"} {
		t.Run(kind, func(t *testing.T) {
			refused := append([]string{}, args...)
			if kind == "wrong-identity" {
				for n := range refused {
					if refused[n] == inv.LedgerID() {
						refused[n] = strings.Repeat("f", 32)
					}
				}
			} else {
				if err := os.WriteFile(controlPath+".pending", []byte("PRIVATE_PENDING"), 0600); err != nil {
					t.Fatal(err)
				}
				defer os.Remove(controlPath + ".pending")
			}
			var out, errs bytes.Buffer
			rev := revision()
			if code := run(refused, &out, &errs); code != 1 {
				t.Fatalf("refusal=%d", code)
			}
			r := decode(out.Bytes())
			if r["status"] != "refused" || r["reconciliation"] != nil || strings.Contains(out.String()+errs.String(), "PRIVATE_") || !strings.Contains(errs.String(), "Store operation refused;") || revision() != rev || !bytes.Equal(before, ledgerBytes()) {
				t.Fatal("refusal exposed report or changed storage")
			}
		})
	}
}

type reconciliationBlockedWriter struct {
	bytes.Buffer
	entered, release chan struct{}
}

func (w *reconciliationBlockedWriter) Write(p []byte) (int, error) {
	close(w.entered)
	<-w.release
	return w.Buffer.Write(p)
}
