package walkthrough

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
)

func adminFixture(t *testing.T) StoreAdminOptions {
	t.Helper()
	f := controlOwners(t)
	inv, err := f.ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	var marker artifactStoreMarker
	if err = json.Unmarshal(f.artifacts.marker, &marker); err != nil {
		t.Fatal(err)
	}
	if err = f.artifacts.Close(); err != nil {
		t.Fatal(err)
	}
	if err = f.ledger.Close(); err != nil {
		t.Fatal(err)
	}
	return StoreAdminOptions{Operation: StoreAdminInitControl, LedgerPath: f.ledgerPath, ArtifactDirectory: f.artifactPath, ControlPath: f.path, ExpectedLedgerID: inv.LedgerID(), ExpectedArtifactID: marker.StoreID, WindowID: ".control-test", MaxWindowMicros: 10000, MaxReservations: 1024, DeclareNew: true}
}
func TestStoreAdminExplicitInitializeReconcileAndLedgerPreservation(t *testing.T) {
	o := adminFixture(t)
	before := controlLedgerBytes(t, o.LedgerPath)
	result, err := AdministerStore(o)
	if err != nil {
		t.Fatal(err)
	}
	if result.ControlID == "" || result.Revision != 1 || result.ArtifactID != o.ExpectedArtifactID || result.LedgerID != o.ExpectedLedgerID {
		t.Fatalf("result %+v", result)
	}
	if _, err = AdministerStore(o); err == nil {
		t.Fatal("reinitialized")
	}
	o.Operation = StoreAdminReconcileControl
	o.DeclareNew = false
	next, err := AdministerStore(o)
	if err != nil {
		t.Fatal(err)
	}
	if next.ControlID != result.ControlID || next.Revision <= result.Revision {
		t.Fatal("not acknowledged reconciliation")
	}
	if !bytes.Equal(before, controlLedgerBytes(t, o.LedgerPath)) {
		t.Fatal("ledger changed")
	}
}
func TestStoreAdminInvalidOptionsNeverCreateControl(t *testing.T) {
	mutations := map[string]func(*StoreAdminOptions){
		"operation":           func(o *StoreAdminOptions) { o.Operation = "unknown" },
		"declaration":         func(o *StoreAdminOptions) { o.DeclareNew = false },
		"ledger-id":           func(o *StoreAdminOptions) { o.ExpectedLedgerID = strings.Repeat("f", 32) },
		"artifact-id":         func(o *StoreAdminOptions) { o.ExpectedArtifactID = strings.Repeat("f", 32) },
		"missing-artifact-id": func(o *StoreAdminOptions) { o.ExpectedArtifactID = "" },
		"window":              func(o *StoreAdminOptions) { o.WindowID = "wrong" },
		"ceiling":             func(o *StoreAdminOptions) { o.MaxWindowMicros++ },
		"reservations":        func(o *StoreAdminOptions) { o.MaxReservations = 0 },
		"irrelevant":          func(o *StoreAdminOptions) { o.FailureCooldown = time.Minute },
		"collision":           func(o *StoreAdminOptions) { o.ControlPath = o.LedgerPath + ".lock" },
		"artifact-marker":     func(o *StoreAdminOptions) { o.ControlPath = filepath.Join(o.ArtifactDirectory, "store.lock") },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			o := adminFixture(t)
			path := o.ControlPath
			before := controlLedgerBytes(t, o.LedgerPath)
			mutate(&o)
			if _, err := AdministerStore(o); err == nil {
				t.Fatal("accepted invalid options")
			}
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("created control")
			}
			if !bytes.Equal(before, controlLedgerBytes(t, o.LedgerPath)) {
				t.Fatal("ledger changed")
			}
		})
	}
}
func TestStoreAdminArtifactPartialSetupAndExplicitContinuation(t *testing.T) {
	o := adminFixture(t)
	o.ArtifactDirectory = t.TempDir()
	if err := os.Chmod(o.ArtifactDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	controlPath := o.ControlPath
	o.ControlPath = ""
	o.ExpectedArtifactID = ""
	o.Operation = StoreAdminInitArtifacts
	r, err := AdministerStore(o)
	if err != nil {
		t.Fatal(err)
	}
	if r.ArtifactID == "" {
		t.Fatal("missing identity")
	}
	if _, err = AdministerStore(o); err == nil {
		t.Fatal("reinitialized artifacts")
	}
	o.Operation = StoreAdminInspectArtifacts
	o.DeclareNew = false
	inspected, err := AdministerStore(o)
	if err != nil || inspected.ArtifactID != r.ArtifactID {
		t.Fatalf("inspect %+v %v", inspected, err)
	}
	o.Operation = StoreAdminInitControl
	o.ControlPath = controlPath
	o.DeclareNew = true
	o.ExpectedArtifactID = r.ArtifactID
	if _, err = AdministerStore(o); err != nil {
		t.Fatal(err)
	}
}
func TestStoreAdminMigrationInPlacePreservesHistory(t *testing.T) {
	o := adminFixture(t)
	records := controlLegacyRecords()
	raw, err := json.Marshal(journalSnapshot{Version: 2, Records: records})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(o.ControlPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(o.ControlPath+".lock", nil, 0600); err != nil {
		t.Fatal(err)
	}
	lockBefore, err := os.Stat(o.ControlPath + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := generation.OpenLedger(o.LedgerPath, generation.LedgerLimits{WindowID: o.WindowID, MaxWindowMicros: o.MaxWindowMicros, MaxReservations: o.MaxReservations}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ledger.Reserve(records[0].ID, "responses-v1-1", 10); err != nil {
		t.Fatal(err)
	}
	if _, err = ledger.Reserve(strings.Repeat("f", 32), "responses-v1-1", 10); err != nil {
		t.Fatal(err)
	}
	if err = ledger.Close(); err != nil {
		t.Fatal(err)
	}
	before := controlLedgerBytes(t, o.LedgerPath)
	o.Operation = StoreAdminMigrateLegacy
	o.DeclareNew = false
	o.BackupDirectory = t.TempDir()
	_ = os.Chmod(o.BackupDirectory, 0700)
	o.FailureCooldown = 2 * time.Minute
	result, err := AdministerStore(o)
	if err != nil {
		t.Fatal(err)
	}
	if result.BackupDisposition != StoreAdminBackupVerified || !bytes.Equal(raw, mustControlBytes(t, result.BackupPath)) {
		t.Fatal("backup not verified")
	}
	lockAfter, err := os.Stat(o.ControlPath + ".lock")
	if err != nil || !os.SameFile(lockBefore, lockAfter) {
		t.Fatal("lock replaced")
	}
	snapshot, err := decodeControlSnapshot(mustControlBytes(t, o.ControlPath))
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Migration.UnmappedKeys) != 1 || len(snapshot.Migration.Sources) != 1 {
		t.Fatal("accounting history lost")
	}
	if !snapshot.Intents[2].CooldownUntil.Equal(records[2].Completed.Add(o.FailureCooldown)) {
		t.Fatal("cooldown reset")
	}
	if !bytes.Equal(before, controlLedgerBytes(t, o.LedgerPath)) {
		t.Fatal("ledger changed")
	}
	if _, err = AdministerStore(o); err == nil {
		t.Fatal("replayed migration")
	}
}

func TestStoreAdminHeldOwnersAndHistoryRefuse(t *testing.T) {
	for _, kind := range []string{"ledger", "artifacts", "settled-history", "initial-drift"} {
		t.Run(kind, func(t *testing.T) {
			o := adminFixture(t)
			if kind == "initial-drift" {
				if _, err := AdministerStore(o); err != nil {
					t.Fatal(err)
				}
				o.Operation = StoreAdminReconcileControl
				o.DeclareNew = false
			}
			ledger, err := generation.OpenLedger(o.LedgerPath, generation.LedgerLimits{WindowID: o.WindowID, MaxWindowMicros: o.MaxWindowMicros, MaxReservations: o.MaxReservations}, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "settled-history" || kind == "initial-drift" {
				r, err := ledger.Reserve("historic-job", "historic-call", 10)
				if err != nil {
					t.Fatal(err)
				}
				if err = ledger.Settle(r, 1); err != nil {
					t.Fatal(err)
				}
			}
			if kind != "ledger" {
				if err = ledger.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				defer ledger.Close()
			}
			if kind == "artifacts" {
				a, err := openArtifactStore(o.ArtifactDirectory, time.Now)
				if err != nil {
					t.Fatal(err)
				}
				defer a.Close()
			}
			before := controlLedgerBytes(t, o.LedgerPath)
			if _, err = AdministerStore(o); err == nil {
				t.Fatal("accepted incompatible ownership/history")
			}
			if !bytes.Equal(before, controlLedgerBytes(t, o.LedgerPath)) {
				t.Fatal("ledger changed")
			}
		})
	}
}
func TestStoreAdminPathAndPendingRefusals(t *testing.T) {
	for _, kind := range []string{"symlink-control", "hardlink-control", "public-parent", "artifact-symlink", "missing-directory", "pending", "partial-marker", "backup-child", "backup-artifact", "canonical-alias"} {
		t.Run(kind, func(t *testing.T) {
			o := adminFixture(t)
			before := controlLedgerBytes(t, o.LedgerPath)
			switch kind {
			case "symlink-control":
				if err := os.Symlink(o.LedgerPath, o.ControlPath); err != nil {
					t.Fatal(err)
				}
			case "hardlink-control":
				if err := os.Link(o.LedgerPath, o.ControlPath); err != nil {
					t.Fatal(err)
				}
			case "public-parent":
				if err := os.Chmod(filepath.Dir(o.ControlPath), 0755); err != nil {
					t.Fatal(err)
				}
			case "artifact-symlink":
				alias := filepath.Join(t.TempDir(), "alias")
				if err := os.Symlink(o.ArtifactDirectory, alias); err != nil {
					t.Fatal(err)
				}
				o.ArtifactDirectory = alias
			case "missing-directory":
				o.ControlPath = filepath.Join(filepath.Dir(o.ControlPath), "missing", "state")
			case "pending":
				if err := os.WriteFile(o.ControlPath+".pending", []byte("uncertain"), 0600); err != nil {
					t.Fatal(err)
				}
			case "partial-marker":
				if err := os.WriteFile(o.ControlPath+".lock", []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			case "backup-child", "backup-artifact":
				o.Operation = StoreAdminMigrateLegacy
				o.DeclareNew = false
				o.FailureCooldown = time.Minute
				o.BackupDirectory = o.ArtifactDirectory
				if kind == "backup-child" {
					o.BackupDirectory = filepath.Join(filepath.Dir(o.ControlPath), "backup")
					if err := os.Mkdir(o.BackupDirectory, 0700); err != nil {
						t.Fatal(err)
					}
				}
			case "canonical-alias":
				alias := filepath.Join(t.TempDir(), "alias")
				if err := os.Symlink(filepath.Dir(o.LedgerPath), alias); err != nil {
					t.Fatal(err)
				}
				o.ControlPath = filepath.Join(alias, filepath.Base(o.LedgerPath)+".lock")
			}
			if _, err := AdministerStore(o); err == nil {
				t.Fatal("unsafe path accepted")
			}
			if !bytes.Equal(before, controlLedgerBytes(t, o.LedgerPath)) {
				t.Fatal("ledger changed")
			}
		})
	}
}

func TestStoreAdminReconcileWrongArtifactDoesNotMutate(t *testing.T) {
	o := adminFixture(t)
	if _, err := AdministerStore(o); err != nil {
		t.Fatal(err)
	}
	before := mustControlBytes(t, o.ControlPath)
	o.Operation = StoreAdminReconcileControl
	o.DeclareNew = false
	for _, id := range []string{"", strings.Repeat("f", 32)} {
		o.ExpectedArtifactID = id
		if _, err := AdministerStore(o); err == nil {
			t.Fatal("unbound reconcile")
		}
		if !bytes.Equal(before, mustControlBytes(t, o.ControlPath)) {
			t.Fatal("mutated before expected-artifact check")
		}
	}
}
