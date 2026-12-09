package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/walkthrough"
)

func TestCommandReclaimDeletesOnlyOldUnreferencedBytes(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	artifacts := filepath.Join(dir, "artifacts")
	if err := os.Mkdir(artifacts, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ledger")
	limits := generation.LedgerLimits{WindowID: "reclaim-cli", MaxWindowMicros: 100, MaxReservations: 32}
	if err := generation.InitializeLedger(path, limits, limits.WindowID); err != nil {
		t.Fatal(err)
	}
	ledger, err := generation.OpenLedger(path, limits, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Close(); err != nil {
		t.Fatal(err)
	}
	options := walkthrough.StoreAdminOptions{Operation: walkthrough.StoreAdminInitArtifacts, LedgerPath: path, ArtifactDirectory: artifacts, ExpectedLedgerID: inv.LedgerID(), WindowID: limits.WindowID, MaxWindowMicros: 100, MaxReservations: 32, DeclareNew: true}
	result, err := walkthrough.AdministerStore(options)
	if err != nil {
		t.Fatal(err)
	}
	options.Operation = walkthrough.StoreAdminInitControl
	options.ControlPath = filepath.Join(dir, "control")
	options.ExpectedArtifactID = result.ArtifactID
	if _, err := walkthrough.AdministerStore(options); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(artifacts, strings.Repeat("a", 32)+".pending")
	recent := filepath.Join(artifacts, strings.Repeat("b", 32)+".json")
	for _, p := range []string{old, recent} {
		if err := os.WriteFile(p, []byte("unaccepted partial bytes"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	aged := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(old, aged, aged); err != nil {
		t.Fatal(err)
	}
	args := []string{"-operation", "reclaim-artifacts", "-ledger", path, "-ledger-id", inv.LedgerID(), "-window", limits.WindowID, "-budget-micros", "100", "-reservations", "32", "-artifacts", artifacts, "-control", options.ControlPath, "-artifact-id", result.ArtifactID, "-declare-history-complete"}
	var out, errs bytes.Buffer
	if code := run(args, &out, &errs); code != 0 {
		t.Fatalf("reclaim code=%d output=%s error=%s", code, &out, &errs)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("old debris retained", err)
	}
	if raw, err := os.ReadFile(recent); err != nil || string(raw) != "unaccepted partial bytes" {
		t.Fatal("recent evidence removed", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("accounting changed")
	}
	var response map[string]any
	if err := json.Unmarshal(out.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if _, exists := response["reconciliation"]; exists {
		t.Fatal("reclamation emitted reconciliation observation")
	}
	if response["status"] != "acknowledged" {
		t.Fatal("missing acknowledgement")
	}
	counts, ok := response["reclamation"].(map[string]any)
	if !ok || counts["deleted_files"] != float64(1) || counts["retained_files"] != float64(1) || counts["detached_executions"] != float64(0) {
		t.Fatalf("bad bounded counts %v", counts)
	}
	if strings.Contains(out.String(), old) || strings.Contains(out.String(), "unaccepted") {
		t.Fatal("result leaked artifact content/path")
	}
	// Encoding can fail after durable effects: nonzero is promised, rollback is not.
	if err := os.WriteFile(old, []byte("new old debris"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(old, aged, aged); err != nil {
		t.Fatal(err)
	}
	if code := run(args, reclaimFailedWriter{}, &errs); code == 0 {
		t.Fatal("output failure reported success")
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("output failure falsely rolled back acknowledged cleanup")
	}
	refused := append([]string{}, args...)
	for n := range refused {
		if refused[n] == result.ArtifactID {
			refused[n] = strings.Repeat("f", 32)
		}
	}
	out.Reset()
	errs.Reset()
	if code := run(refused, &out, &errs); code != 1 {
		t.Fatalf("refused exit %d", code)
	}
	if !strings.Contains(errs.String(), "Cleanup") || !strings.Contains(errs.String(), "may be partial") || strings.Contains(errs.String(), artifacts) {
		t.Fatal("unsafe/rollback-like refusal diagnostic")
	}
}

func TestCommandReclaimRequiresExactDeclaration(t *testing.T) {
	base := []string{"-operation", "reclaim-artifacts", "-ledger", "/example/ledger", "-ledger-id", strings.Repeat("a", 32), "-window", "test", "-budget-micros", "10", "-reservations", "1", "-artifacts", "/example/artifacts", "-control", "/example/control", "-artifact-id", strings.Repeat("b", 32)}
	if _, err := parseOptions(append(append([]string{}, base...), "-declare-history-complete")); err != nil {
		t.Fatal("explicit reclaim contract unavailable", err)
	}
	for _, extra := range [][]string{nil, {"-declare-history-complete=false"}, {"-declare-history-complete", "-declare-history-complete"}, {"-declare-history-complete", "-declare-new=false"}, {"-declare-history-complete", "-cutoff=now"}, {"-declare-history-complete", "-backup-directory="}} {
		if _, err := parseOptions(append(append([]string{}, base...), extra...)); err == nil {
			t.Fatalf("accepted ambiguous reclaim flags %v", extra)
		}
	}
}

type reclaimFailedWriter struct{}

func (reclaimFailedWriter) Write([]byte) (int, error) {
	return 0, errors.New("injected output failure")
}

func TestCommandReclaimDeclarationIsIrrelevantToOtherOperations(t *testing.T) {
	for _, operation := range []string{"inspect-artifacts", "init-artifacts", "init-control", "reconcile-control", "migrate-legacy"} {
		args := []string{"-operation", operation, "-ledger", "/example/ledger", "-ledger-id", strings.Repeat("a", 32), "-window", "test", "-budget-micros", "10", "-reservations", "1", "-artifacts", "/example/artifacts", "-declare-history-complete=false"}
		if _, err := parseOptions(args); err == nil {
			t.Fatalf("accepted reclaim declaration for %s", operation)
		}
	}
}
