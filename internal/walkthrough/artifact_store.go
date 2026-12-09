package walkthrough

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"sync"
	"time"
)

const (
	maxArtifactStoreBytes   int64 = 128 << 20
	maxArtifactStoreEntries       = 4096
	maxArtifactStoreLeases        = 64
)

var (
	errArtifactStoreUnavailable = errors.New("walkthrough: artifact store unavailable")
	errArtifactStoreLocked      = errors.New("walkthrough: artifact store already owned")
	errArtifactStoreCapacity    = errors.New("walkthrough: artifact storage capacity exhausted")
	errArtifactStoreLease       = errors.New("walkthrough: invalid artifact reservation")
	errArtifactStoreMissing     = errors.New("walkthrough: artifact unavailable")
)

type artifactReservationRequest struct {
	ExecutionID  string
	Generation   uint64
	ContentKey   string
	MaximumBytes int64
	Deadline     time.Time
}
type artifactReservation struct {
	store             *artifactStore
	token, artifactID string
}
type artifactWriteDisposition uint8

const (
	// Refused never grants ownership, including for an already consumed handle.
	artifactWriteRefused artifactWriteDisposition = iota
	// Unstarted retains a healthy, uncreated reservation that Release can consume.
	artifactWriteUnstarted
	// Retained preserves capacity after uncertainty; it is not permission to release.
	artifactWriteRetained
	// Durable means this call consumed its lease after fsync/readback, even if late.
	artifactWriteDurable
)

type artifactLeaseState struct {
	request    artifactReservationRequest
	artifactID string
	created    os.FileInfo
}
type artifactStoredFile struct {
	store      *artifactStore
	artifactID string
	pending    bool
	size       int64
	modified   time.Time
	name       string
	info       os.FileInfo
}

// artifactStore owns storage capacity and durable bytes, never ready state,
// visibility, provider admission or accounting. A reservation is process-local;
// after restart v1 interrupts old executions rather than resuming their work.
type artifactStore struct {
	mu             sync.Mutex
	root           *os.Root
	dir, lock      *os.File
	path           string
	marker         []byte
	now            func() time.Time
	leases         map[string]*artifactLeaseState
	closed, failed bool
	testHook       func(artifactStorePhase, *os.File) error
}

func artifactRandomID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}

// Reserve must precede any future paid dispatch. MaximumBytes must cover all
// future encoded growth, not just the source/draft already acquired. J2b owns
// the prepaid sizing proof and the durable execution/permit lifecycle.
func (s *artifactStore) Reserve(req artifactReservationRequest) (artifactReservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkLocked(); err != nil {
		return artifactReservation{}, s.poison()
	}
	if !idPattern.MatchString(req.ExecutionID) || req.Generation == 0 || !validSHA256Digest(req.ContentKey) || req.MaximumBytes <= 0 || req.MaximumBytes > maxArtifactEncodedBytes || !req.Deadline.After(s.now()) || req.Deadline.Sub(s.now()) > maxArtifactTTL {
		return artifactReservation{}, errArtifactStoreLease
	}
	files, bytes, entries, err := s.inventoryLocked()
	if err != nil {
		return artifactReservation{}, s.poison()
	}
	bytes, entries, err = s.chargeLocked(files, bytes, entries)
	if err != nil {
		return artifactReservation{}, s.poison()
	}
	if len(s.leases) >= maxArtifactStoreLeases || entries >= maxArtifactStoreEntries || req.MaximumBytes > maxArtifactStoreBytes-bytes {
		return artifactReservation{}, errArtifactStoreCapacity
	}
	for attempt := 0; attempt < 8; attempt++ {
		id, err := artifactRandomID()
		if err != nil {
			return artifactReservation{}, s.poison()
		}
		exists := false
		for _, f := range files {
			exists = exists || f.artifactID == id
		}
		for _, l := range s.leases {
			exists = exists || l.artifactID == id
		}
		if exists {
			continue
		}
		token, err := artifactRandomID()
		if err != nil {
			return artifactReservation{}, s.poison()
		}
		if _, exists := s.leases[token]; exists {
			continue
		}
		s.leases[token] = &artifactLeaseState{request: req, artifactID: id}
		return artifactReservation{store: s, token: token, artifactID: id}, nil
	}
	return artifactReservation{}, errArtifactStoreUnavailable
}

// Rebind transfers prepaid capacity without releasing it. The caller must have
// acknowledged the execution transition; this store does not grant execution or
// publication permission. Old expiry does not undo a previously committed claim.
func (s *artifactStore) Rebind(handle artifactReservation, expected artifactReservationRequest, generation uint64, deadline time.Time) (artifactReservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkLocked(); err != nil {
		return artifactReservation{}, s.poison()
	}
	lease, err := s.leaseLocked(handle)
	if err != nil {
		return artifactReservation{}, err
	}
	now := s.now()
	want := expected
	want.Deadline = lease.request.Deadline
	if lease.created != nil || lease.request != want || !expected.Deadline.Equal(lease.request.Deadline) || generation == 0 || generation < lease.request.Generation || (deadline.UTC().Year() < 1 || deadline.UTC().Year() > 9999) || !deadline.After(now) || deadline.Sub(now) > maxArtifactTTL {
		return artifactReservation{}, errArtifactStoreLease
	}
	for attempt := 0; attempt < 8; attempt++ {
		token, err := artifactRandomID()
		if err != nil {
			return artifactReservation{}, s.poison()
		}
		if _, exists := s.leases[token]; exists {
			continue
		}
		lease.request.Generation = generation
		lease.request.Deadline = deadline
		delete(s.leases, handle.token)
		s.leases[token] = lease
		return artifactReservation{store: s, token: token, artifactID: handle.artifactID}, nil
	}
	return artifactReservation{}, errArtifactStoreUnavailable
}

func (s *artifactStore) leaseLocked(handle artifactReservation) (*artifactLeaseState, error) {
	if handle.store != s {
		return nil, errArtifactStoreLease
	}
	lease, ok := s.leases[handle.token]
	if !ok || lease.artifactID != handle.artifactID {
		return nil, errArtifactStoreLease
	}
	return lease, nil
}

func (s *artifactStore) Release(handle artifactReservation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkLocked(); err != nil {
		return s.poison()
	}
	lease, err := s.leaseLocked(handle)
	if err != nil {
		return err
	}
	// Never refund a reservation covering a created or ambiguously written file.
	if lease.created != nil {
		return errArtifactStoreLease
	}
	delete(s.leases, handle.token)
	return nil
}

// Inventory reports bytes only, never an accepted story or a trusted reference.
func (s *artifactStore) Inventory() ([]artifactStoredFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkLocked(); err != nil {
		return nil, s.poison()
	}
	files, bytes, entries, err := s.inventoryLocked()
	if err != nil {
		return nil, s.poison()
	}
	if _, _, err = s.chargeLocked(files, bytes, entries); err != nil {
		return nil, s.poison()
	}
	return files, nil
}

// A lease's verified pending (or just-renamed) inode consumes its reservation.
// No file is omitted or counted twice, and no remaining maximum is released
// until successful publication or explicit release of an unstarted lease.
func (s *artifactStore) chargeLocked(files []artifactStoredFile, bytes int64, entries int) (int64, int, error) {
	for _, lease := range s.leases {
		covered := int64(0)
		coveredEntry := false
		if lease.created != nil {
			for _, file := range files {
				if file.artifactID == lease.artifactID && os.SameFile(file.info, lease.created) {
					if coveredEntry {
						return 0, 0, errArtifactStoreUnavailable
					}
					covered = file.size
					coveredEntry = true
				}
			}
			if !coveredEntry || covered > lease.request.MaximumBytes {
				return 0, 0, errArtifactStoreUnavailable
			}
		}
		extra := lease.request.MaximumBytes - covered
		if extra > maxArtifactStoreBytes-bytes {
			return 0, 0, errArtifactStoreUnavailable
		}
		bytes += extra
		if !coveredEntry {
			entries++
		}
		if entries > maxArtifactStoreEntries {
			return 0, 0, errArtifactStoreUnavailable
		}
	}
	return bytes, entries, nil
}

func (s *artifactStore) poison() error { s.failed = true; return errArtifactStoreUnavailable }

func (s *artifactStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var errs []error
	// Closing only our descriptor releases our flock; a failed second opener
	// must not explicitly unlock another descriptor's ownership.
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
