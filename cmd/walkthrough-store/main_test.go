package main

import (
	"bytes"
	"encoding/json"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCommandExplicitFlagsRejectBeforeMutation(t *testing.T) {
	for _, args := range [][]string{
		nil, {"-operation", "inspect-artifacts", "-operation", "init-artifacts"}, {"-operation=inspect-artifacts", "-operation=inspect-artifacts"},
		{"-operation", "inspect-artifacts", "positional"}, {"-operation", "inspect-artifacts", "-declare-new=false"},
		{"-operation", "migrate-legacy", "-legacy", "/private/secret"}, {"-unknown", "/private/secret"},
	} {
		var out, errs bytes.Buffer
		if run(args, &out, &errs) == 0 {
			t.Fatalf("accepted %v", args)
		}
		if strings.Contains(out.String()+errs.String(), "/private/secret") {
			t.Fatal("raw argument leaked")
		}
	}
}
func TestCommandTemporaryStoreVertical(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	artifacts := filepath.Join(dir, "artifacts")
	if err := os.Mkdir(artifacts, 0700); err != nil {
		t.Fatal(err)
	}
	ledgerPath := filepath.Join(dir, "ledger.json")
	limits := generation.LedgerLimits{WindowID: "cli-test", MaxWindowMicros: 100, MaxReservations: 32}
	if err := generation.InitializeLedger(ledgerPath, limits, limits.WindowID); err != nil {
		t.Fatal(err)
	}
	ledger, err := generation.OpenLedger(ledgerPath, limits, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	if err = ledger.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	common := []string{"-ledger", ledgerPath, "-ledger-id", inv.LedgerID(), "-window", limits.WindowID, "-budget-micros", "100", "-reservations", "32", "-artifacts", artifacts}
	invoke := func(extra ...string) map[string]any {
		t.Helper()
		var out, errs bytes.Buffer
		args := append(append([]string{}, common...), extra...)
		if code := run(args, &out, &errs); code != 0 {
			t.Fatalf("code %d %s %s", code, &out, &errs)
		}
		var result map[string]any
		decoder := json.NewDecoder(bytes.NewReader(out.Bytes()))
		decoder.UseNumber()
		if err := decoder.Decode(&result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	created := invoke("-operation", "init-artifacts", "-declare-new")
	inspected := invoke("-operation", "inspect-artifacts")
	if created["artifact_id"] != inspected["artifact_id"] {
		t.Fatal("identity changed")
	}
	control := filepath.Join(dir, "control.json")
	initialized := invoke("-operation", "init-control", "-declare-new", "-artifact-id", created["artifact_id"].(string), "-control", control)
	reconciled := invoke("-operation", "reconcile-control", "-artifact-id", created["artifact_id"].(string), "-control", control)
	if initialized["control_id"] != reconciled["control_id"] || reconciled["revision"].(json.Number).String() != "2" || initialized["revision"].(json.Number).String() != "1" {
		t.Fatal("reconcile missing")
	}
	for _, result := range []map[string]any{created, inspected, initialized} {
		if _, exists := result["reconciliation"]; exists {
			t.Fatal("non-reconcile operation included financial report")
		}
	}
	report, ok := reconciled["reconciliation"].(map[string]any)
	if !ok {
		t.Fatal("acknowledged reconciliation missing report")
	}
	assertReconciliationJSON(t, report, 0, 0, 0, 0, 0, 0, 0)
	var persisted struct {
		Snapshot struct {
			Revision uint64 `json:"revision"`
		} `json:"snapshot"`
	}
	if data, err := os.ReadFile(control); err != nil {
		t.Fatal(err)
	} else if err := json.Unmarshal(data, &persisted); err != nil || persisted.Snapshot.Revision != 2 {
		t.Fatal("report revision differs from acknowledged control")
	}
	after, err := os.ReadFile(ledgerPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("ledger changed")
	}
}

func TestCommandRejectsSuppliedIrrelevantZeroAndDuplicates(t *testing.T) {
	base := []string{"-operation", "inspect-artifacts", "-ledger", "/example/ledger", "-ledger-id", strings.Repeat("a", 32), "-window", "test", "-budget-micros", "10", "-reservations", "1", "-artifacts", "/example/artifacts"}
	for _, extra := range [][]string{{"-failure-cooldown=0s"}, {"-declare-new=false"}, {"-control="}, {"-artifact-id="}, {"-backup-directory="}, {"-reservations=1"}, {"-ledger=/example/ledger"}, {"trailing"}} {
		args := append(append([]string{}, base...), extra...)
		if _, err := parseOptions(args); err == nil {
			t.Fatalf("accepted supplied option %v", extra)
		}
	}
}

func TestCommandAcknowledgesLegacyWithoutChangingLedger(t *testing.T) {
	dir := t.TempDir()
	backup := t.TempDir()
	os.Chmod(dir, 0700)
	os.Chmod(backup, 0700)
	artifacts := filepath.Join(dir, "artifacts")
	if err := os.Mkdir(artifacts, 0700); err != nil {
		t.Fatal(err)
	}
	ledgerPath := filepath.Join(dir, "ledger.json")
	limits := generation.LedgerLimits{WindowID: "ack-cli", MaxWindowMicros: 100, MaxReservations: 32}
	if err := generation.InitializeLedger(ledgerPath, limits, limits.WindowID); err != nil {
		t.Fatal(err)
	}
	ledger, err := generation.OpenLedger(ledgerPath, limits, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ledger.Reserve("lost-job", "responses-v1-1", 20); err != nil {
		t.Fatal(err)
	}
	inv, err := ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	if err = ledger.Close(); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	common := []string{"-ledger", ledgerPath, "-ledger-id", inv.LedgerID(), "-window", limits.WindowID, "-budget-micros", "100", "-reservations", "32", "-artifacts", artifacts}
	invoke := func(extra ...string) map[string]any {
		t.Helper()
		var out, errs bytes.Buffer
		if status := run(append(append([]string{}, common...), extra...), &out, &errs); status != 0 {
			t.Fatalf("status %d: %s %s", status, out.String(), errs.String())
		}
		var result map[string]any
		d := json.NewDecoder(&out)
		d.UseNumber()
		if err := d.Decode(&result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	created := invoke("-operation", "init-artifacts", "-declare-new")
	control := filepath.Join(dir, "jobs.json")
	if err = os.WriteFile(control, []byte(`{"version":2,"records":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(control+".lock", nil, 0600); err != nil {
		t.Fatal(err)
	}
	extra := []string{"-control", control, "-artifact-id", created["artifact_id"].(string)}
	migrated := invoke(append(append([]string{}, extra...), "-operation", "migrate-legacy", "-backup-directory", backup, "-failure-cooldown", "1m")...)
	acknowledgment := append(append([]string{}, extra...), "-operation", "acknowledge-legacy", "-control-id", migrated["control_id"].(string), "-expected-revision", migrated["revision"].(json.Number).String(), "-inventory-sha256", inv.Digest(), "-operator", "test-operator", "-reason", "Retain old unknown costs and allow new requests", "-backup-directory", backup, "-acknowledge-unknown-costs")
	// The explicit declaration is required; an otherwise complete command is refused.
	if _, err = parseOptions(append(append([]string{}, common...), acknowledgment[:len(acknowledgment)-1]...)); err == nil {
		t.Fatal("missing explicit acknowledgment accepted")
	}
	result := invoke(acknowledgment...)
	if result["legacy_acknowledged_rows"] != json.Number("1") || result["inventory_sha256"] != inv.Digest() || result["backup_disposition"] != "verified" {
		t.Fatal("missing verified backup")
	}
	reconciled := invoke(append(append([]string{}, extra...), "-operation", "reconcile-control")...)
	report := reconciled["reconciliation"].(map[string]any)
	assertReconciliationJSON(t, report, 1, 20, 0, 0, 0, 0, 1)
	after, err := os.ReadFile(ledgerPath)
	if err != nil || !bytes.Equal(original, after) {
		t.Fatal("acknowledgment changed ledger")
	}
}
