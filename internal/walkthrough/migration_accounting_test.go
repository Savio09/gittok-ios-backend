package walkthrough

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

func TestLegacyAccountingInventory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ledger.json")
	limits := generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: "test"}
	if err := generation.InitializeLedger(path, limits, "test"); err != nil {
		t.Fatal(err)
	}
	ledger, err := generation.OpenLedger(path, limits, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	jobID := strings.Repeat("a", 32)
	otherID := strings.Repeat("b", 32)
	identity := Identity{RepoID: 42, Owner: "o", Name: "r", Commit: strings.Repeat("c", 40)}
	reserve := func(job, call string, settled bool) {
		r, err := ledger.Reserve(job, call, 10)
		if err != nil {
			t.Fatal(err)
		}
		if settled {
			if err := ledger.Settle(r, 5); err != nil {
				t.Fatal(err)
			}
		}
	}
	reserve(jobID, "responses-v1-1", false)
	reserve(jobID, "responses-v1-16", false)
	reserve(otherID, "responses-v1-2", true)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"failed", "ready", "cancelled", "interrupted", "unavailable", "queued"} {
		t.Run(state, func(t *testing.T) {
			audit, err := mapLegacyAccounting(inventory, []journalRecord{{ID: jobID, State: state, Identity: identity}})
			if err != nil {
				t.Fatal(err)
			}
			if audit.LedgerID != inventory.LedgerID() || audit.WindowID != inventory.WindowID() || audit.InventorySHA256 != inventory.Digest() {
				t.Fatal("lost inventory binding")
			}
			if len(audit.UnmappedKeys) != 0 || len(audit.Sources) != 1 || audit.Sources[0].Identity != (stableSourceIdentity{42, identity.Commit}) || len(audit.Sources[0].Keys) != 2 {
				t.Fatalf("wrong barriers: %+v", audit)
			}
		})
	}
	audit, err := mapLegacyAccounting(inventory, nil)
	if err != nil || len(audit.UnmappedKeys) != 2 || len(audit.Sources) != 0 {
		t.Fatalf("evicted receipts did not globally block: %+v, %v", audit, err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("migration modified ledger")
	}
	// Unknown historical call schemes cannot become absence of uncertainty.
	reserve(jobID, "responses-v1-17", false)
	inventory, _ = ledger.Inventory()
	audit, err = mapLegacyAccounting(inventory, []journalRecord{{ID: jobID, Identity: identity}})
	if err != nil || len(audit.UnmappedKeys) != 1 || len(audit.Sources) != 1 {
		t.Fatalf("unsupported ordinal: %+v, %v", audit, err)
	}
	// Aliases and independent receipt ownership do not split a source barrier.
	reserve(otherID, "responses-v1-1", false)
	thirdID := strings.Repeat("d", 32)
	reserve(thirdID, "responses-v1-1", false)
	inventory, err = ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	renamed := identity
	renamed.Owner, renamed.Name = "new", "slug"
	otherCommit := identity
	otherCommit.Commit = strings.Repeat("e", 40)
	records := []journalRecord{{ID: jobID, Identity: identity}, {ID: otherID, OwnerID: "other", Identity: renamed}, {ID: thirdID, Identity: otherCommit}}
	audit, err = mapLegacyAccounting(inventory, records)
	if err != nil || len(audit.Sources) != 2 || len(audit.Sources[0].Keys) != 3 || len(audit.Sources[1].Keys) != 1 {
		t.Fatalf("source identity grouping: %+v %v", audit, err)
	}
	records[0], records[2] = records[2], records[0]
	reordered, err := mapLegacyAccounting(inventory, records)
	if err != nil || !reflect.DeepEqual(audit, reordered) {
		t.Fatalf("migration order changed barriers: %+v %v", reordered, err)
	}
}

func TestLegacyAccountingRejectsInvalidInputs(t *testing.T) {
	if _, err := mapLegacyAccounting(generation.AccountingInventory{}, nil); err == nil {
		t.Fatal("zero inventory accepted")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ledger.json")
	limits := generation.LedgerLimits{MaxWindowMicros: 1000, WindowID: "test"}
	if err := generation.InitializeLedger(path, limits, "test"); err != nil {
		t.Fatal(err)
	}
	ledger, err := generation.OpenLedger(path, limits, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	inventory, err := ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	audit, err := mapLegacyAccounting(inventory, nil)
	if err != nil || len(audit.UnmappedKeys)+len(audit.Sources) != 0 {
		t.Fatalf("valid empty inventory: %+v %v", audit, err)
	}
	valid := journalRecord{ID: strings.Repeat("a", 32), Identity: Identity{RepoID: 1, Owner: "o", Name: "r", Commit: strings.Repeat("b", 40)}}
	invalid := valid
	invalid.Identity.RepoID = 0
	for _, records := range [][]journalRecord{{valid, valid}, {invalid}, {{ID: "bad", Identity: valid.Identity}}, make([]journalRecord, 129)} {
		if _, err := mapLegacyAccounting(inventory, records); err == nil {
			t.Fatal("invalid/ambiguous receipts accepted")
		}
	}
}
