package walkthrough

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLegacyAcknowledgmentRetainsAccountingAndOnlyRelaxesReviewedBarrier(t *testing.T) {
	f := controlOwners(t)
	r := reconciliationReserve(t, f, "lost-job", "responses-v1-1", 100, false)
	inv := reconciliationInventory(t, f)
	input := reconciliationSnapshot(t, f)
	input.Migration.UnmappedKeys = []string{inv.Entries()[0].Key}
	opts := legacyAcknowledgmentOptions{ControlID: input.StoreID, Revision: input.Revision, InventorySHA256: inv.Digest(), Operator: "local-operator", Reason: "Historical job identities could not be recovered; retain full charges."}
	before := controlLedgerBytes(t, f.ledgerPath)
	candidate, err := acknowledgeLegacySnapshot(input, inv, opts, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	reopened, barriers, err := reconcileControlSnapshot(candidate, inv, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	parent := controlIntent{ID: strings.Repeat("a", 32), KeyDigest: strings.Repeat("a", 64), RequestHashVersion: 1, State: "failed"}
	if d := successorDisposition(reopened, parent, inv, barriers); d != "eligible" {
		t.Fatal("new consented no-cost successor blocked", d)
	}
	legacyParent := parent
	legacyParent.LegacyVersion = 2
	if d := successorDisposition(reopened, legacyParent, inv, barriers); d != "unsupported_predecessor" {
		t.Fatal("legacy replay allowed", d)
	}
	if len(barriers.GlobalKeys()) != 0 || !reopened.Accounting.Entries[0].ReviewRequired || !reopened.Accounting.Entries[0].GlobalReviewRequired || reopened.Accounting.Entries[0].Settled {
		t.Fatal("lost uncertainty or retained global block")
	}
	if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("acknowledgment changed ledger")
	}
	if _, err = f.ledger.Reserve("new-job", "responses-v1-1", 9950); err == nil {
		t.Fatal("held charge no longer counts toward cap")
	}
	reconciliationReserve(t, f, "new-unattributed-job", "responses-v1-1", 20, false)
	_, barriers, err = reconcileControlSnapshot(reopened, reconciliationInventory(t, f), time.Now().UTC())
	if err != nil || len(barriers.GlobalKeys()) != 1 {
		t.Fatalf("new uncertainty not blocked: %v", err)
	}
	if err = f.ledger.Settle(r, 50); err != nil {
		t.Fatal(err)
	}
	if _, _, err = reconcileControlSnapshot(reopened, reconciliationInventory(t, f), time.Now().UTC()); err == nil {
		t.Fatal("changed acknowledged observation accepted")
	}
}

func TestLegacyAcknowledgmentOfflineCommitBackupAndRestart(t *testing.T) {
	f, backupDir, _ := controlLegacyFixture(t, 2, nil)
	reconciliationReserve(t, f, "lost-job", "responses-v1-1", 100, false)
	migrated, _, err := migrateControlStore(f.path, f.ledger, f.artifacts, controlMigrationOptions{backupDir, time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := migrated.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err = migrated.Close(); err != nil {
		t.Fatal(err)
	}
	inv := reconciliationInventory(t, f)
	original := mustControlBytes(t, f.path)
	ledgerBefore := controlLedgerBytes(t, f.ledgerPath)
	options := legacyAcknowledgmentOptions{ControlID: snap.StoreID, Revision: snap.Revision, InventorySHA256: inv.Digest(), Operator: "test-operator", Reason: "Known untraceable legacy calls; retain their full reservations."}
	store, backup, err := acknowledgeLegacyStore(f.path, f.ledger, f.artifacts, options, backupDir, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(original, mustControlBytes(t, backup)) {
		t.Fatal("backup differs")
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ledgerBefore, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("ledger changed")
	}
	if _, _, err = acknowledgeLegacyStore(f.path, f.ledger, f.artifacts, options, backupDir, time.Now().UTC()); err == nil {
		t.Fatal("repeat acknowledgment accepted")
	}
	reopened, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if len(reopened.accountingBarriers.GlobalKeys()) != 0 {
		t.Fatal("acknowledgment lost on restart")
	}
	after, _ := reopened.Snapshot()
	if after.LegacyAcknowledgment == nil || !after.Accounting.Entries[0].GlobalReviewRequired {
		t.Fatal("audit lost")
	}
}

func acknowledgmentFixture(t *testing.T) (controlOwnersFixture, string, legacyAcknowledgmentOptions) {
	t.Helper()
	f, dir, _ := controlLegacyFixture(t, 2, nil)
	reconciliationReserve(t, f, "lost-job", "responses-v1-1", 100, false)
	s, _, err := migrateControlStore(f.path, f.ledger, f.artifacts, controlMigrationOptions{dir, time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	inv := reconciliationInventory(t, f)
	return f, dir, legacyAcknowledgmentOptions{snap.StoreID, snap.Revision, inv.Digest(), "operator", "User-approved retained-cost legacy acknowledgment"}
}
func TestLegacyAcknowledgmentStaleReviewNeverWrites(t *testing.T) {
	for name, change := range map[string]func(*legacyAcknowledgmentOptions){
		"revision":  func(o *legacyAcknowledgmentOptions) { o.Revision++ },
		"inventory": func(o *legacyAcknowledgmentOptions) { o.InventorySHA256 = strings.Repeat("f", 64) },
		"control":   func(o *legacyAcknowledgmentOptions) { o.ControlID = strings.Repeat("f", 32) },
		"operator":  func(o *legacyAcknowledgmentOptions) { o.Operator = "" },
		"reason":    func(o *legacyAcknowledgmentOptions) { o.Reason = "bad\nreason" },
	} {
		t.Run(name, func(t *testing.T) {
			f, dir, o := acknowledgmentFixture(t)
			change(&o)
			before := mustControlBytes(t, f.path)
			ledger := controlLedgerBytes(t, f.ledgerPath)
			if _, backup, err := acknowledgeLegacyStore(f.path, f.ledger, f.artifacts, o, dir, time.Now().UTC()); err == nil || backup != "" {
				t.Fatal("stale review wrote")
			}
			if !bytes.Equal(before, mustControlBytes(t, f.path)) || !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("refusal mutated authoritative state")
			}
		})
	}
}
func TestLegacyAcknowledgmentBackupSwapAndCommitUncertaintyRetainAccounting(t *testing.T) {
	for _, phase := range []controlStorePhase{controlBeforeRename, controlAfterRename} {
		t.Run(string(phase), func(t *testing.T) {
			f, dir, o := acknowledgmentFixture(t)
			before := mustControlBytes(t, f.path)
			ledger := controlLedgerBytes(t, f.ledgerPath)
			_, backup, err := acknowledgeLegacyStoreWithHook(f.path, f.ledger, f.artifacts, o, dir, time.Now().UTC(), func(p controlStorePhase, _ *os.File) error {
				if p != phase {
					return nil
				}
				if p == controlBeforeRename {
					paths, _ := filepath.Glob(filepath.Join(dir, "*.before-legacy-ack.json"))
					if len(paths) != 1 {
						t.Fatal("missing backup")
					}
					return os.WriteFile(paths[0], []byte("replaced"), 0600)
				}
				return errors.New("injected post-rename uncertainty")
			})
			if err == nil || backup == "" {
				t.Fatal("uncertainty acknowledged")
			}
			if phase == controlBeforeRename && !bytes.Equal(before, mustControlBytes(t, f.path)) {
				t.Fatal("replaced control after invalid backup")
			}
			if !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("uncertainty mutated ledger")
			}
		})
	}
}
func TestLegacyAcknowledgmentRuntimeAndStartupCannotRewriteDecision(t *testing.T) {
	f, dir, o := acknowledgmentFixture(t)
	s, _, err := acknowledgeLegacyStore(f.path, f.ledger, f.artifacts, o, dir, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = openReconciledControlStore(f.path, f.ledger, f.artifacts, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	candidate, _ := s.Snapshot()
	original := mustControlBytes(t, f.path)
	candidate.LegacyAcknowledgment.Reason = "replacement"
	s.mu.Lock()
	err = s.commitRuntimeSnapshotLocked(candidate.Revision, candidate)
	s.unlockControl()
	if err == nil || !bytes.Equal(original, mustControlBytes(t, f.path)) {
		t.Fatal("runtime rewrote operator decision")
	}
	copy, _ := s.Snapshot()
	copy.LegacyAcknowledgment.Entries[0].MaximumMicros++
	intact, _ := s.Snapshot()
	if intact.LegacyAcknowledgment.Entries[0].MaximumMicros != 100 {
		t.Fatal("snapshot aliased acknowledgment")
	}
}

func TestLegacyAcknowledgmentMalformedAuditRejected(t *testing.T) {
	f, dir, o := acknowledgmentFixture(t)
	s, _, err := acknowledgeLegacyStore(f.path, f.ledger, f.artifacts, o, dir, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	baseline, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*controlSnapshot){
		"missing timestamp": func(s *controlSnapshot) { s.LegacyAcknowledgment.RecordedAt = time.Time{} },
		"clear review": func(s *controlSnapshot) {
			s.Accounting.Entries[0].ReviewRequired = false
			s.Accounting.Entries[0].GlobalReviewRequired = false
		},
		"clear global": func(s *controlSnapshot) { s.Accounting.Entries[0].GlobalReviewRequired = false },
		"late revision": func(s *controlSnapshot) {
			s.Revision += 2
			s.LegacyAcknowledgment.ReviewedRevision = s.Accounting.OwnerStartRevision
		},
		"changed maximum": func(s *controlSnapshot) { s.LegacyAcknowledgment.Entries[0].MaximumMicros++ },
		"wrong store":     func(s *controlSnapshot) { s.LegacyAcknowledgment.StoreID = strings.Repeat("f", 32) },
		"missing row":     func(s *controlSnapshot) { s.LegacyAcknowledgment.Entries = nil },
	} {
		t.Run(name, func(t *testing.T) {
			copy := cloneControlSnapshot(baseline)
			mutate(&copy)
			if _, err := encodeControlSnapshot(copy); err == nil {
				t.Fatal("malformed audit accepted")
			}
		})
	}
}
