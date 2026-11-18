package walkthrough

import (
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

// Offline only: inspect before writing, then retain a verified exact pre-change
// backup. Even a post-rename error must be inspected; callers must never reset.
func acknowledgeLegacyStore(path string, ledger *generation.Ledger, artifacts *artifactStore, options legacyAcknowledgmentOptions, backupDirectory string, now time.Time) (result *controlStore, backupPath string, err error) {
	return acknowledgeLegacyStoreWithHook(path, ledger, artifacts, options, backupDirectory, now, nil)
}
func acknowledgeLegacyStoreWithHook(path string, ledger *generation.Ledger, artifacts *artifactStore, options legacyAcknowledgmentOptions, backupDirectory string, now time.Time, hook func(controlStorePhase, *os.File) error) (result *controlStore, backupPath string, err error) {
	s, err := constructControlStore(path, ledger, artifacts, false, hook)
	if err != nil {
		return nil, "", err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, s.Close())
			result = nil
		}
	}()
	inventory, artifactID, err := controlDependencies(ledger, artifacts)
	if err != nil {
		return nil, "", err
	}
	s.mu.Lock()
	defer s.unlockControl()
	candidate, err := acknowledgeLegacySnapshot(s.snapshot, inventory, options, now)
	if err != nil {
		return nil, "", err
	}
	original, _, err := s.readFile(s.name, maxControlBytes)
	if err != nil || sha256.Sum256(original) != s.digest || s.checkSnapshot() != nil {
		return nil, "", errControlStoreUnavailable
	}
	id, err := artifactRandomID()
	if err != nil {
		return nil, "", err
	}
	backup, err := createControlBackup(backupDirectory, s, id+".before-legacy-ack.json", original)
	if backup != nil {
		backupPath = filepath.Join(backup.path, backup.name)
		defer backup.close()
	}
	if err != nil {
		return nil, backupPath, err
	}
	if err = s.persistReconciledStartupLocked(s.snapshot.Revision, candidate, inventory, artifactID, backup); err != nil {
		return nil, backupPath, err
	}
	if backup.check() != nil || s.checkDependencies(inventory, artifactID) != nil || s.checkOwner() != nil || s.checkSnapshot() != nil {
		return nil, backupPath, errControlStoreUnavailable
	}
	return s, backupPath, nil
}
