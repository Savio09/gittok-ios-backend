package walkthrough

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"math"
	"os"
	"syscall"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

const controlBeforeReadback controlStorePhase = "before_readback"

type controlConstructionMode uint8

const (
	controlConstructInitialize controlConstructionMode = iota + 1
	controlConstructInspect
	controlConstructReconcile
)

// A handle binds this process-local owner and its acknowledged startup revision.
// It is only a lifetime prerequisite; no session, source or dispatch authority
// can be reconstructed from it or from serialized accounting observations.
type controlOwner struct {
	store         *controlStore
	startRevision uint64
}

func openReconciledControlStore(path string, ledger *generation.Ledger, artifacts *artifactStore, now time.Time) (*controlStore, error) {
	return constructReconciledControlStore(path, ledger, artifacts, now, nil)
}
func constructReconciledControlStore(path string, ledger *generation.Ledger, artifacts *artifactStore, now time.Time, hook func(controlStorePhase, *os.File) error) (*controlStore, error) {
	return constructControlStoreMode(path, ledger, artifacts, controlConstructReconcile, now, hook)
}
func (s *controlStore) ownerHandle() (controlOwner, error) {
	if s == nil {
		return controlOwner{}, errControlStoreUnavailable
	}
	s.mu.Lock()
	defer s.unlockControl()
	h := controlOwner{store: s, startRevision: s.ownerStartRevision}
	if err := s.checkOwnerHandleLocked(h); err != nil {
		return controlOwner{}, err
	}
	return h, nil
}

// Caller holds control mutex. Dependency lifetime is enforced by the startup
// owner; do not acquire the ledger under runtime gate/control locks.
func (s *controlStore) checkOwnerHandleLocked(h controlOwner) error {
	if s == nil || h.store != s || h.startRevision == 0 || h.startRevision != s.ownerStartRevision {
		return errControlStoreUnavailable
	}
	if s.snapshot.Accounting == nil || s.snapshot.Accounting.OwnerStartRevision != h.startRevision || s.snapshot.Revision < h.startRevision || s.checkOwner() != nil || s.checkSnapshot() != nil {
		s.poisonLocked()
		return errControlStoreUnavailable
	}
	return nil
}

// Only the unpublished constructor calls this under startup quiescence. Close
// cleanup occurs in the caller after the mutex has been released.
func (s *controlStore) reconcileStartup(now time.Time, inventory generation.AccountingInventory, artifactID string) (err error) {
	s.mu.Lock()
	defer s.unlockControl()
	defer func() {
		if err != nil {
			s.failed = true
		}
	}()
	candidate, barriers, err := reconcileControlSnapshot(s.snapshot, inventory, now)
	if err != nil {
		return err
	}
	if err = s.replaceReconciledStartupLocked(s.snapshot.Revision, candidate, inventory, artifactID); err != nil {
		return err
	}
	// Replacement has staged its verified new private baseline. No incarnation
	// or usable barriers are installed until these final checks acknowledge it.
	if s.atPhase(controlBeforeReturn, nil) != nil || s.checkDependencies(inventory, artifactID) != nil || s.checkOwner() != nil || s.checkSnapshot() != nil {
		return errControlStoreUnavailable
	}
	s.ownerStartRevision = s.snapshot.Accounting.OwnerStartRevision
	s.accountingBarriers = barriers
	return nil
}

// This single-caller startup writer does not expose arbitrary runtime mutation.
// The caller holds the mutex and the actual dependencies remain quiescent.
func (s *controlStore) replaceReconciledStartupLocked(expected uint64, candidate controlSnapshot, inventory generation.AccountingInventory, artifactID string) (err error) {
	return s.persistReconciledStartupLocked(expected, candidate, inventory, artifactID, nil)
}
func (s *controlStore) persistReconciledStartupLocked(expected uint64, candidate controlSnapshot, inventory generation.AccountingInventory, artifactID string, backup *controlLegacyBackup) (err error) {
	if s.ownerStartRevision != 0 || s.checkOwner() != nil || s.checkSnapshot() != nil || expected != s.snapshot.Revision || expected == math.MaxUint64 {
		return errControlStoreUnavailable
	}
	ackChanged := !sameLegacyAcknowledgment(candidate.LegacyAcknowledgment, s.snapshot.LegacyAcknowledgment)
	if backup == nil && ackChanged {
		return errControlSnapshot
	}
	if backup != nil {
		a := candidate.LegacyAcknowledgment
		if a == nil || backup.digest != s.digest || backup.check() != nil {
			return errControlStoreUnavailable
		}
		approved, e := acknowledgeLegacySnapshot(s.snapshot, inventory, legacyAcknowledgmentOptions{a.StoreID, a.ReviewedRevision, a.InventorySHA256, a.Operator, a.Reason}, a.RecordedAt)
		x, _ := json.Marshal(approved)
		y, _ := json.Marshal(candidate)
		if e != nil || !bytes.Equal(x, y) {
			return errControlSnapshot
		}
	}
	oldAudit, _ := json.Marshal(s.snapshot.Migration)
	newAudit, _ := json.Marshal(candidate.Migration)
	if candidate.Version != s.snapshot.Version || candidate.StoreID != s.snapshot.StoreID || candidate.LedgerID != s.snapshot.LedgerID || candidate.ArtifactStoreID != s.snapshot.ArtifactStoreID || artifactID != s.snapshot.ArtifactStoreID || !bytes.Equal(oldAudit, newAudit) || candidate.Revision != expected+1 || candidate.Accounting == nil || candidate.Accounting.OwnerStartRevision != candidate.Revision {
		return errControlSnapshot
	}
	data, err := encodeControlSnapshot(candidate)
	if err != nil {
		return err
	}
	if !controlCheckpointMatchesInventory(candidate.Accounting, inventory) {
		return errControlAccountingUnreconciled
	}
	if s.checkDependencies(inventory, artifactID) != nil {
		return errControlStoreUnavailable
	}
	file, err := s.root.OpenFile(s.name+".pending", os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return errControlStoreUnavailable
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
		if err != nil {
			s.failed = true
		}
	}()
	if _, err := privateArtifactFile(file); err != nil || s.atPhase(controlBeforeWrite, file) != nil {
		return errControlStoreUnavailable
	}
	n, err := file.Write(data)
	if err != nil || n != len(data) {
		return errControlStoreUnavailable
	}
	written, err := privateArtifactFile(file)
	if err != nil || written.Size() != int64(len(data)) {
		return errControlStoreUnavailable
	}
	if s.atPhase(controlBeforeFileSync, file) != nil || file.Sync() != nil || s.atPhase(controlBeforeClose, file) != nil {
		return errControlStoreUnavailable
	}
	err = file.Close()
	closed = true
	if err != nil {
		return errControlStoreUnavailable
	}
	// checkSnapshot would reject our expected pending. Verify the exact old
	// baseline separately, alongside the exact pending inode we just synced.
	if s.atPhase(controlBeforeRename, nil) != nil || (backup != nil && backup.check() != nil) || s.checkDependencies(inventory, artifactID) != nil || s.checkOwner() != nil || s.sameFile(s.name+".pending", written) != nil || s.checkReconciliationBaseline(expected) != nil {
		return errControlStoreUnavailable
	}
	if s.root.Rename(s.name+".pending", s.name) != nil {
		return errControlStoreUnavailable
	}
	if s.atPhase(controlAfterRename, nil) != nil || s.sameFile(s.name, written) != nil || s.atPhase(controlBeforeDirectorySync, s.dir) != nil || s.dir.Sync() != nil || s.atPhase(controlBeforeReadback, nil) != nil {
		return errControlStoreUnavailable
	}
	actual, info, err := s.readFile(s.name, maxControlBytes)
	if err != nil || !bytes.Equal(actual, data) || !os.SameFile(info, written) {
		return errControlStoreUnavailable
	}
	decoded, err := decodeControlSnapshot(actual)
	if err != nil || s.checkDependencies(inventory, artifactID) != nil || s.checkOwner() != nil || !s.absent(s.name+".pending") {
		return errControlStoreUnavailable
	}
	// Still unpublished. The final constructor check must use this new inode,
	// not metadata for the baseline that rename has just replaced.
	s.snapshot, s.snapshotInfo, s.digest = decoded, info, sha256.Sum256(actual)
	return nil
}

func (s *controlStore) checkReconciliationBaseline(expected uint64) error {
	if s.snapshot.Revision != expected || s.snapshotInfo == nil || s.sameFile(s.name, s.snapshotInfo) != nil {
		return errControlStoreUnavailable
	}
	raw, _, err := s.readFile(s.name, maxControlBytes)
	if err != nil || sha256.Sum256(raw) != s.digest {
		return errControlStoreUnavailable
	}
	// These bytes match the digest of the snapshot previously decoded in full.
	// Check the on-disk revision independently without revalidating every
	// execution while the next admission is waiting on this transaction.
	var header struct {
		Snapshot struct {
			Revision uint64 `json:"revision"`
		} `json:"snapshot"`
	}
	if json.Unmarshal(raw, &header) != nil || header.Snapshot.Revision != expected {
		return errControlStoreUnavailable
	}
	return nil
}

// Digest equality alone does not prove a caller's checkpoint contains the
// complete observed accounting rows. Review flags are the reducer's output;
// every financial field must exactly match this native inventory observation.
func controlCheckpointMatchesInventory(checkpoint *controlAccountingCheckpoint, inventory generation.AccountingInventory) bool {
	if _, _, err := inventory.Find("reconciliation-check", "inventory-check"); err != nil || checkpoint == nil || checkpoint.LedgerID != inventory.LedgerID() || checkpoint.WindowID != inventory.WindowID() || checkpoint.InventorySHA256 != inventory.Digest() {
		return false
	}
	rows := inventory.Entries()
	if len(rows) != len(checkpoint.Entries) || len(rows) > maxControlRecords {
		return false
	}
	entries := make(map[string]controlAccountingObservation, len(checkpoint.Entries))
	for _, row := range checkpoint.Entries {
		if _, exists := entries[row.Key]; exists {
			return false
		}
		entries[row.Key] = row
	}
	for _, row := range rows {
		got, ok := entries[row.Key]
		if !ok || got.MaximumMicros != row.MaximumMicros || got.ActualMicros != row.ActualMicros || got.Settled != row.Settled {
			return false
		}
	}
	return true
}
