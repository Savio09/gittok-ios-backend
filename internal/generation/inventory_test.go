package generation

import (
	"bytes"
	"errors"
	"os"
	"testing"
)

func TestInventoryReadsSettledAndUnknownChargesWithoutMutation(t *testing.T) {
	path, _, ledger := ledgerFixture(t, 100)
	unsettled, err := ledger.Reserve("legacy-job", "responses-v1-1", 40)
	if err != nil {
		t.Fatal(err)
	}
	settled, err := ledger.Reserve("other-job", "responses-v1-1", 30)
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Settle(settled, 12); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	if inventory.LedgerID() == "" || inventory.Digest() == "" || len(inventory.Entries()) != 2 {
		t.Fatalf("incomplete inventory: %+v", inventory)
	}
	found, ok, err := inventory.Find(unsettled.JobID, unsettled.CallID)
	if err != nil || !ok || found.Settled || found.MaximumMicros != 40 || found.ActualMicros != 0 {
		t.Fatalf("unknown disposition lost: %+v %v %v", found, ok, err)
	}
	found, ok, err = inventory.Find(settled.JobID, settled.CallID)
	if err != nil || !ok || !found.Settled || found.ActualMicros != 12 {
		t.Fatalf("settled disposition lost: %+v %v %v", found, ok, err)
	}
	if _, ok, err := inventory.Find("missing", "responses-v1-1"); err != nil || ok {
		t.Fatalf("absent call: %v %v", ok, err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("read-only inventory rewrote accounting")
	}
	// Callers can retain/mutate their snapshot without changing ledger ownership.
	inventory.Entries()[0].MaximumMicros = 99
	unchanged, foundOriginal, err := inventory.Find(unsettled.JobID, unsettled.CallID)
	if err != nil || !foundOriginal || unchanged.MaximumMicros != 40 {
		t.Fatal("caller mutation changed the same inventory observation")
	}
	again, err := ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	if again.Digest() != inventory.Digest() || again.Entries()[0].MaximumMicros == 99 {
		t.Fatal("inventory aliases ledger state")
	}
	if _, err := ledger.Reserve("later", "responses-v1-1", 10); err != nil {
		t.Fatal(err)
	}
	changed, err := ledger.Inventory()
	if err != nil || changed.Digest() == again.Digest() || len(changed.Entries()) != 3 {
		t.Fatalf("snapshot didn't reflect accounting change: %v", err)
	}
}

func TestInventoryFailureNeverReturnsEmptySuccess(t *testing.T) {
	for _, mode := range []string{"closed", "missing", "modified"} {
		t.Run(mode, func(t *testing.T) {
			path, _, ledger := ledgerFixture(t, 100)
			if _, err := ledger.Reserve("job", "writer", 20); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "closed":
				_ = ledger.Close()
			case "missing":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "modified":
				b, _ := os.ReadFile(path)
				b = bytes.Replace(b, []byte(`"maximum_micros":20`), []byte(`"maximum_micros":21`), 1)
				if err := os.WriteFile(path, b, 0600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := ledger.Inventory()
			if !errors.Is(err, ErrLedgerUnavailable) || got.LedgerID() != "" || len(got.Entries()) != 0 {
				t.Fatalf("unsafe inventory: %+v %v", got, err)
			}
		})
	}
}

func TestInventoryLookupRejectsMalformedIdentities(t *testing.T) {
	_, _, ledger := ledgerFixture(t, 100)
	inventory, err := ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	for _, ids := range [][2]string{{"", "writer"}, {"job", ""}, {"job\x00other", "writer"}, {"job", "\n"}} {
		if _, _, err := inventory.Find(ids[0], ids[1]); !errors.Is(err, ErrInvalidReservation) {
			t.Fatalf("accepted malformed identity: %v", err)
		}
	}
}

func TestUninitializedInventoryIsNotEvidenceOfAbsentCall(t *testing.T) {
	var inventory AccountingInventory
	if _, _, err := inventory.Find("job", "writer"); !errors.Is(err, ErrLedgerUnavailable) {
		t.Fatalf("unverified absence accepted: %v", err)
	}
	_, _, ledger := ledgerFixture(t, 100)
	valid, err := ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := valid.Find("job", "writer"); found || err != nil {
		t.Fatalf("valid empty inventory rejected: %v %v", found, err)
	}
}
