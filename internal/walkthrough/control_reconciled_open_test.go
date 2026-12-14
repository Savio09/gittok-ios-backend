package walkthrough

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func reconciledOpenFixture(t *testing.T) controlOwnersFixture {
	t.Helper()
	f := controlOwners(t)
	s, err := initializeControlStore(f.path, f.ledger, f.artifacts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ownerHandle(); err == nil {
		t.Fatal("Initialize minted reconciled owner")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return f
}
func reconciledFixtureSnapshot(t *testing.T, f controlOwnersFixture) controlSnapshot {
	t.Helper()
	s, err := decodeControlSnapshot(mustControlBytes(t, f.path))
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func writeReconciledFixture(t *testing.T, f controlOwnersFixture, s controlSnapshot) {
	t.Helper()
	raw, err := encodeControlSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}
func checkReconciledHandle(s *controlStore, h controlOwner) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checkOwnerHandleLocked(h)
}
func TestControlReconciledOpenAtomicReductionAndOwner(t *testing.T) {
	f := reconciledOpenFixture(t)
	prior := reconciledFixtureSnapshot(t, f)
	e := controlExecutionFixture()
	e.Calls = []controlCall{controlCallFixture()}
	a := controlAttachedIntentFixture(e, 1)
	b := controlAttachedIntentFixture(e, 2)
	b.State = "cancelled"
	b.Interest = "cancelled"
	b.Terminal = b.Updated
	prior.Executions = []controlExecution{e}
	prior.Intents = []controlIntent{a, b, controlIntentFixture(3)}
	writeReconciledFixture(t, f, prior)
	lock, err := os.Stat(f.path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	ledgerBefore := controlLedgerBytes(t, f.ledgerPath)
	marker := mustControlBytes(t, f.path+".lock")
	s, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, e.Created.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h, err := s.ownerHandle()
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != prior.Revision+1 || h.startRevision != got.Revision || got.Accounting.OwnerStartRevision != got.Revision || got.Executions[0].State != executionInterrupted || got.Executions[0].Calls[0].Disposition != "not_reserved" || got.Intents[0].State != "interrupted" || got.Intents[2].State != "interrupted" || !reflect.DeepEqual(got.Intents[1], b) {
		t.Fatal("partial startup reduction or wrong incarnation")
	}
	if !reflect.DeepEqual(got.Migration, prior.Migration) || !bytes.Equal(ledgerBefore, controlLedgerBytes(t, f.ledgerPath)) || !bytes.Equal(marker, mustControlBytes(t, f.path+".lock")) {
		t.Fatal("startup changed immutable evidence")
	}
	afterLock, _ := os.Stat(f.path + ".lock")
	if !os.SameFile(lock, afterLock) {
		t.Fatal("replaced lock inode")
	}
	if err := checkReconciledHandle(s, h); err != nil {
		t.Fatal(err)
	}
	if err := checkReconciledHandle(s, controlOwner{}); err == nil {
		t.Fatal("zero handle accepted")
	}
	foreign := h
	foreign.store = &controlStore{}
	if err := checkReconciledHandle(s, foreign); err == nil {
		t.Fatal("foreign owner pointer accepted")
	}
	foreign = h
	foreign.startRevision++
	if err := checkReconciledHandle(s, foreign); err == nil {
		t.Fatal("wrong incarnation accepted")
	}
	if other, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, e.Created); err != errControlStoreLocked {
		if other != nil {
			other.Close()
		}
		t.Fatalf("competing owner: %v", err)
	}
	got.Accounting.OwnerStartRevision = 0
	got.Executions[0].Calls[0].Disposition = "changed"
	if err := checkReconciledHandle(s, h); err != nil {
		t.Fatal("snapshot leaked mutation")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := checkReconciledHandle(s, h); err == nil {
		t.Fatal("closed handle valid")
	}
	raw, err := openControlStore(f.path, f.ledger, f.artifacts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ownerHandle(); err == nil {
		t.Fatal("raw Open minted incarnation from stored checkpoint")
	}
	raw.Close()
	next, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, e.Created)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	nh, err := next.ownerHandle()
	if err != nil || nh.startRevision != h.startRevision+1 {
		t.Fatalf("reopen incarnation: %v", err)
	}
	if err := checkReconciledHandle(next, h); err == nil {
		t.Fatal("old pointer accepted after reopen")
	}
	next.mu.Lock()
	next.failed = true
	next.mu.Unlock()
	if _, err := next.ownerHandle(); err == nil {
		t.Fatal("poisoned owner minted handle")
	}
}

func TestControlReconciledOpenReconcilesDriftWithoutChangingPlainOpen(t *testing.T) {
	f := reconciledOpenFixture(t)
	now := controlIntentFixture(1).Created
	first, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, now)
	if err != nil {
		t.Fatal(err)
	}
	first.Close()
	reconciliationReserve(t, f, "untracked", "responses-v1-1", 20, true)
	if plain, err := openControlStore(f.path, f.ledger, f.artifacts); err != errControlAccountingUnreconciled {
		if plain != nil {
			plain.Close()
		}
		t.Fatalf("plain Open semantics changed: %v", err)
	}
	ledger := controlLedgerBytes(t, f.ledgerPath)
	next, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, now)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	got, err := next.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Accounting.Entries) != 1 || !got.Accounting.Entries[0].GlobalReviewRequired || !next.accountingBarriers.Blocks(stableSourceIdentity{}) {
		t.Fatal("untracked settled spending escaped persisted global hold")
	}
	keys := next.accountingBarriers.GlobalKeys()
	keys[0] = "changed"
	if next.accountingBarriers.GlobalKeys()[0] == "changed" {
		t.Fatal("barrier slice aliases owner")
	}
	if !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("reconciliation wrote ledger")
	}
}

func TestControlReconciledOpenRefusalsBeforePending(t *testing.T) {
	for _, kind := range []string{"zero time", "overflow", "capacity", "bootstrap drift", "missing", "legacy", "pending", "closed ledger", "closed artifacts"} {
		t.Run(kind, func(t *testing.T) {
			f := reconciledOpenFixture(t)
			now := controlIntentFixture(1).Created
			s := reconciledFixtureSnapshot(t, f)
			switch kind {
			case "zero time":
				now = time.Time{}
			case "overflow":
				s.Revision = math.MaxUint64
				writeReconciledFixture(t, f, s)
			case "capacity":
				for n := 1; n <= 850; n++ {
					s.Intents = append(s.Intents, controlIntentFixture(n))
				}
				writeReconciledFixture(t, f, s)
			case "bootstrap drift":
				reconciliationReserve(t, f, "untracked", "responses-v1-1", 20, false)
			case "missing":
				if err := os.Remove(f.path); err != nil {
					t.Fatal(err)
				}
			case "legacy":
				if err := os.WriteFile(f.path, []byte(`{"version":2,"records":[]}`), 0600); err != nil {
					t.Fatal(err)
				}
			case "pending":
				if err := os.WriteFile(f.path+".pending", []byte("evidence"), 0600); err != nil {
					t.Fatal(err)
				}
			case "closed ledger":
				f.ledger.Close()
			case "closed artifacts":
				f.artifacts.Close()
			}
			before, _ := os.ReadFile(f.path)
			ledger := controlLedgerBytes(t, f.ledgerPath)
			marker := mustControlBytes(t, f.path+".lock")
			owner, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, now)
			if err == nil || owner != nil {
				if owner != nil {
					owner.Close()
				}
				t.Fatal("invalid startup exposed owner")
			}
			after, _ := os.ReadFile(f.path)
			if !bytes.Equal(before, after) || !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) || !bytes.Equal(marker, mustControlBytes(t, f.path+".lock")) {
				t.Fatal("refusal modified existing evidence")
			}
			if kind != "pending" {
				if _, err := os.Lstat(f.path + ".pending"); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("validation refusal created pending")
				}
			}
		})
	}
}

func TestControlReconciledOpenPersistenceFailureBoundaries(t *testing.T) {
	for _, phase := range []controlStorePhase{controlBeforeWrite, controlBeforeFileSync, controlBeforeClose, controlBeforeRename, controlAfterRename, controlBeforeDirectorySync, controlBeforeReadback, controlBeforeReturn} {
		t.Run(string(phase), func(t *testing.T) {
			f := reconciledOpenFixture(t)
			before := mustControlBytes(t, f.path)
			ledger := controlLedgerBytes(t, f.ledgerPath)
			writing, hit := false, false
			s, err := constructReconciledControlStore(f.path, f.ledger, f.artifacts, controlIntentFixture(1).Created, func(p controlStorePhase, _ *os.File) error {
				if p == controlBeforeWrite {
					writing = true
				}
				if writing && p == phase {
					hit = true
					return errors.New("injected persistence failure")
				}
				return nil
			})
			if !hit || err == nil || s != nil {
				if s != nil {
					s.Close()
				}
				t.Fatal("failure exposed owner")
			}
			committed := phase == controlAfterRename || phase == controlBeforeDirectorySync || phase == controlBeforeReadback || phase == controlBeforeReturn
			if !committed && !bytes.Equal(before, mustControlBytes(t, f.path)) {
				t.Fatal("pre-rename failure replaced baseline")
			}
			again, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, controlIntentFixture(1).Created)
			if committed {
				if err != nil {
					t.Fatal(err)
				}
				snap, _ := again.Snapshot()
				if snap.Revision != 3 {
					t.Fatal("ambiguous reopen did not establish fresh revision")
				}
				again.Close()
			} else {
				if err == nil {
					again.Close()
					t.Fatal("pending evidence reopened")
				}
				if _, err := os.Stat(f.path + ".pending"); err != nil {
					t.Fatal("lost pending evidence")
				}
			}
			if !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("failure/reopen wrote ledger")
			}
		})
	}
}

func TestControlReconciledOpenRealIOFailures(t *testing.T) {
	for _, kind := range []string{"partial write", "write", "file sync", "close", "directory sync"} {
		t.Run(kind, func(t *testing.T) {
			f := reconciledOpenFixture(t)
			writing := false
			ledger := controlLedgerBytes(t, f.ledgerPath)
			owner, err := constructReconciledControlStore(f.path, f.ledger, f.artifacts, controlIntentFixture(1).Created, func(p controlStorePhase, file *os.File) error {
				if p == controlBeforeWrite {
					writing = true
				}
				if !writing {
					return nil
				}
				if kind == "partial write" && p == controlBeforeWrite {
					if _, err := file.Write([]byte(`{"snapshot":`)); err != nil {
						t.Fatal(err)
					}
					return io.ErrShortWrite
				}
				if kind == "write" && p == controlBeforeWrite || kind == "file sync" && p == controlBeforeFileSync || kind == "close" && p == controlBeforeClose || kind == "directory sync" && p == controlBeforeDirectorySync {
					return file.Close()
				}
				return nil
			})
			if err == nil || owner != nil {
				if owner != nil {
					owner.Close()
				}
				t.Fatal("real I/O failure acknowledged")
			}
			if !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("failure wrote ledger")
			}
		})
	}
}

func TestControlReconciledOpenDependencyAndFinalIntegrityChecks(t *testing.T) {
	for _, phase := range []controlStorePhase{controlBeforeRename, controlBeforeReadback, controlBeforeReturn} {
		for _, kind := range []string{"inventory", "ledger close", "artifact close", "ledger lock", "artifact lock", "target replace", "marker replace", "pending"} {
			t.Run(string(phase)+"/"+kind, func(t *testing.T) {
				f := reconciledOpenFixture(t)
				hit := false
				var ledgerAfter []byte
				owner, err := constructReconciledControlStore(f.path, f.ledger, f.artifacts, controlIntentFixture(1).Created, func(p controlStorePhase, _ *os.File) error {
					if p != phase {
						return nil
					}
					hit = true
					switch kind {
					case "inventory":
						reconciliationReserve(t, f, "concurrent", "responses-v1-1", 20, false)
					case "ledger close":
						f.ledger.Close()
					case "artifact close":
						f.artifacts.Close()
					case "ledger lock", "artifact lock", "target replace", "marker replace", "pending":
						path := f.path
						switch kind {
						case "ledger lock":
							path = f.ledgerPath + ".lock"
						case "artifact lock":
							path = filepath.Join(f.artifactPath, artifactLockName)
						case "marker replace":
							path = f.path + ".lock"
						case "pending":
							path = f.path + ".pending"
						}
						data, readErr := os.ReadFile(path)
						if readErr != nil && kind != "pending" {
							t.Fatal(readErr)
						}
						if kind == "pending" && readErr != nil {
							data = []byte("foreign pending")
						}
						if err := os.WriteFile(path+".replacement", data, 0600); err != nil {
							t.Fatal(err)
						}
						if err := os.Rename(path+".replacement", path); err != nil {
							t.Fatal(err)
						}
					}
					ledgerAfter = controlLedgerBytes(t, f.ledgerPath)
					return nil
				})
				if !hit || err == nil || owner != nil {
					if owner != nil {
						owner.Close()
					}
					t.Fatal("changed evidence exposed owner")
				}
				if !bytes.Equal(ledgerAfter, controlLedgerBytes(t, f.ledgerPath)) {
					t.Fatal("constructor changed fixture accounting")
				}
			})
		}
	}
}

func TestControlReconciledReplacementBindsExactBaselineAndCompleteInventory(t *testing.T) {
	for _, kind := range []string{"valid", "revision", "expected revision", "incarnation", "store", "artifact", "audit", "nil checkpoint", "missing row", "extra row", "maximum", "actual", "settled", "digest"} {
		t.Run(kind, func(t *testing.T) {
			f := reconciledOpenFixture(t)
			reconciliationReserve(t, f, "historical", "responses-v1-1", 20, true)
			baseline := reconciledFixtureSnapshot(t, f)
			inv := reconciliationInventory(t, f)
			baseline.Migration.InventorySHA256 = inv.Digest()
			writeReconciledFixture(t, f, baseline)
			s, err := openControlStore(f.path, f.ledger, f.artifacts)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			candidate, _, err := reconcileControlSnapshot(baseline, inv, controlIntentFixture(1).Created)
			if err != nil {
				t.Fatal(err)
			}
			expected := baseline.Revision
			switch kind {
			case "revision":
				candidate.Revision++
			case "expected revision":
				expected++
			case "incarnation":
				candidate.Accounting.OwnerStartRevision = baseline.Revision
			case "store":
				candidate.StoreID = strings.Repeat("f", 32)
			case "artifact":
				candidate.ArtifactStoreID = strings.Repeat("f", 32)
			case "audit":
				candidate.Migration.InventorySHA256 = strings.Repeat("f", 64)
			case "nil checkpoint":
				candidate.Accounting = nil
			case "missing row":
				candidate.Accounting.Entries = nil
			case "extra row":
				candidate.Accounting.Entries = append(candidate.Accounting.Entries, controlAccountingObservation{Key: strings.Repeat("f", 64), MaximumMicros: 1})
			case "maximum":
				candidate.Accounting.Entries[0].MaximumMicros++
			case "actual":
				candidate.Accounting.Entries[0].ActualMicros++
			case "settled":
				candidate.Accounting.Entries[0].Settled = false
				candidate.Accounting.Entries[0].ActualMicros = 0
			case "digest":
				candidate.Accounting.InventorySHA256 = strings.Repeat("f", 64)
			}
			before := mustControlBytes(t, f.path)
			ledger := controlLedgerBytes(t, f.ledgerPath)
			s.mu.Lock()
			err = s.replaceReconciledStartupLocked(expected, candidate, inv, baseline.ArtifactStoreID)
			s.mu.Unlock()
			if kind == "valid" {
				if err != nil {
					t.Fatal(err)
				}
				got, err := s.Snapshot()
				if err != nil || got.Revision != candidate.Revision {
					t.Fatalf("new baseline not installed: %v", err)
				}
			} else {
				if err == nil {
					t.Fatal("invalid replacement committed")
				}
				if !bytes.Equal(before, mustControlBytes(t, f.path)) {
					t.Fatal("invalid replacement changed old bytes")
				}
			}
			if _, err := s.ownerHandle(); err == nil {
				t.Fatal("private writer published incarnation before constructor acknowledgement")
			}
			if _, err := os.Stat(f.path + ".pending"); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("validation left pending")
			}
			if !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("replacement wrote ledger")
			}
		})
	}
}

func TestControlReconciledReplacementPoisonAndCloseSerialization(t *testing.T) {
	f := reconciledOpenFixture(t)
	s, err := openControlStore(f.path, f.ledger, f.artifacts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	inv := reconciliationInventory(t, f)
	candidate, _, err := reconcileControlSnapshot(s.snapshot, inv, controlIntentFixture(1).Created)
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	s.testHook = func(p controlStorePhase, _ *os.File) error {
		if p == controlBeforeRename {
			close(entered)
			<-release
			return errors.New("failed rename boundary")
		}
		return nil
	}
	var wg sync.WaitGroup
	wg.Add(1)
	writeDone := make(chan error, 1)
	go func() {
		defer wg.Done()
		s.mu.Lock()
		defer s.mu.Unlock()
		writeDone <- s.replaceReconciledStartupLocked(s.snapshot.Revision, candidate, inv, s.snapshot.ArtifactStoreID)
	}()
	<-entered
	closeStarted, closed := make(chan struct{}), make(chan error, 1)
	go func() { close(closeStarted); closed <- s.Close() }()
	<-closeStarted
	select {
	case <-closed:
		t.Fatal("Close released ownership during pending commit")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	if err := <-writeDone; err == nil {
		t.Fatal("failed replacement acknowledged")
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if !s.failed || !s.closed {
		t.Fatal("ambiguous owner not poisoned before close")
	}
	if _, err := s.ownerHandle(); err == nil {
		t.Fatal("failed owner minted handle")
	}
	if _, err := os.Stat(f.path + ".pending"); err != nil {
		t.Fatal("lost pending evidence")
	}
}

func TestControlReconciledOpenAcknowledgesBaselineBeforeReplacement(t *testing.T) {
	for _, phase := range []controlStorePhase{controlBeforeMarkerSync, controlBeforeFileSync, controlBeforeDirectorySync} {
		t.Run(string(phase), func(t *testing.T) {
			f := reconciledOpenFixture(t)
			now := controlIntentFixture(1).Created
			// Leave a valid but unacknowledged replacement from the failed first owner.
			owner, err := constructReconciledControlStore(f.path, f.ledger, f.artifacts, now, func(p controlStorePhase, _ *os.File) error {
				if p == controlAfterRename {
					return errors.New("unacknowledged rename")
				}
				return nil
			})
			if err == nil || owner != nil {
				t.Fatal("setup acknowledged failed rename")
			}
			before := mustControlBytes(t, f.path)
			hit, wrote := false, false
			owner, err = constructReconciledControlStore(f.path, f.ledger, f.artifacts, now, func(p controlStorePhase, _ *os.File) error {
				if p == controlBeforeWrite {
					wrote = true
				}
				if p == phase {
					hit = true
					return errors.New("baseline barrier failure")
				}
				return nil
			})
			if err == nil || owner != nil || !hit || wrote || !bytes.Equal(before, mustControlBytes(t, f.path)) {
				t.Fatal("baseline persistence barrier bypassed")
			}
			if _, err := os.Stat(f.path + ".pending"); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("baseline barrier failure wrote pending")
			}
		})
	}
}

func TestControlReconciledReplacementChecksBaselineDigest(t *testing.T) {
	f := reconciledOpenFixture(t)
	original := mustControlBytes(t, f.path)
	info, err := os.Stat(f.path)
	if err != nil {
		t.Fatal(err)
	}
	tampered := bytes.Replace(original, []byte(`"revision":1`), []byte(`"revision":2`), 1)
	if len(tampered) != len(original) || bytes.Equal(tampered, original) {
		t.Fatal("bad tamper fixture")
	}
	owner, err := constructReconciledControlStore(f.path, f.ledger, f.artifacts, controlIntentFixture(1).Created, func(p controlStorePhase, _ *os.File) error {
		if p == controlBeforeRename {
			if err := os.WriteFile(f.path, tampered, 0600); err != nil {
				t.Fatal(err)
			}
			return os.Chtimes(f.path, info.ModTime(), info.ModTime())
		}
		return nil
	})
	if err == nil || owner != nil {
		if owner != nil {
			owner.Close()
		}
		t.Fatal("same-inode/size/mtime change bypassed baseline digest")
	}
	if !bytes.Equal(tampered, mustControlBytes(t, f.path)) {
		t.Fatal("foreign baseline overwritten")
	}
	if _, err := os.Stat(f.path + ".pending"); err != nil {
		t.Fatal("missing refused replacement evidence")
	}
}
