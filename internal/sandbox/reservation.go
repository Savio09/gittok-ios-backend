package sandbox

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	bolt "go.etcd.io/bbolt"
)

const experimentMicros int64 = 5_000_000
const experimentTransfer int64 = 1 << 30
const maxRequests = 256

var (
	ErrBudget     = errors.New("experiment allowance exceeded")
	ErrUnresolved = errors.New("another sandbox operation needs reconciliation")
	ErrConflict   = errors.New("request key previously used for different content")
	errHistory    = errors.New("experiment history unavailable")
)

// Exposure is the controller's qualified worst-case quote, including cleanup
// and storage. Client estimates and actual billing never set these values.
type Exposure struct {
	MaxMicros     int64 `json:"max_micros"`
	TransferBytes int64 `json:"transfer_bytes"`
}

func (q Exposure) valid() bool {
	return q.MaxMicros > 0 && q.MaxMicros <= experimentMicros && q.TransferBytes > 0 && q.TransferBytes <= 250<<20
}

type reservation struct {
	Content string   `json:"content"`
	Quote   Exposure `json:"quote"`
	Removed bool     `json:"removed"`
}
type experimentState struct {
	Attempts map[string]reservation `json:"attempts"`
	Requests map[string]string      `json:"requests"`
}

var bucketName = []byte("sav53-azure-static-web-v1")
var stateKey = []byte("history")

// Experiment is local to one explicitly initialized experiment directory.
// Its operation IDs are internal handles, never account authorization tokens.
type Experiment struct {
	db      *bolt.DB
	witness *os.File
}

// InitExperiment exclusively creates a new private directory. An interrupted
// setup or lost database inside an existing directory cannot reset the budget.
func InitExperiment(dir string) (*Experiment, error) {
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, err
	}
	return openExperiment(dir, true)
}
func OpenExperiment(dir string) (*Experiment, error) { return openExperiment(dir, false) }

func openExperiment(dir string, init bool) (*Experiment, error) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, errHistory
	}
	filename := filepath.Join(dir, "reservations.db")
	options := &bolt.Options{Timeout: 250 * time.Millisecond, OpenFile: func(p string, flags int, mode os.FileMode) (*os.File, error) {
		flags |= syscall.O_NOFOLLOW
		if init {
			flags |= os.O_EXCL
		} else {
			flags &^= os.O_CREATE
		}
		file, err := os.OpenFile(p, flags, mode)
		if err != nil {
			return nil, err
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || (!init && info.Size() == 0) {
			file.Close()
			return nil, errHistory
		}
		return file, nil
	}}
	db, err := bolt.Open(filename, 0600, options)
	if err != nil {
		return nil, err
	}
	flags := os.O_RDWR | os.O_APPEND | syscall.O_NOFOLLOW
	if init {
		flags |= os.O_CREATE | os.O_EXCL
	}
	witness, err := os.OpenFile(filepath.Join(dir, "reservations.witness"), flags, 0600)
	if err != nil {
		db.Close()
		return nil, err
	}
	store := &Experiment{db: db, witness: witness}
	if init {
		err = db.Update(func(tx *bolt.Tx) error {
			b, err := tx.CreateBucket(bucketName)
			if err != nil {
				return err
			}
			return store.writeState(b, experimentState{Attempts: map[string]reservation{}, Requests: map[string]string{}})
		})
		for _, d := range []string{dir, filepath.Dir(dir)} {
			if err != nil {
				break
			}
			var fd *os.File
			fd, err = os.Open(d)
			if err == nil {
				err = fd.Sync()
				fd.Close()
			}
		}
	} else {
		err = db.View(func(tx *bolt.Tx) error { _, err := store.readState(tx.Bucket(bucketName)); return err })
	}
	if err != nil {
		store.Close()
		return nil, err
	}
	return store, nil
}
func (s *Experiment) Close() error { return errors.Join(s.db.Close(), s.witness.Close()) }

// BudgetSummary counts each attempt once, including its full quote after teardown.
type BudgetSummary struct {
	LimitMicros           int64 `json:"limit_usd_micros"`
	ReservedMicros        int64 `json:"reserved_usd_micros"`
	ReservedTransferBytes int64 `json:"reserved_transfer_bytes"`
	Attempts              int   `json:"attempts"`
	Unresolved            int   `json:"unresolved_attempts"`
}

func (s *Experiment) Budget() (BudgetSummary, error) {
	summary := BudgetSummary{LimitMicros: experimentMicros}
	err := s.db.View(func(tx *bolt.Tx) error {
		state, err := s.readState(tx.Bucket(bucketName))
		if err != nil {
			return err
		}
		summary.Attempts = len(state.Attempts)
		for _, attempt := range state.Attempts {
			if !attempt.Quote.valid() {
				return errHistory
			}
			summary.ReservedMicros += attempt.Quote.MaxMicros
			summary.ReservedTransferBytes += attempt.Quote.TransferBytes
			if !attempt.Removed {
				summary.Unresolved++
			}
		}
		return nil
	})
	if err != nil {
		return BudgetSummary{}, err
	}
	return summary, nil
}

// A checksum also covers the data pages containing the bounded state.
func (store *Experiment) writeState(b *bolt.Bucket, s experimentState) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	if err := b.Put(stateKey, append(sum[:], data...)); err != nil {
		return err
	}
	// Sync the independent witness before the database may acknowledge the
	// transaction. If only one write survives, opening or admitting fails.
	if _, err := store.witness.Write(sum[:]); err != nil {
		return err
	}
	return store.witness.Sync()
}
func (store *Experiment) readState(b *bolt.Bucket) (experimentState, error) {
	var s experimentState
	if b == nil {
		return s, errHistory
	}
	raw := b.Get(stateKey)
	if len(raw) <= sha256.Size || len(raw) > 256<<10 {
		return s, errHistory
	}
	data := raw[sha256.Size:]
	sum := sha256.Sum256(data)
	info, err := store.witness.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() < sha256.Size || info.Size()%sha256.Size != 0 || info.Size() > int64((2*maxRequests+1)*sha256.Size) {
		return s, errHistory
	}
	pathInfo, err := os.Lstat(store.witness.Name())
	if err != nil || !os.SameFile(info, pathInfo) {
		return s, errHistory
	}
	var latest [sha256.Size]byte
	if _, err := store.witness.ReadAt(latest[:], info.Size()-sha256.Size); err != nil || latest != sum {
		return s, errHistory
	}
	if subtle.ConstantTimeCompare(sum[:], raw[:sha256.Size]) != 1 || json.Unmarshal(data, &s) != nil || s.Attempts == nil || s.Requests == nil || len(s.Requests) > maxRequests || len(s.Attempts) > len(s.Requests) {
		return s, errHistory
	}
	return s, nil
}

// ReservationID reads an existing intent without granting permission to create.
func (store *Experiment) ReservationID(principal, key, content string) (string, error) {
	var id string
	err := store.db.View(func(tx *bolt.Tx) error {
		st, err := store.readState(tx.Bucket(bucketName))
		if err != nil {
			return err
		}
		id = st.Requests[requestDigest(principal, key)]
		r, ok := st.Attempts[id]
		if !ok || r.Content != content {
			return ErrConflict
		}
		return nil
	})
	return id, err
}

func requestDigest(principal, key string) string {
	request, _ := json.Marshal([2]string{principal, key})
	return fmt.Sprintf("%x", sha256.Sum256(request))
}

// Reserve atomically associates the account/request key, stable operation ID
// and permanent maximum charge. Only the caller receiving fresh=true may
// send the initial create. After a lost response or restart, inspect that ID.
// Content is the controller-computed hash of the full immutable capture inputs.
func (s *Experiment) Reserve(principal, key, content string, quote Exposure) (id string, fresh bool, err error) {
	if principal == "" || len(principal) > 256 || key == "" || len(key) > 256 || !canonicalHex(content, 32) {
		return "", false, ErrInvalidReview
	}
	requestID := requestDigest(principal, key)
	err = s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketName)
		st, err := s.readState(b)
		if err != nil {
			return err
		}
		if existing, ok := st.Requests[requestID]; ok {
			r, ok := st.Attempts[existing]
			if !ok {
				return errHistory
			}
			if r.Content != content {
				return ErrConflict
			}
			id = existing
			return nil
		}
		if !quote.valid() || len(st.Requests) >= maxRequests {
			return ErrBudget
		}
		var reserved, transferred int64
		for existing, r := range st.Attempts {
			if !r.Quote.valid() {
				return errHistory
			}
			reserved += r.Quote.MaxMicros
			transferred += r.Quote.TransferBytes
			if r.Removed {
				continue
			}
			if r.Content != content {
				return ErrUnresolved
			}
			id = existing
		}
		if id == "" {
			if reserved+quote.MaxMicros > experimentMicros || transferred+quote.TransferBytes > experimentTransfer {
				return ErrBudget
			}
			var random [16]byte
			if _, err := rand.Read(random[:]); err != nil {
				return err
			}
			id = hex.EncodeToString(random[:])
			if _, exists := st.Attempts[id]; exists {
				return errHistory
			}
			st.Attempts[id] = reservation{Content: content, Quote: quote}
			fresh = true
		}
		st.Requests[requestID] = id
		return s.writeState(b, st)
	})
	if err != nil {
		return "", false, err
	}
	return id, fresh, nil
}

// ConfirmTeardown is called only after the trusted controller has positive,
// authoritative cleanup evidence. Empty lookup, timeout or media expiry
// must never call it. Teardown preserves all reserved dollars and bytes.
func (s *Experiment) ConfirmTeardown(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketName)
		st, err := s.readState(b)
		if err != nil {
			return err
		}
		r, ok := st.Attempts[id]
		if !ok {
			return errHistory
		}
		if r.Removed {
			return nil
		}
		r.Removed = true
		st.Attempts[id] = r
		return s.writeState(b, st)
	})
}
