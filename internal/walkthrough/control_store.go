package walkthrough

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

const maxControlMarkerBytes = 512

var (
	errControlStoreUnavailable       = errors.New("walkthrough: control store unavailable")
	errControlStoreLocked            = errors.New("walkthrough: control store already owned")
	errControlAccountingUnreconciled = errors.New("walkthrough: control accounting drift requires reconciliation")
)

type controlStoreMarker struct {
	Version         int    `json:"version"`
	StoreID         string `json:"store_id"`
	LedgerID        string `json:"ledger_id"`
	ArtifactStoreID string `json:"artifact_store_id"`
}

// The startup owner opens ledger, artifact, then control in that order. It must
// prohibit concurrent dependency Close/Reserve/Settle until construction ends,
// and keep both dependencies alive until control closes. Inventory is a fresh
// observation, not a lock that can establish this application-level quiescence.
// This storage-only owner never authorizes work, restores workers or serves an
// artifact. Reconciled Open can replace startup state before publishing an
// owner; there is no runtime mutation API.
type controlStore struct {
	mu                 sync.Mutex
	root               *os.Root
	dir, lock          *os.File
	path, name         string
	marker             []byte
	snapshot           controlSnapshot
	snapshotInfo       os.FileInfo
	digest             [32]byte
	closed, failed     bool
	ledger             *generation.Ledger
	artifacts          *artifactStore
	testHook           func(controlStorePhase, *os.File) error
	ownerStartRevision uint64
	accountingBarriers controlAccountingBarriers
	runtime            *intentRuntime
	afterUnlock        []func()
	cleanup            sync.WaitGroup
}
type controlStorePhase string

const (
	controlBeforeMarker        controlStorePhase = "before_marker"
	controlBeforeMarkerSync    controlStorePhase = "before_marker_sync"
	controlAfterMarker         controlStorePhase = "after_marker"
	controlBeforeWrite         controlStorePhase = "before_write"
	controlBeforeFileSync      controlStorePhase = "before_file_sync"
	controlBeforeClose         controlStorePhase = "before_close"
	controlBeforeRename        controlStorePhase = "before_rename"
	controlAfterRename         controlStorePhase = "after_rename"
	controlBeforeDirectorySync controlStorePhase = "before_directory_sync"
	controlBeforeReturn        controlStorePhase = "before_return"
)

func (s *controlStore) atPhase(phase controlStorePhase, file *os.File) error {
	if s.testHook != nil {
		return s.testHook(phase, file)
	}
	return nil
}
func initializeControlStore(path string, ledger *generation.Ledger, artifacts *artifactStore) (*controlStore, error) {
	return constructControlStore(path, ledger, artifacts, true, nil)
}
func openControlStore(path string, ledger *generation.Ledger, artifacts *artifactStore) (*controlStore, error) {
	return constructControlStore(path, ledger, artifacts, false, nil)
}

// Called only during quiescent startup, never under a published control mutex.
func controlDependencies(ledger *generation.Ledger, artifacts *artifactStore) (generation.AccountingInventory, string, error) {
	inventory, err := ledger.Inventory()
	if err != nil || artifacts == nil {
		return generation.AccountingInventory{}, "", errControlStoreUnavailable
	}
	artifacts.mu.Lock()
	defer artifacts.mu.Unlock()
	if artifacts.checkLocked() != nil {
		return generation.AccountingInventory{}, "", errControlStoreUnavailable
	}
	var marker artifactStoreMarker
	if json.Unmarshal(artifacts.marker, &marker) != nil || !validArtifactID(marker.StoreID) {
		return generation.AccountingInventory{}, "", errControlStoreUnavailable
	}
	return inventory, marker.StoreID, nil
}
func (s *controlStore) checkDependencies(expected generation.AccountingInventory, artifactID string) error {
	current, id, err := controlDependencies(s.ledger, s.artifacts)
	if err != nil || id != artifactID || current.LedgerID() != expected.LedgerID() || current.WindowID() != expected.WindowID() || current.Digest() != expected.Digest() {
		return errControlStoreUnavailable
	}
	return nil
}
func constructControlStore(path string, ledger *generation.Ledger, artifacts *artifactStore, initialize bool, hook func(controlStorePhase, *os.File) error) (*controlStore, error) {
	mode := controlConstructInspect
	if initialize {
		mode = controlConstructInitialize
	}
	return constructControlStoreMode(path, ledger, artifacts, mode, time.Time{}, hook)
}
func constructControlStoreMode(path string, ledger *generation.Ledger, artifacts *artifactStore, mode controlConstructionMode, now time.Time, hook func(controlStorePhase, *os.File) error) (*controlStore, error) {
	if mode != controlConstructInitialize && mode != controlConstructInspect && mode != controlConstructReconcile {
		return nil, errControlStoreUnavailable
	}
	initialize := mode == controlConstructInitialize
	inventory, artifactID, err := controlDependencies(ledger, artifacts)
	if err != nil || initialize && len(inventory.Entries()) != 0 {
		return nil, errControlStoreUnavailable
	}
	s, err := openControlRoot(path)
	if err != nil {
		return nil, err
	}
	s.ledger, s.artifacts, s.testHook = ledger, artifacts, hook
	fail := func() (*controlStore, error) { s.failed = true; _ = s.Close(); return nil, errControlStoreUnavailable }
	if s.path == artifacts.path || strings.HasPrefix(s.path, artifacts.path+string(filepath.Separator)) {
		return fail()
	}
	if !s.absent(s.name + ".pending") {
		return fail()
	}
	flags := os.O_RDWR | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	if initialize {
		if !s.absent(s.name) || !s.absent(s.name+".lock") {
			return fail()
		}
		flags |= os.O_CREATE | os.O_EXCL
	}
	s.lock, err = s.root.OpenFile(s.name+".lock", flags, 0600)
	if err != nil {
		return fail()
	}
	if _, err = privateArtifactFile(s.lock); err != nil {
		return fail()
	}
	if err = syscall.Flock(int(s.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = s.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errControlStoreLocked
		}
		return nil, errControlStoreUnavailable
	}
	if initialize {
		if s.checkOwner() != nil || s.atPhase(controlBeforeMarker, s.lock) != nil || s.checkDependencies(inventory, artifactID) != nil {
			return fail()
		}
		id, err := artifactRandomID()
		if err != nil {
			return fail()
		}
		marker := controlStoreMarker{3, id, inventory.LedgerID(), artifactID}
		s.marker, err = json.Marshal(marker)
		if err != nil {
			return fail()
		}
		n, err := s.lock.WriteAt(s.marker, 0)
		if err != nil || n != len(s.marker) || s.atPhase(controlBeforeMarkerSync, s.lock) != nil || s.lock.Sync() != nil || s.dir.Sync() != nil || s.atPhase(controlAfterMarker, s.lock) != nil {
			return fail()
		}
		audit, err := mapLegacyAccounting(inventory, nil)
		if err != nil {
			return fail()
		}
		initial := controlSnapshot{Version: 3, StoreID: id, Revision: 1, LedgerID: inventory.LedgerID(), ArtifactStoreID: artifactID, Migration: audit}
		if s.writeInitial(initial, inventory, artifactID) != nil {
			return fail()
		}
	} else {
		s.marker, err = io.ReadAll(io.NewSectionReader(s.lock, 0, maxControlMarkerBytes+1))
		if err != nil || len(s.marker) == 0 || len(s.marker) > maxControlMarkerBytes {
			return fail()
		}
	}
	if s.checkOwner() != nil || !s.absent(s.name+".pending") {
		return fail()
	}
	var marker controlStoreMarker
	if json.Unmarshal(s.marker, &marker) != nil || marker.Version != 3 || !validArtifactID(marker.StoreID) || marker.LedgerID != inventory.LedgerID() || marker.ArtifactStoreID != artifactID {
		return fail()
	}
	canonical, err := json.Marshal(marker)
	if err != nil || !bytes.Equal(canonical, s.marker) {
		return fail()
	}
	data, info, err := s.readFile(s.name, maxControlBytes)
	if err != nil {
		return fail()
	}
	snapshot, err := decodeControlSnapshot(data)
	if err != nil || snapshot.StoreID != marker.StoreID || snapshot.LedgerID != marker.LedgerID || snapshot.ArtifactStoreID != marker.ArtifactStoreID || snapshot.Migration.WindowID != inventory.WindowID() {
		return fail()
	}
	// The migration audit is historical. This storage-only boundary cannot
	// reconcile later reservations: fail closed as unreconciled, not corrupt.
	// Explicit reconciled Open applies its separate reviewed reducer policy.
	if mode != controlConstructReconcile && snapshot.Migration.InventorySHA256 != inventory.Digest() {
		s.failed = true
		_ = s.Close()
		return nil, errControlAccountingUnreconciled
	}
	s.snapshot, s.snapshotInfo, s.digest = snapshot, info, sha256.Sum256(data)
	if !initialize && s.confirmDurability() != nil {
		return fail()
	}
	if mode == controlConstructReconcile {
		if err := s.reconcileStartup(now, inventory, artifactID); err != nil {
			_ = s.Close()
			return nil, err
		}
		return s, nil
	}
	if s.atPhase(controlBeforeReturn, nil) != nil || s.checkDependencies(inventory, artifactID) != nil || s.checkOwner() != nil || s.checkSnapshot() != nil {
		return fail()
	}
	return s, nil
}
func openControlRoot(path string) (*controlStore, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Base(path) == "." || filepath.Base(path) == string(filepath.Separator) || strings.HasSuffix(path, ".pending") || strings.HasSuffix(path, ".lock") {
		return nil, errControlStoreUnavailable
	}
	dirPath := filepath.Dir(path)
	original, err := os.Lstat(dirPath)
	if err != nil || privateArtifactDirectory(original) != nil {
		return nil, errControlStoreUnavailable
	}
	canonical, err := filepath.EvalSymlinks(dirPath)
	if err != nil {
		return nil, errControlStoreUnavailable
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return nil, errControlStoreUnavailable
	}
	s := &controlStore{root: root, path: canonical, name: filepath.Base(path)}
	s.dir, err = root.Open(".")
	if err != nil {
		_ = s.Close()
		return nil, errControlStoreUnavailable
	}
	held, err := s.dir.Stat()
	if err != nil || privateArtifactDirectory(held) != nil || !os.SameFile(original, held) {
		_ = s.Close()
		return nil, errControlStoreUnavailable
	}
	return s, nil
}
func (s *controlStore) absent(name string) bool {
	_, err := s.root.Lstat(name)
	return errors.Is(err, os.ErrNotExist)
}
func (s *controlStore) checkOwner() error {
	if s.closed || s.failed || s.lock == nil {
		return errControlStoreUnavailable
	}
	namedDir, err := os.Lstat(s.path)
	if err != nil || privateArtifactDirectory(namedDir) != nil {
		return errControlStoreUnavailable
	}
	heldDir, err := s.dir.Stat()
	if err != nil || privateArtifactDirectory(heldDir) != nil || !os.SameFile(namedDir, heldDir) {
		return errControlStoreUnavailable
	}
	named, err := s.root.Lstat(s.name + ".lock")
	if err != nil || privateArtifactInfo(named) != nil {
		return errControlStoreUnavailable
	}
	held, err := privateArtifactFile(s.lock)
	if err != nil || !os.SameFile(named, held) || held.Size() != int64(len(s.marker)) {
		return errControlStoreUnavailable
	}
	data, err := io.ReadAll(io.NewSectionReader(s.lock, 0, maxControlMarkerBytes+1))
	if err != nil || !bytes.Equal(data, s.marker) {
		return errControlStoreUnavailable
	}
	return nil
}
func (s *controlStore) sameFile(name string, expected os.FileInfo) error {
	named, err := s.root.Lstat(name)
	if err != nil || privateArtifactInfo(named) != nil || !os.SameFile(named, expected) || named.Size() != expected.Size() || !named.ModTime().Equal(expected.ModTime()) {
		return errControlStoreUnavailable
	}
	return nil
}
func (s *controlStore) readFile(name string, maximum int64) ([]byte, os.FileInfo, error) {
	file, err := s.root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, errControlStoreUnavailable
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()
	info, err := privateArtifactFile(file)
	if err != nil || info.Size() < 1 || info.Size() > maximum || s.sameFile(name, info) != nil {
		return nil, nil, errControlStoreUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(file, maximum+1))
	if err != nil || int64(len(data)) != info.Size() || s.sameFile(name, info) != nil {
		return nil, nil, errControlStoreUnavailable
	}
	after, err := privateArtifactFile(file)
	if err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return nil, nil, errControlStoreUnavailable
	}
	err = file.Close()
	closed = true
	if err != nil {
		return nil, nil, errControlStoreUnavailable
	}
	return data, info, nil
}
func (s *controlStore) writeInitial(snapshot controlSnapshot, inventory generation.AccountingInventory, artifactID string) error {
	data, err := encodeControlSnapshot(snapshot)
	if err != nil {
		return err
	}
	if s.checkOwner() != nil || !s.absent(s.name) {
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
	if _, err := privateArtifactFile(file); err != nil {
		return errControlStoreUnavailable
	}
	if s.atPhase(controlBeforeWrite, file) != nil {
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
	if s.atPhase(controlBeforeRename, nil) != nil || s.checkDependencies(inventory, artifactID) != nil || s.checkOwner() != nil || s.sameFile(s.name+".pending", written) != nil || !s.absent(s.name) {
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
func (s *controlStore) checkSnapshot() error {
	if s.snapshotInfo == nil || !s.absent(s.name+".pending") || s.sameFile(s.name, s.snapshotInfo) != nil {
		return errControlStoreUnavailable
	}
	data, _, err := s.readFile(s.name, maxControlBytes)
	if err != nil || sha256.Sum256(data) != s.digest {
		return errControlStoreUnavailable
	}
	return nil
}

// Snapshot is an independent observation, never admission/dispatch authority.
// Dependency lifetime belongs to the startup owner; this read does not acquire
// ledger ownership under control or perform startup reconciliation at runtime.
func (s *controlStore) Snapshot() (controlSnapshot, error) {
	s.mu.Lock()
	defer s.unlockControl()
	if s.checkOwner() != nil || s.checkSnapshot() != nil {
		s.poisonLocked()
		return controlSnapshot{}, errControlStoreUnavailable
	}
	return cloneControlSnapshot(s.snapshot), nil
}
func (s *controlStore) Close() error {
	s.mu.Lock()
	defer s.unlockControl()
	if s.closed {
		return nil
	}
	if s.runtime != nil && (!s.runtime.lifecycle.physicalDrained.Load() || !s.runtime.stopping || len(s.runtime.sessions) != 0 || len(s.runtime.queues) != 0 || len(s.runtime.queueCleanup) != 0 || len(s.runtime.preparationCleanup) != 0) {
		return errControlRuntimeBusy
	}
	s.closed = true
	var errs []error
	if s.lock != nil {
		errs = append(errs, s.lock.Close())
	}
	if s.dir != nil {
		errs = append(errs, s.dir.Close())
	}
	if s.root != nil {
		errs = append(errs, s.root.Close())
	}
	return errors.Join(errs...)
}

// A prior initializer may have returned an error after rename. Visible bytes
// alone do not prove that rename durable. Open must sync both owned files and
// their directory before acknowledging a fully verified snapshot.
func (s *controlStore) confirmDurability() error {
	if s.atPhase(controlBeforeMarkerSync, s.lock) != nil || s.lock.Sync() != nil {
		return errControlStoreUnavailable
	}
	file, err := s.root.OpenFile(s.name, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errControlStoreUnavailable
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()
	held, err := privateArtifactFile(file)
	if err != nil || !os.SameFile(held, s.snapshotInfo) || s.sameFile(s.name, s.snapshotInfo) != nil || s.atPhase(controlBeforeFileSync, file) != nil || file.Sync() != nil {
		return errControlStoreUnavailable
	}
	err = file.Close()
	closed = true
	if err != nil {
		return errControlStoreUnavailable
	}
	if s.atPhase(controlBeforeDirectorySync, s.dir) != nil || s.dir.Sync() != nil {
		return errControlStoreUnavailable
	}
	return nil
}
