package walkthrough

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

const maxControlLegacyBytes = 1 << 20
const (
	controlBackupBeforeWrite         controlStorePhase = "backup_before_write"
	controlBackupBeforeFileSync      controlStorePhase = "backup_before_file_sync"
	controlBackupBeforeDirectorySync controlStorePhase = "backup_before_directory_sync"
	controlBackupAfterSync           controlStorePhase = "backup_after_sync"
)

type controlMigrationOptions struct {
	BackupDirectory string
	// The old journal stores Completed, not its configured cooldown duration.
	// Require the historical operator value rather than silently applying a new
	// default or restarting a cooldown from migration time.
	FailureCooldown time.Duration
}

func migrateControlStore(path string, ledger *generation.Ledger, artifacts *artifactStore, options controlMigrationOptions) (*controlStore, string, error) {
	return migrateControlStoreWithHook(path, ledger, artifacts, options, nil)
}

// The same startup quiescence/lifetime requirements as Initialize/Open apply.
// A returned backup path may identify a partial backup if backup I/O failed;
// legacy bytes are untouched until an exact durable backup has been verified.
func migrateControlStoreWithHook(path string, ledger *generation.Ledger, artifacts *artifactStore, options controlMigrationOptions, hook func(controlStorePhase, *os.File) error) (*controlStore, string, error) {
	if options.FailureCooldown < time.Second || options.FailureCooldown > time.Hour {
		return nil, "", errControlStoreUnavailable
	}
	inventory, artifactID, err := controlDependencies(ledger, artifacts)
	if err != nil {
		return nil, "", err
	}
	s, err := openControlRoot(path)
	if err != nil {
		return nil, "", err
	}
	s.ledger, s.artifacts, s.testHook = ledger, artifacts, hook
	backupPath := ""
	fail := func() (*controlStore, string, error) {
		s.failed = true
		_ = s.Close()
		return nil, backupPath, errControlStoreUnavailable
	}
	if withinControlDirectory(s.path, artifacts.path) || !s.absent(s.name+".pending") {
		return fail()
	}
	// Never create or replace the legacy lock inode. Both old and new writers
	// contend on this exact inode throughout the explicit migration.
	s.lock, err = s.root.OpenFile(s.name+".lock", os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fail()
	}
	lockInfo, err := privateArtifactFile(s.lock)
	if err != nil || lockInfo.Size() != 0 {
		return fail()
	}
	if err = syscall.Flock(int(s.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = s.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, "", errControlStoreLocked
		}
		return nil, "", errControlStoreUnavailable
	}
	if s.checkOwner() != nil {
		return fail()
	}
	original, originalInfo, err := s.readFile(s.name, maxControlLegacyBytes)
	if err != nil {
		return fail()
	}
	legacy, err := decodeControlLegacy(original)
	if err != nil {
		return fail()
	}
	// The strict legacy reader precedes the mapper. Its inventory is complete;
	// lifecycle labels and absent/evicted receipts cannot hide unsettled rows.
	audit, err := mapLegacyAccounting(inventory, legacy.Records)
	if err != nil {
		return fail()
	}
	id, err := artifactRandomID()
	if err != nil {
		return fail()
	}
	snapshot := controlSnapshot{Version: 3, StoreID: id, Revision: 1, LedgerID: inventory.LedgerID(), ArtifactStoreID: artifactID, Migration: audit}
	updated := time.Now().UTC()
	for _, record := range legacy.Records {
		identity := record.Identity
		intent := controlIntent{ID: record.ID, Principal: record.OwnerID, RequestedOwner: identity.Owner, RequestedName: identity.Name, Created: record.Created.UTC(), Updated: updated, Terminal: record.Completed.UTC(), State: record.State, Interest: "attached", Identity: &identity, LegacyVersion: legacy.Version, GrowthCeiling: maxControlIntentBytes}
		if intent.Updated.Before(intent.Created) {
			intent.Updated = intent.Created
		}
		if intent.Updated.Before(intent.Terminal) {
			intent.Updated = intent.Terminal
		}
		switch {
		case activeState(record.State):
			intent.State = "interrupted"
			intent.Reason = "interrupted"
		case record.State == "ready":
			intent.State = "unavailable"
			intent.Reason = "legacy_artifact_missing"
		case record.State == "cancelled":
			intent.Interest = "cancelled"
		case record.State == "failed" && !record.Completed.IsZero():
			intent.CooldownUntil = record.Completed.Add(options.FailureCooldown).UTC()
		}
		snapshot.Intents = append(snapshot.Intents, intent)
	}
	encoded, err := encodeControlSnapshot(snapshot)
	if err != nil {
		return fail()
	}
	backup, err := createControlLegacyBackup(options.BackupDirectory, s, id, legacy.Version, original)
	if backup != nil {
		backupPath = filepath.Join(backup.path, backup.name)
		defer backup.close()
	}
	if err != nil {
		return fail()
	}
	originalDigest := sha256.Sum256(original)
	// The marker is the pending migration boundary. If replacement never occurs,
	// Open rejects the legacy bytes and Migrate refuses this nonempty marker.
	if s.atPhase(controlBeforeMarker, s.lock) != nil || s.checkOwner() != nil || s.checkDependencies(inventory, artifactID) != nil || s.checkLegacy(originalInfo, originalDigest) != nil || backup.check() != nil {
		return fail()
	}
	s.marker, err = json.Marshal(controlStoreMarker{3, id, inventory.LedgerID(), artifactID})
	if err != nil {
		return fail()
	}
	n, err := s.lock.WriteAt(s.marker, 0)
	if err != nil || n != len(s.marker) || s.atPhase(controlBeforeMarkerSync, s.lock) != nil || s.lock.Sync() != nil || s.dir.Sync() != nil || s.atPhase(controlAfterMarker, s.lock) != nil {
		return fail()
	}
	if s.writeMigratedSnapshot(encoded, originalInfo, originalDigest, inventory, artifactID, backup) != nil {
		return fail()
	}
	data, info, err := s.readFile(s.name, maxControlBytes)
	if err != nil || !bytes.Equal(data, encoded) {
		return fail()
	}
	restored, err := decodeControlSnapshot(data)
	if err != nil {
		return fail()
	}
	s.snapshot, s.snapshotInfo, s.digest = restored, info, sha256.Sum256(data)
	if s.atPhase(controlBeforeReturn, nil) != nil || s.checkDependencies(inventory, artifactID) != nil || s.checkOwner() != nil || s.checkSnapshot() != nil || backup.check() != nil {
		return fail()
	}
	return s, backupPath, nil
}
func withinControlDirectory(path, parent string) bool {
	return path == parent || strings.HasPrefix(path, parent+string(filepath.Separator))
}
func (s *controlStore) checkLegacy(info os.FileInfo, digest [32]byte) error {
	if s.sameFile(s.name, info) != nil {
		return errControlStoreUnavailable
	}
	data, _, err := s.readFile(s.name, maxControlLegacyBytes)
	if err != nil || sha256.Sum256(data) != digest {
		return errControlStoreUnavailable
	}
	return nil
}

// Migration replaces one exact verified legacy inode, unlike initialization's
// absent target. Keep that precondition explicit instead of adding a generic
// transaction callback that could mutate arbitrary control history.
func (s *controlStore) writeMigratedSnapshot(data []byte, legacyInfo os.FileInfo, legacyDigest [32]byte, inventory generation.AccountingInventory, artifactID string, backup *controlLegacyBackup) error {
	if s.checkOwner() != nil || s.checkLegacy(legacyInfo, legacyDigest) != nil || backup.check() != nil {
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
	if s.atPhase(controlBeforeRename, nil) != nil || s.checkDependencies(inventory, artifactID) != nil || s.checkOwner() != nil || s.sameFile(s.name+".pending", written) != nil || s.checkLegacy(legacyInfo, legacyDigest) != nil || backup.check() != nil {
		return errControlStoreUnavailable
	}
	if s.root.Rename(s.name+".pending", s.name) != nil {
		return errControlStoreUnavailable
	}
	if s.atPhase(controlAfterRename, nil) != nil || s.sameFile(s.name, written) != nil || s.atPhase(controlBeforeDirectorySync, s.dir) != nil || s.dir.Sync() != nil {
		return errControlStoreUnavailable
	}
	actual, _, err := s.readFile(s.name, maxControlBytes)
	if err != nil || !bytes.Equal(actual, data) {
		return errControlStoreUnavailable
	}
	return nil
}

func decodeControlLegacy(data []byte) (journalSnapshot, error) {
	fail := func() (journalSnapshot, error) { return journalSnapshot{}, errControlStoreUnavailable }
	if !boundedControlLegacyJSON(data) {
		return fail()
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var legacy journalSnapshot
	if dec.Decode(&legacy) != nil || (legacy.Version != 1 && legacy.Version != 2) || len(legacy.Records) > 128 {
		return fail()
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		return fail()
	}
	seen := map[string]bool{}
	for _, record := range legacy.Records {
		_, idErr := hex.DecodeString(record.ID)
		if len(record.ID) != 32 || idErr != nil || seen[record.ID] || !validControlIdentity(record.Identity) || len(record.OwnerID) > 512 || !utf8.ValidString(record.OwnerID) || strings.IndexFunc(record.OwnerID, unicode.IsControl) >= 0 || record.Created.IsZero() || !validControlTime(record.Created.UTC()) || !validControlTime(record.Completed.UTC()) || !record.Completed.IsZero() && record.Completed.Before(record.Created) {
			return fail()
		}
		if !activeState(record.State) && record.State != "ready" && record.State != "failed" && record.State != "interrupted" && record.State != "cancelled" && record.State != "unavailable" {
			return fail()
		}
		seen[record.ID] = true
	}
	return legacy, nil
}

// encoding/json folds field names using Unicode, including long s (ſ) to
// ASCII s. Accept only the exact legacy tags before typed decoding so aliases
// cannot override a version, erase records, or replace a record's state.
func controlLegacyField(name string) bool {
	switch name {
	case "version", "records", "id", "owner_id", "state", "identity", "created", "completed", "repo_id", "owner", "name", "commit":
		return true
	}
	return false
}

// Unlike v3, legitimate old journals need not have canonical bytes. Bound the
// only collection before typed allocation and reject duplicate JSON members.
func boundedControlLegacyJSON(data []byte) bool {
	if len(data) == 0 || len(data) > maxControlLegacyBytes || !utf8.Valid(data) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value func(string, int) bool
	value = func(field string, depth int) bool {
		if depth > 6 {
			return false
		}
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		delimiter, ok := token.(json.Delim)
		if !ok {
			return true
		}
		switch delimiter {
		case '{':
			names := map[string]bool{}
			for decoder.More() {
				token, err := decoder.Token()
				name, ok := token.(string)
				if err != nil || !ok || len(name) > 32 || !controlLegacyField(name) || len(names) >= 12 || names[name] {
					return false
				}
				names[name] = true
				if !value(name, depth+1) {
					return false
				}
			}
			end, err := decoder.Token()
			return err == nil && end == json.Delim('}')
		case '[':
			if field != "records" {
				return false
			}
			for count := 0; decoder.More(); count++ {
				if count >= 128 || !value("", depth+1) {
					return false
				}
			}
			end, err := decoder.Token()
			return err == nil && end == json.Delim(']')
		}
		return false
	}
	if !value("", 0) {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}

type controlLegacyBackup struct {
	root       *os.Root
	dir        *os.File
	path, name string
	info       os.FileInfo
	digest     [32]byte
}

func createControlLegacyBackup(directory string, s *controlStore, id string, version int, data []byte) (*controlLegacyBackup, error) {
	return createControlBackup(directory, s, id+".legacy-v"+strconv.Itoa(version)+".json", data)
}
func createControlBackup(directory string, s *controlStore, name string, data []byte) (*controlLegacyBackup, error) {
	if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
		return nil, errControlStoreUnavailable
	}
	original, err := os.Lstat(directory)
	if err != nil || privateArtifactDirectory(original) != nil {
		return nil, errControlStoreUnavailable
	}
	canonical, err := filepath.EvalSymlinks(directory)
	if err != nil || withinControlDirectory(canonical, s.path) || withinControlDirectory(canonical, s.artifacts.path) {
		return nil, errControlStoreUnavailable
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return nil, errControlStoreUnavailable
	}
	b := &controlLegacyBackup{root: root, path: canonical, name: name, digest: sha256.Sum256(data)}
	b.dir, err = root.Open(".")
	if err != nil {
		b.close()
		return nil, errControlStoreUnavailable
	}
	held, err := b.dir.Stat()
	if err != nil || privateArtifactDirectory(held) != nil || !os.SameFile(original, held) {
		b.close()
		return nil, errControlStoreUnavailable
	}
	file, err := root.OpenFile(b.name, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		b.close()
		return nil, errControlStoreUnavailable
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()
	if _, err := privateArtifactFile(file); err != nil || s.atPhase(controlBackupBeforeWrite, file) != nil {
		return b, errControlStoreUnavailable
	}
	n, err := file.Write(data)
	if err != nil || n != len(data) {
		return b, errControlStoreUnavailable
	}
	b.info, err = privateArtifactFile(file)
	if err != nil || b.info.Size() != int64(len(data)) {
		return b, errControlStoreUnavailable
	}
	if s.atPhase(controlBackupBeforeFileSync, file) != nil || file.Sync() != nil {
		return b, errControlStoreUnavailable
	}
	err = file.Close()
	closed = true
	if err != nil {
		return b, errControlStoreUnavailable
	}
	if s.atPhase(controlBackupBeforeDirectorySync, b.dir) != nil || b.dir.Sync() != nil || s.atPhase(controlBackupAfterSync, nil) != nil || b.check() != nil {
		return b, errControlStoreUnavailable
	}
	return b, nil
}
func (b *controlLegacyBackup) check() error {
	named, err := os.Lstat(b.path)
	if err != nil || privateArtifactDirectory(named) != nil {
		return errControlStoreUnavailable
	}
	held, err := b.dir.Stat()
	if err != nil || privateArtifactDirectory(held) != nil || !os.SameFile(named, held) {
		return errControlStoreUnavailable
	}
	file, err := b.root.OpenFile(b.name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errControlStoreUnavailable
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()
	info, err := privateArtifactFile(file)
	if err != nil || b.info == nil || !os.SameFile(info, b.info) || info.Size() != b.info.Size() || info.Size() < 1 || info.Size() > maxControlLegacyBytes || !info.ModTime().Equal(b.info.ModTime()) {
		return errControlStoreUnavailable
	}
	named, err = b.root.Lstat(b.name)
	if err != nil || privateArtifactInfo(named) != nil || !os.SameFile(info, named) {
		return errControlStoreUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(file, maxControlLegacyBytes+1))
	if err != nil || int64(len(data)) != info.Size() || sha256.Sum256(data) != b.digest {
		return errControlStoreUnavailable
	}
	after, err := privateArtifactFile(file)
	if err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return errControlStoreUnavailable
	}
	named, err = b.root.Lstat(b.name)
	if err != nil || privateArtifactInfo(named) != nil || !os.SameFile(info, named) || named.Size() != info.Size() || !named.ModTime().Equal(info.ModTime()) {
		return errControlStoreUnavailable
	}
	err = file.Close()
	closed = true
	if err != nil {
		return errControlStoreUnavailable
	}
	return nil
}
func (b *controlLegacyBackup) close() {
	if b.dir != nil {
		_ = b.dir.Close()
	}
	if b.root != nil {
		_ = b.root.Close()
	}
}
