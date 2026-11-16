package walkthrough

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const maxArtifactMarkerBytes = 256
const artifactLockName = "store.lock"

type artifactStoreMarker struct {
	Version int    `json:"version"`
	StoreID string `json:"store_id"`
}

func openArtifactRoot(dir string, now func() time.Time) (*artifactStore, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || now == nil {
		return nil, errArtifactStoreUnavailable
	}
	original, err := os.Lstat(dir)
	if err != nil || privateArtifactDirectory(original) != nil {
		return nil, errArtifactStoreUnavailable
	}
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, errArtifactStoreUnavailable
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return nil, errArtifactStoreUnavailable
	}
	s := &artifactStore{root: root, path: canonical, now: now, leases: map[string]*artifactLeaseState{}}
	s.dir, err = root.Open(".")
	if err != nil {
		_ = s.Close()
		return nil, errArtifactStoreUnavailable
	}
	opened, err := s.dir.Stat()
	if err != nil || !os.SameFile(original, opened) || privateArtifactDirectory(opened) != nil {
		_ = s.Close()
		return nil, errArtifactStoreUnavailable
	}
	return s, nil
}

func initializeArtifactStore(dir string) (err error) {
	s, err := openArtifactRoot(dir, time.Now)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.Close()) }()
	entries, err := s.dir.ReadDir(1)
	if len(entries) != 0 || err != io.EOF {
		return errArtifactStoreUnavailable
	}
	s.lock, err = s.root.OpenFile(artifactLockName, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return errArtifactStoreUnavailable
	}
	if _, err = privateArtifactFile(s.lock); err != nil {
		return err
	}
	if err = syscall.Flock(int(s.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errArtifactStoreUnavailable
	}
	id, err := artifactRandomID()
	if err != nil {
		return errArtifactStoreUnavailable
	}
	s.marker, err = json.Marshal(artifactStoreMarker{Version: 1, StoreID: id})
	if err != nil || len(s.marker) > maxArtifactMarkerBytes {
		return errArtifactStoreUnavailable
	}
	n, err := s.lock.Write(s.marker)
	if err != nil || n != len(s.marker) {
		return errArtifactStoreUnavailable
	}
	if err = s.lock.Sync(); err != nil {
		return errArtifactStoreUnavailable
	}
	if err = s.dir.Sync(); err != nil {
		return errArtifactStoreUnavailable
	}
	return nil
}

func openArtifactStore(dir string, now func() time.Time) (*artifactStore, error) {
	s, err := openArtifactRoot(dir, now)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*artifactStore, error) { _ = s.Close(); return nil, err }
	s.lock, err = s.root.OpenFile(artifactLockName, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fail(errArtifactStoreUnavailable)
	}
	if _, err = privateArtifactFile(s.lock); err != nil {
		return fail(err)
	}
	if err = syscall.Flock(int(s.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return fail(errArtifactStoreLocked)
		}
		return fail(errArtifactStoreUnavailable)
	}
	s.marker, err = io.ReadAll(io.NewSectionReader(s.lock, 0, maxArtifactMarkerBytes+1))
	if err != nil || len(s.marker) == 0 || len(s.marker) > maxArtifactMarkerBytes {
		return fail(errArtifactStoreUnavailable)
	}
	var marker artifactStoreMarker
	if err = json.Unmarshal(s.marker, &marker); err != nil || marker.Version != 1 || !validArtifactID(marker.StoreID) {
		return fail(errArtifactStoreUnavailable)
	}
	canonical, err := json.Marshal(marker)
	if err != nil || !bytes.Equal(canonical, s.marker) {
		return fail(errArtifactStoreUnavailable)
	}
	if err = s.checkLocked(); err != nil {
		return fail(err)
	}
	if _, _, _, err = s.inventoryLocked(); err != nil {
		return fail(err)
	}
	// A readable marker after an uncertain initializer is not a durability
	// acknowledgement. Confirm the exact held identity, then its directory,
	// and recheck ownership. This does not confirm artifact payload durability.
	if err = s.lock.Sync(); err != nil {
		return fail(errArtifactStoreUnavailable)
	}
	if err = s.dir.Sync(); err != nil {
		return fail(errArtifactStoreUnavailable)
	}
	if err = s.checkLocked(); err != nil {
		return fail(err)
	}
	return s, nil
}

func privateArtifactDirectory(info os.FileInfo) error {
	if info == nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return errArtifactStoreUnavailable
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) {
		return errArtifactStoreUnavailable
	}
	return nil
}
func privateArtifactInfo(info os.FileInfo) error {
	if info == nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return errArtifactStoreUnavailable
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
		return errArtifactStoreUnavailable
	}
	return nil
}
func privateArtifactFile(file *os.File) (os.FileInfo, error) {
	info, err := file.Stat()
	if err != nil || privateArtifactInfo(info) != nil {
		return nil, errArtifactStoreUnavailable
	}
	return info, nil
}

func (s *artifactStore) checkLocked() error {
	if s.closed || s.failed || s.lock == nil {
		return errArtifactStoreUnavailable
	}
	namedDir, err := os.Lstat(s.path)
	if err != nil || privateArtifactDirectory(namedDir) != nil {
		return errArtifactStoreUnavailable
	}
	heldDir, err := s.dir.Stat()
	if err != nil || privateArtifactDirectory(heldDir) != nil || !os.SameFile(namedDir, heldDir) {
		return errArtifactStoreUnavailable
	}
	named, err := s.root.Lstat(artifactLockName)
	if err != nil || privateArtifactInfo(named) != nil {
		return errArtifactStoreUnavailable
	}
	held, err := privateArtifactFile(s.lock)
	if err != nil || !os.SameFile(named, held) || held.Size() != int64(len(s.marker)) {
		return errArtifactStoreUnavailable
	}
	contents, err := io.ReadAll(io.NewSectionReader(s.lock, 0, maxArtifactMarkerBytes+1))
	if err != nil || !bytes.Equal(contents, s.marker) {
		return errArtifactStoreUnavailable
	}
	return nil
}

// A finite flat scan counts every byte, including unreadable artifact envelopes
// and pending/orphan files. Content validity never implies ready attachment.
func (s *artifactStore) inventoryLocked() ([]artifactStoredFile, int64, int, error) {
	dir, err := s.root.Open(".")
	if err != nil {
		return nil, 0, 0, errArtifactStoreUnavailable
	}
	defer dir.Close()
	var files []artifactStoredFile
	var total int64
	count := 0
	seenLock := false
	for {
		entries, readErr := dir.ReadDir(128)
		for _, entry := range entries {
			count++
			if count > maxArtifactStoreEntries {
				return nil, 0, 0, errArtifactStoreUnavailable
			}
			name := entry.Name()
			info, err := s.root.Lstat(name)
			if err != nil || privateArtifactInfo(info) != nil || info.Size() < 0 {
				return nil, 0, 0, errArtifactStoreUnavailable
			}
			if name == artifactLockName {
				if info.Size() > maxArtifactMarkerBytes {
					return nil, 0, 0, errArtifactStoreUnavailable
				}
				seenLock = true
			} else {
				suffix := ".json"
				pending := false
				if strings.HasSuffix(name, ".pending") {
					suffix = ".pending"
					pending = true
				}
				id := strings.TrimSuffix(name, suffix)
				if !strings.HasSuffix(name, suffix) || !validArtifactID(id) || info.Size() > maxArtifactEncodedBytes {
					return nil, 0, 0, errArtifactStoreUnavailable
				}
				files = append(files, artifactStoredFile{store: s, artifactID: id, pending: pending, size: info.Size(), modified: info.ModTime(), name: name, info: info})
			}
			if info.Size() > maxArtifactStoreBytes-total {
				return nil, 0, 0, errArtifactStoreUnavailable
			}
			total += info.Size()
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, 0, 0, errArtifactStoreUnavailable
		}
	}
	if !seenLock {
		return nil, 0, 0, errArtifactStoreUnavailable
	}
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })
	return files, total, count, nil
}

// The phase hook is nil outside tests. It injects bounded faults/blocking at
// actual I/O boundaries without replacing filesystem behavior with a framework.
type artifactStorePhase string

const (
	artifactAfterCreate         artifactStorePhase = "after_create"
	artifactBeforeWrite         artifactStorePhase = "before_write"
	artifactBeforeFileSync      artifactStorePhase = "before_file_sync"
	artifactBeforeClose         artifactStorePhase = "before_close"
	artifactBeforeRename        artifactStorePhase = "before_rename"
	artifactAfterRename         artifactStorePhase = "after_rename"
	artifactBeforeDirectorySync artifactStorePhase = "before_directory_sync"
	artifactBeforeRemove        artifactStorePhase = "before_remove"
	artifactAfterRemove         artifactStorePhase = "after_remove"
	artifactBeforeDeleteSync    artifactStorePhase = "before_delete_sync"
)

func (s *artifactStore) atPhase(phase artifactStorePhase, file *os.File) error {
	if s.testHook != nil {
		return s.testHook(phase, file)
	}
	return nil
}

// Put acknowledges durable bytes only. Its caller must first durably persist a
// publishing permit for ref, and separately commit ready under current control
// and visibility ownership. No store success can replace those gates.
func (s *artifactStore) Put(handle artifactReservation, encoded []byte, ref artifactReference, descriptor contentIdentityDescriptor) error {
	_, err := s.PutWithDisposition(handle, encoded, ref, descriptor)
	return err
}

// PutWithDisposition reports this invocation's actual lease transition under
// the same mutex as I/O. A deadline error alone cannot distinguish a retained
// reservation from a fully durable orphan whose reservation was consumed.
func (s *artifactStore) PutWithDisposition(handle artifactReservation, encoded []byte, ref artifactReference, descriptor contentIdentityDescriptor) (artifactWriteDisposition, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lease, leaseErr := s.leaseLocked(handle)
	err := s.putLocked(handle, encoded, ref, descriptor)
	if leaseErr != nil {
		return artifactWriteRefused, err
	}
	if s.leases[handle.token] != lease {
		// putLocked removes only this valid lease, after durable readback.
		return artifactWriteDurable, err
	}
	if !s.failed && !s.closed && lease.created == nil {
		return artifactWriteUnstarted, err
	}
	return artifactWriteRetained, err
}

func (s *artifactStore) putLocked(handle artifactReservation, encoded []byte, ref artifactReference, descriptor contentIdentityDescriptor) error {
	if err := s.checkLocked(); err != nil {
		return s.poison()
	}
	lease, err := s.leaseLocked(handle)
	if err != nil {
		return err
	}
	req := lease.request
	binding := ref.Publication
	if lease.created != nil || len(encoded) == 0 || len(encoded) > maxArtifactEncodedBytes || int64(len(encoded)) > req.MaximumBytes || binding.ArtifactID != lease.artifactID || binding.ExecutionID != req.ExecutionID || binding.Generation != req.Generation || ref.ContentKey != req.ContentKey || binding.Deadline.After(req.Deadline) || !s.now().Before(binding.Deadline) || !s.now().Before(req.Deadline) {
		return errArtifactStoreLease
	}
	// Copy before validation/write. Callers must not mutate concurrently during
	// the copy, as with other Go byte-slice APIs; later mutations cannot alter I/O.
	owned := append([]byte(nil), encoded...)
	if _, err := validateEncodedArtifact(owned, ref, descriptor, s.now()); err != nil {
		return err
	}
	files, disk, entries, err := s.inventoryLocked()
	if err != nil {
		return s.poison()
	}
	if _, _, err = s.chargeLocked(files, disk, entries); err != nil {
		return s.poison()
	}
	pending, final := lease.artifactID+".pending", lease.artifactID+".json"
	if _, err := s.root.Lstat(final); !errors.Is(err, os.ErrNotExist) {
		return s.poison()
	}
	file, err := s.root.OpenFile(pending, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return s.poison()
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()
	lease.created, err = privateArtifactFile(file)
	if err != nil {
		return s.poison()
	}
	if s.atPhase(artifactAfterCreate, file) != nil || s.atPhase(artifactBeforeWrite, file) != nil {
		return s.poison()
	}
	n, err := file.Write(owned)
	if err != nil || n != len(owned) {
		return s.poison()
	}
	// Creation predates our own write and cannot supply its mtime baseline.
	// Capture completed-write metadata before any later I/O/fault phase.
	written, err := privateArtifactFile(file)
	if err != nil || !os.SameFile(written, lease.created) || written.Size() != int64(len(owned)) {
		return s.poison()
	}
	if s.atPhase(artifactBeforeFileSync, file) != nil || file.Sync() != nil {
		return s.poison()
	}
	if s.atPhase(artifactBeforeClose, file) != nil {
		return s.poison()
	}
	err = file.Close()
	closed = true
	if err != nil {
		return s.poison()
	}
	if s.atPhase(artifactBeforeRename, nil) != nil || s.checkLocked() != nil {
		return s.poison()
	}
	if err = s.sameStoredInode(pending, written, int64(len(owned))); err != nil {
		return s.poison()
	}
	if _, err = s.root.Lstat(final); !errors.Is(err, os.ErrNotExist) {
		return s.poison()
	}
	// Root.Rename can replace a target. Under our exclusive store ownership the
	// just-checked generated target cannot be created by another legitimate writer.
	if err = s.root.Rename(pending, final); err != nil {
		return s.poison()
	}
	if s.atPhase(artifactAfterRename, nil) != nil || s.sameStoredInode(final, written, int64(len(owned))) != nil {
		return s.poison()
	}
	if s.atPhase(artifactBeforeDirectorySync, s.dir) != nil || s.dir.Sync() != nil {
		return s.poison()
	}
	if s.checkLocked() != nil || s.verifyWrittenArtifact(final, written, owned) != nil || s.checkLocked() != nil {
		return s.poison()
	}
	// Rename, directory fsync and bounded readback have completed. The final file now carries the
	// actual occupancy; any unused reservation is released, even if too late for
	// publication. A late durable orphan never grants ready.
	delete(s.leases, handle.token)
	if !s.now().Before(binding.Deadline) || !s.now().Before(req.Deadline) {
		return errArtifactStoreLease
	}
	return nil
}

func (s *artifactStore) sameStoredInode(name string, expected os.FileInfo, size int64) error {
	info, err := s.root.Lstat(name)
	if err != nil || privateArtifactInfo(info) != nil || !os.SameFile(info, expected) || info.Size() != size || !info.ModTime().Equal(expected.ModTime()) {
		return errArtifactStoreUnavailable
	}
	return nil
}

// verifyWrittenArtifact checks the actual final bytes against the validated
// private copy before acknowledging durability. Streaming at most len(owned)+1
// bytes also detects content mutation whose mtime was restored. This is an
// integrity check at this boundary, not authentication of a compromised host
// or a guarantee against mutation after the final verification.
func (s *artifactStore) verifyWrittenArtifact(name string, written os.FileInfo, owned []byte) error {
	file, err := s.root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errArtifactStoreUnavailable
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()
	info, err := privateArtifactFile(file)
	if err != nil || !os.SameFile(info, written) || info.Size() != int64(len(owned)) || !info.ModTime().Equal(written.ModTime()) || s.sameStoredInode(name, written, int64(len(owned))) != nil {
		return errArtifactStoreUnavailable
	}
	expected := sha256.Sum256(owned)
	actual := sha256.New()
	n, err := io.Copy(actual, io.LimitReader(file, int64(len(owned))+1))
	if err != nil || n != int64(len(owned)) || !bytes.Equal(actual.Sum(nil), expected[:]) {
		return errArtifactStoreUnavailable
	}
	after, err := privateArtifactFile(file)
	if err != nil || after.Size() != info.Size() || !after.ModTime().Equal(written.ModTime()) || s.sameStoredInode(name, written, int64(len(owned))) != nil {
		return errArtifactStoreUnavailable
	}
	err = file.Close()
	closed = true
	if err != nil {
		return errArtifactStoreUnavailable
	}
	return s.sameStoredInode(name, written, int64(len(owned)))
}

// Read accepts only a reference selected by a committed ready attachment. It
// neither locates compatible artifacts nor establishes caller/public visibility.
func (s *artifactStore) Read(ref artifactReference, descriptor contentIdentityDescriptor) (restoredArtifact, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkLocked(); err != nil {
		return restoredArtifact{}, s.poison()
	}
	if !validArtifactID(ref.Publication.ArtifactID) {
		return restoredArtifact{}, errArtifact
	}
	name := ref.Publication.ArtifactID + ".json"
	file, err := s.root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return restoredArtifact{}, errArtifactStoreMissing
	}
	if err != nil {
		return restoredArtifact{}, s.poison()
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()
	info, err := privateArtifactFile(file)
	if err != nil || info.Size() < 0 || info.Size() > maxArtifactEncodedBytes {
		return restoredArtifact{}, s.poison()
	}
	if s.sameStoredInode(name, info, info.Size()) != nil {
		return restoredArtifact{}, s.poison()
	}
	data, err := io.ReadAll(io.LimitReader(file, maxArtifactEncodedBytes+1))
	if err != nil || int64(len(data)) != info.Size() || len(data) > maxArtifactEncodedBytes {
		return restoredArtifact{}, s.poison()
	}
	after, err := privateArtifactFile(file)
	if err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) || s.sameStoredInode(name, info, info.Size()) != nil {
		return restoredArtifact{}, s.poison()
	}
	err = file.Close()
	closed = true
	if err != nil || s.checkLocked() != nil {
		return restoredArtifact{}, s.poison()
	}
	return restoreAcceptedArtifact(data, ref, descriptor, s.now())
}

// DeleteDetached requires the caller to have durably removed every attachment
// (or established an unreferenced orphan) before calling. Age/TTL, capacity and
// successful decoding never authorize deletion here. Files are not auto-erased.
func (s *artifactStore) DeleteDetached(candidate artifactStoredFile) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkLocked(); err != nil {
		return s.poison()
	}
	suffix := ".json"
	if candidate.pending {
		suffix = ".pending"
	}
	if candidate.store != s || !validArtifactID(candidate.artifactID) || candidate.name != candidate.artifactID+suffix || candidate.info == nil {
		return errArtifactStoreLease
	}
	for _, lease := range s.leases {
		if lease.artifactID == candidate.artifactID {
			return errArtifactStoreLease
		}
	}
	if s.atPhase(artifactBeforeRemove, nil) != nil {
		return s.poison()
	}
	info, err := s.root.Lstat(candidate.name)
	if errors.Is(err, os.ErrNotExist) {
		return errArtifactStoreMissing
	}
	if err != nil || privateArtifactInfo(info) != nil || !os.SameFile(info, candidate.info) || info.Size() != candidate.size || !info.ModTime().Equal(candidate.modified) {
		return s.poison()
	}
	if err = s.root.Remove(candidate.name); err != nil {
		return s.poison()
	}
	if s.atPhase(artifactAfterRemove, nil) != nil || s.atPhase(artifactBeforeDeleteSync, s.dir) != nil || s.dir.Sync() != nil || s.checkLocked() != nil {
		return s.poison()
	}
	return nil
}
