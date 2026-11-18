package walkthrough

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"math"
	"os"
	"syscall"
)

// Only typed intent operations supply private candidates under control.mu.
// Unlike startup reconciliation, runtime writes preserve the checkpoint and
// incarnation and never acquire ledger/artifact ownership beneath control.
func (s *controlStore) replaceIntentRuntimeLocked(expected uint64, candidate controlSnapshot) error {
	oldExecutions, _ := json.Marshal(s.snapshot.Executions)
	newExecutions, _ := json.Marshal(candidate.Executions)
	if !bytes.Equal(oldExecutions, newExecutions) {
		return errControlSnapshot
	}
	return s.commitRuntimeSnapshotLocked(expected, candidate)
}

// Only typed intent, revocation, admission and queue transactions call this
// file commit. Each owns its candidate construction/transition checks;
// this common boundary preserves the entire audit/checkpoint and incarnation.
func (s *controlStore) commitRuntimeSnapshotLocked(expected uint64, candidate controlSnapshot) error {
	oldAccounting, _ := json.Marshal(s.snapshot.Accounting)
	newAccounting, _ := json.Marshal(candidate.Accounting)
	if !bytes.Equal(oldAccounting, newAccounting) {
		return errControlSnapshot
	}
	return s.persistRuntimeSnapshotLocked(expected, candidate)
}

// Concrete typed runtime writers validate their own permitted transitions before
// entering this shared file commit. It never grants a candidate-building hook.
func (s *controlStore) persistRuntimeSnapshotLocked(expected uint64, candidate controlSnapshot) (err error) {
	if err = s.checkOwnerHandleLocked(controlOwner{s, s.ownerStartRevision}); err != nil {
		return err
	}
	if expected != s.snapshot.Revision || expected == math.MaxUint64 {
		return errControlStoreUnavailable
	}
	oldFixed, _ := json.Marshal(s.snapshot.Migration)
	newFixed, _ := json.Marshal(candidate.Migration)
	if !sameLegacyAcknowledgment(candidate.LegacyAcknowledgment, s.snapshot.LegacyAcknowledgment) || candidate.Version != s.snapshot.Version || candidate.StoreID != s.snapshot.StoreID || candidate.LedgerID != s.snapshot.LedgerID || candidate.ArtifactStoreID != s.snapshot.ArtifactStoreID || !bytes.Equal(oldFixed, newFixed) {
		return errControlSnapshot
	}
	candidate.Revision = expected + 1
	data, err := encodeControlSnapshot(candidate)
	if err != nil {
		return err
	}
	// Any uncertainty after attempting pending creation is fail-closed.
	defer func() {
		if err != nil {
			s.poisonLocked()
		}
	}()
	file, err := s.root.OpenFile(s.name+".pending", os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return errControlStoreUnavailable
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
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
	if s.atPhase(controlBeforeRename, nil) != nil || s.checkOwner() != nil || s.sameFile(s.name+".pending", written) != nil || s.checkReconciliationBaseline(expected) != nil {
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
	if err != nil || s.checkOwner() != nil || !s.absent(s.name+".pending") {
		return errControlStoreUnavailable
	}
	s.snapshot, s.snapshotInfo, s.digest = decoded, info, sha256.Sum256(actual)
	if s.atPhase(controlBeforeReturn, nil) != nil || s.checkOwner() != nil || s.checkSnapshot() != nil {
		return errControlStoreUnavailable
	}
	return nil
}
