package walkthrough

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

// StoreAdminOperation selects one explicit offline operation. None starts work
// or initializes, increases, reserves, settles, or repairs a spending ledger.
type StoreAdminOperation string

const (
	StoreAdminAcknowledgeLegacy StoreAdminOperation = "acknowledge-legacy"
	StoreAdminInitArtifacts     StoreAdminOperation = "init-artifacts"
	StoreAdminInspectArtifacts  StoreAdminOperation = "inspect-artifacts"
	StoreAdminInitControl       StoreAdminOperation = "init-control"
	StoreAdminMigrateLegacy     StoreAdminOperation = "migrate-legacy"
	StoreAdminReconcileControl  StoreAdminOperation = "reconcile-control"
	StoreAdminReclaimArtifacts  StoreAdminOperation = "reclaim-artifacts"
)

var ErrStoreAdminOptions = errors.New("invalid offline store administration options")
var ErrStoreAdminRefused = errors.New("offline store administration refused")

type StoreAdminOptions struct {
	ExpectedControlID, ExpectedInventorySHA256, Operator, Reason string
	ExpectedRevision                                             uint64
	AcknowledgeUnknownCosts                                      bool
	Operation                                                    StoreAdminOperation
	LedgerPath, ArtifactDirectory, ControlPath                   string
	ExpectedLedgerID, ExpectedArtifactID, WindowID               string
	MaxWindowMicros                                              int64
	MaxReservations                                              int
	// DeclareNew asserts first use, never recovery of missing history.
	DeclareNew bool
	// DeclareHistoryComplete asserts current authoritative complete history and stopped writers.
	DeclareHistoryComplete bool
	BackupDirectory        string
	FailureCooldown        time.Duration
}
type StoreAdminBackupDisposition string

const (
	StoreAdminBackupUnconfirmed StoreAdminBackupDisposition = "unconfirmed_may_be_partial"
	StoreAdminBackupVerified    StoreAdminBackupDisposition = "verified"
)

// StoreAdminReclamation counts acknowledged work; errors may follow partial cleanup.
// DeletedBytes sums file lengths, not allocated disk blocks. RetainedFiles is
// absent until the final verified inventory succeeds.
type StoreAdminReclamation struct {
	DetachedExecutions int   `json:"detached_executions"`
	DeletedFiles       int   `json:"deleted_files"`
	DeletedBytes       int64 `json:"deleted_bytes"`
	RetainedFiles      *int  `json:"retained_files,omitempty"`
}

type StoreAdminResult struct {
	InventorySHA256        string                      `json:"inventory_sha256,omitempty"`
	LegacyAcknowledgedRows int                         `json:"legacy_acknowledged_rows,omitempty"`
	Reconciliation         *StoreAdminReconciliation   `json:"reconciliation,omitempty"`
	Reclamation            *StoreAdminReclamation      `json:"reclamation,omitempty"`
	LedgerID               string                      `json:"ledger_id,omitempty"`
	ArtifactID             string                      `json:"artifact_id,omitempty"`
	ControlID              string                      `json:"control_id,omitempty"`
	Revision               uint64                      `json:"revision,omitempty"`
	BackupPath             string                      `json:"backup_path,omitempty"`
	BackupDisposition      StoreAdminBackupDisposition `json:"backup_disposition,omitempty"`
}

// AdministerStore owns the existing ledger for the entire operation and reverse
// dependency cleanup. Returned errors preserve causes for programmatic callers;
// CLI callers must use fixed safe text, not print paths or underlying errors.
// Success confirms storage only, not permission to execute or serve content.
func AdministerStore(options StoreAdminOptions) (result StoreAdminResult, err error) {
	o, err := validateStoreAdminOptions(options)
	if err != nil {
		return result, err
	}
	now := time.Now().UTC()
	defer finalizeStoreAdminResult(&result, &err)
	ledger, err := generation.OpenLedger(o.LedgerPath, generation.LedgerLimits{WindowID: o.WindowID, MaxWindowMicros: o.MaxWindowMicros, MaxReservations: o.MaxReservations}, time.Now)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, ledger.Close()) }()
	inventory, err := ledger.Inventory()
	if err != nil {
		return result, err
	}
	if inventory.LedgerID() != o.ExpectedLedgerID {
		return result, ErrStoreAdminRefused
	}
	result.LedgerID = inventory.LedgerID()
	result.InventorySHA256 = inventory.Digest()
	if o.Operation == StoreAdminInitArtifacts {
		if err = initializeArtifactStore(o.ArtifactDirectory); err != nil {
			return result, err
		}
	}
	artifacts, err := openArtifactStore(o.ArtifactDirectory, time.Now)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, artifacts.Close()) }()
	var marker artifactStoreMarker
	if err = json.Unmarshal(artifacts.marker, &marker); err != nil {
		return result, err
	}
	result.ArtifactID = marker.StoreID
	if o.ExpectedArtifactID != "" && o.ExpectedArtifactID != marker.StoreID {
		return result, ErrStoreAdminRefused
	}
	var control *controlStore
	switch o.Operation {
	case StoreAdminInitArtifacts, StoreAdminInspectArtifacts:
		return result, nil
	case StoreAdminInitControl:
		control, err = initializeControlStore(o.ControlPath, ledger, artifacts)
	case StoreAdminMigrateLegacy:
		control, result.BackupPath, err = migrateControlStore(o.ControlPath, ledger, artifacts, controlMigrationOptions{BackupDirectory: o.BackupDirectory, FailureCooldown: o.FailureCooldown})
		if result.BackupPath != "" {
			result.BackupDisposition = StoreAdminBackupUnconfirmed
			if err == nil {
				result.BackupDisposition = StoreAdminBackupVerified
			}
		}
	case StoreAdminAcknowledgeLegacy:
		control, result.BackupPath, err = acknowledgeLegacyStore(o.ControlPath, ledger, artifacts, legacyAcknowledgmentOptions{o.ExpectedControlID, o.ExpectedRevision, o.ExpectedInventorySHA256, o.Operator, o.Reason}, o.BackupDirectory, now)
		if result.BackupPath != "" {
			result.BackupDisposition = StoreAdminBackupUnconfirmed
			if err == nil {
				result.BackupDisposition = StoreAdminBackupVerified
			}
		}
	case StoreAdminReconcileControl, StoreAdminReclaimArtifacts:
		control, err = openReconciledControlStore(o.ControlPath, ledger, artifacts, now)
	}
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, control.Close()) }()
	if o.Operation == StoreAdminReclaimArtifacts {
		reclaimed, reclaimErr := control.reclaimArtifacts(now)
		result.Reclamation = &reclaimed
		if reclaimErr != nil {
			return result, reclaimErr
		}
	}
	snapshot, err := control.Snapshot()
	if err != nil {
		return result, err
	}
	result.ControlID = snapshot.StoreID
	result.Revision = snapshot.Revision
	if snapshot.LegacyAcknowledgment != nil {
		result.LegacyAcknowledgedRows = len(snapshot.LegacyAcknowledgment.Entries)
	}
	if o.Operation == StoreAdminReconcileControl || o.Operation == StoreAdminAcknowledgeLegacy {
		result.Reconciliation = projectStoreAdminReconciliation(snapshot)
	}
	return result, nil
}

// Canonicalize existing private parents before mutation. Existing leaves retain
// the store algorithms' no-symlink/no-hardlink rules; absent leaves never imply
// authority to recreate history. Constructors recheck ownership after opening.
func validateStoreAdminOptions(o StoreAdminOptions) (StoreAdminOptions, error) {
	bad := func() (StoreAdminOptions, error) { return StoreAdminOptions{}, ErrStoreAdminOptions }
	controlOp := false
	switch o.Operation {
	case StoreAdminInitArtifacts:
		if !o.DeclareNew {
			return bad()
		}
	case StoreAdminInspectArtifacts:
		if o.DeclareNew {
			return bad()
		}
	case StoreAdminInitControl:
		controlOp = true
		if !o.DeclareNew {
			return bad()
		}
	case StoreAdminMigrateLegacy, StoreAdminReconcileControl, StoreAdminReclaimArtifacts, StoreAdminAcknowledgeLegacy:
		controlOp = true
		if o.DeclareNew {
			return bad()
		}
	default:
		return bad()
	}
	if o.Operation == StoreAdminAcknowledgeLegacy {
		if !o.AcknowledgeUnknownCosts || !validArtifactID(o.ExpectedControlID) || !validSHA256Digest(o.ExpectedInventorySHA256) || o.ExpectedRevision == 0 || !acknowledgmentText(o.Operator, 128) || !acknowledgmentText(o.Reason, 1024) || o.FailureCooldown != 0 {
			return bad()
		}
	} else if o.AcknowledgeUnknownCosts || o.ExpectedControlID != "" || o.ExpectedInventorySHA256 != "" || o.ExpectedRevision != 0 || o.Operator != "" || o.Reason != "" {
		return bad()
	}
	if o.DeclareHistoryComplete != (o.Operation == StoreAdminReclaimArtifacts) {
		return bad()
	}
	if !validArtifactID(o.ExpectedLedgerID) || o.WindowID == "" || len(o.WindowID) > 128 || o.MaxWindowMicros <= 0 || o.MaxReservations < 1 || o.MaxReservations > 4096 {
		return bad()
	}
	if controlOp {
		if !validArtifactID(o.ExpectedArtifactID) {
			return bad()
		}
	} else if o.ControlPath != "" || o.ExpectedArtifactID != "" {
		return bad()
	}
	if o.Operation == StoreAdminMigrateLegacy {
		if o.FailureCooldown < time.Second || o.FailureCooldown > time.Hour {
			return bad()
		}
	} else if o.Operation != StoreAdminAcknowledgeLegacy && (o.BackupDirectory != "" || o.FailureCooldown != 0) {
		return bad()
	}
	var err error
	o.LedgerPath, err = adminFilePath(o.LedgerPath)
	if err != nil {
		return bad()
	}
	o.ArtifactDirectory, err = adminDirectory(o.ArtifactDirectory)
	if err != nil {
		return bad()
	}
	if controlOp {
		o.ControlPath, err = adminFilePath(o.ControlPath)
		if err != nil {
			return bad()
		}
	}
	names := map[string]bool{filepath.Join(o.ArtifactDirectory, artifactLockName): true}
	for _, base := range []string{o.LedgerPath, o.ControlPath} {
		if base == "" {
			continue
		}
		if withinControlDirectory(base, o.ArtifactDirectory) {
			return bad()
		}
		for _, suffix := range []string{"", ".lock", ".pending"} {
			name := base + suffix
			if names[name] {
				return bad()
			}
			names[name] = true
			if info, e := os.Lstat(name); e == nil {
				if privateArtifactInfo(info) != nil {
					return bad()
				}
			} else if !errors.Is(e, os.ErrNotExist) {
				return bad()
			}
		}
	}
	if o.Operation == StoreAdminMigrateLegacy || o.Operation == StoreAdminAcknowledgeLegacy {
		o.BackupDirectory, err = adminDirectory(o.BackupDirectory)
		if err != nil {
			return bad()
		}
		if withinControlDirectory(o.BackupDirectory, filepath.Dir(o.ControlPath)) || withinControlDirectory(o.BackupDirectory, o.ArtifactDirectory) {
			return bad()
		}
	}
	return o, nil
}
func adminDirectory(path string) (string, error) {
	if len(path) > 4096 || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", ErrStoreAdminOptions
	}
	info, err := os.Lstat(path)
	if err != nil || privateArtifactDirectory(info) != nil {
		return "", ErrStoreAdminOptions
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", ErrStoreAdminOptions
	}
	return canonical, nil
}
func adminFilePath(path string) (string, error) {
	if len(path) > 4096 || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", ErrStoreAdminOptions
	}
	parent, err := adminDirectory(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}
