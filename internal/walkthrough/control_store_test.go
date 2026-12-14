package walkthrough

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

type controlOwnersFixture struct {
	ledger                         *generation.Ledger
	artifacts                      *artifactStore
	path, ledgerPath, artifactPath string
}

func controlOwners(t *testing.T) controlOwnersFixture {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ledgerPath := filepath.Join(dir, "ledger.json")
	limits := generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}
	if err := generation.InitializeLedger(ledgerPath, limits, limits.WindowID); err != nil {
		t.Fatal(err)
	}
	ledger, err := generation.OpenLedger(ledgerPath, limits, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ledger.Close() })
	artifacts, artifactPath := artifactStoreFixture(t)
	return controlOwnersFixture{ledger, artifacts, filepath.Join(dir, "jobs.json"), ledgerPath, artifactPath}
}
func mustControlBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Compare both the immutable ledger marker and accounting snapshot. Control
// storage must not initialize, rotate, settle, or rewrite either file.
func controlLedgerBytes(t *testing.T, path string) []byte {
	t.Helper()
	data := append(mustControlBytes(t, path), 0)
	return append(data, mustControlBytes(t, path+".lock")...)
}

func TestControlStoreExplicitInitializeAuditsAndReopens(t *testing.T) {
	f := controlOwners(t)
	before := controlLedgerBytes(t, f.ledgerPath)
	if opened, err := openControlStore(f.path, f.ledger, f.artifacts); err == nil {
		opened.Close()
		t.Fatal("Open initialized missing state")
	}
	if _, err := os.Lstat(f.path + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("Open wrote marker")
	}
	s, err := initializeControlStore(f.path, f.ledger, f.artifacts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	observation, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := f.ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	if observation.Version != 3 || observation.Revision != 1 || observation.Migration.LedgerID != inventory.LedgerID() || observation.Migration.WindowID != inventory.WindowID() || observation.Migration.InventorySHA256 != inventory.Digest() {
		t.Fatal("missing exact empty inventory provenance")
	}
	originalID := observation.StoreID
	observation.StoreID = "changed"
	observation.Migration.LedgerID = "changed"
	again, err := s.Snapshot()
	if err != nil || again.StoreID != originalID || again.Migration.LedgerID != inventory.LedgerID() {
		t.Fatal("observation changed private state")
	}
	for _, path := range []string{f.path, f.path + ".lock"} {
		info, err := os.Lstat(path)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("private storage %s: %v", path, err)
		}
	}
	if next, err := initializeControlStore(f.path, f.ledger, f.artifacts); err == nil {
		next.Close()
		t.Fatal("reinitialized existing store")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openControlStore(f.path, f.ledger, f.artifacts)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err := reopened.Snapshot()
	if err != nil || got.StoreID != originalID {
		t.Fatalf("reopen: %v", err)
	}
	if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("control changed ledger bytes")
	}
	if _, err := s.Snapshot(); err == nil {
		t.Fatal("closed owner observed state")
	}
}
func TestControlStoreNonemptyInitializeRefusesBeforeMarker(t *testing.T) {
	for _, settled := range []bool{false, true} {
		t.Run(map[bool]string{false: "outstanding", true: "settled"}[settled], func(t *testing.T) {
			f := controlOwners(t)
			r, err := f.ledger.Reserve("legacy-job", "responses-v1-1", 20)
			if err != nil {
				t.Fatal(err)
			}
			if settled {
				if err := f.ledger.Settle(r, 10); err != nil {
					t.Fatal(err)
				}
			}
			before := controlLedgerBytes(t, f.ledgerPath)
			if s, err := initializeControlStore(f.path, f.ledger, f.artifacts); err == nil {
				s.Close()
				t.Fatal("nonempty inventory initialized")
			}
			for _, suffix := range []string{"", ".lock", ".pending"} {
				if _, err := os.Lstat(f.path + suffix); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("refusal created %s", suffix)
				}
			}
			if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("refusal modified ledger")
			}
		})
	}
}
func TestControlStoreOwnershipAndMissingSnapshot(t *testing.T) {
	f := controlOwners(t)
	s, err := initializeControlStore(f.path, f.ledger, f.artifacts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if other, err := openControlStore(f.path, f.ledger, f.artifacts); !errors.Is(err, errControlStoreLocked) {
		if other != nil {
			other.Close()
		}
		t.Fatalf("second owner: %v", err)
	}
	if _, err := s.Snapshot(); err != nil {
		t.Fatalf("failed contender invalidated owner: %v", err)
	}
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Snapshot(); err == nil {
		t.Fatal("lost snapshot ignored")
	}
	s.Close()
	if other, err := openControlStore(f.path, f.ledger, f.artifacts); err == nil {
		other.Close()
		t.Fatal("lost snapshot reopened empty")
	}
	if other, err := initializeControlStore(f.path, f.ledger, f.artifacts); err == nil {
		other.Close()
		t.Fatal("lost snapshot reinitialized")
	}
}

func TestControlStoreOpenEstablishesPersistenceBarrier(t *testing.T) {
	for _, phase := range []controlStorePhase{controlBeforeMarkerSync, controlBeforeFileSync, controlBeforeDirectorySync} {
		t.Run(string(phase), func(t *testing.T) {
			f := controlOwners(t)
			s, err := initializeControlStore(f.path, f.ledger, f.artifacts)
			if err != nil {
				t.Fatal(err)
			}
			s.Close()
			before := controlLedgerBytes(t, f.ledgerPath)
			hit := false
			reopened, err := constructControlStore(f.path, f.ledger, f.artifacts, false, func(p controlStorePhase, _ *os.File) error {
				if p == phase {
					hit = true
					return errors.New("injected sync failure")
				}
				return nil
			})
			if reopened != nil {
				reopened.Close()
			}
			if !hit || err == nil {
				t.Fatal("Open acknowledged visible bytes without successful persistence barrier")
			}
			if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("Open modified ledger")
			}
		})
	}
}
func TestControlStoreRefusesArtifactNamespaceAndReservedSuffixes(t *testing.T) {
	for _, target := range []string{"artifact-dir", "artifact-child", ".pending", ".lock"} {
		t.Run(target, func(t *testing.T) {
			f := controlOwners(t)
			path := f.path + target
			if target == "artifact-dir" {
				path = filepath.Join(f.artifactPath, "jobs.json")
			}
			if target == "artifact-child" {
				dir := filepath.Join(f.artifactPath, "child")
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				path = filepath.Join(dir, "jobs.json")
			}
			if s, err := initializeControlStore(path, f.ledger, f.artifacts); err == nil {
				s.Close()
				t.Fatal("colliding storage namespace accepted")
			}
			for _, suffix := range []string{"", ".pending", ".lock"} {
				if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("refusal wrote %s", path+suffix)
				}
			}
		})
	}
}

func TestControlStoreInitializationFailuresLeaveExactStateOrFailClosed(t *testing.T) {
	for _, phase := range []controlStorePhase{controlBeforeMarker, controlBeforeMarkerSync, controlAfterMarker, controlBeforeWrite, controlBeforeFileSync, controlBeforeClose, controlBeforeRename, controlAfterRename, controlBeforeDirectorySync, controlBeforeReturn} {
		t.Run(string(phase), func(t *testing.T) {
			f := controlOwners(t)
			ledgerBefore := controlLedgerBytes(t, f.ledgerPath)
			artifactBefore := mustControlBytes(t, filepath.Join(f.artifactPath, artifactLockName))
			hit := false
			s, err := constructControlStore(f.path, f.ledger, f.artifacts, true, func(p controlStorePhase, _ *os.File) error {
				if p == phase {
					hit = true
					return errors.New("injected commit failure")
				}
				return nil
			})
			if !hit || err == nil || s != nil {
				if s != nil {
					s.Close()
				}
				t.Fatal("failed commit published an owner")
			}
			reopened, err := openControlStore(f.path, f.ledger, f.artifacts)
			committed := phase == controlAfterRename || phase == controlBeforeDirectorySync || phase == controlBeforeReturn
			if committed {
				if err != nil {
					t.Fatalf("valid snapshot cannot establish fresh persistence barrier: %v", err)
				}
				defer reopened.Close()
				stored, err := decodeControlSnapshot(mustControlBytes(t, f.path))
				if err != nil {
					t.Fatal(err)
				}
				observed, err := reopened.Snapshot()
				if err != nil || observed.StoreID != stored.StoreID || observed.Revision != stored.Revision || observed.Migration.InventorySHA256 != stored.Migration.InventorySHA256 {
					t.Fatal("reopen changed uncertain initialization")
				}
			} else if err == nil {
				reopened.Close()
				t.Fatal("interrupted setup reopened")
			}
			if retry, err := initializeControlStore(f.path, f.ledger, f.artifacts); err == nil {
				retry.Close()
				t.Fatal("interrupted setup was reinitialized")
			}
			if !bytes.Equal(ledgerBefore, controlLedgerBytes(t, f.ledgerPath)) || !bytes.Equal(artifactBefore, mustControlBytes(t, filepath.Join(f.artifactPath, artifactLockName))) {
				t.Fatal("control changed dependency bytes")
			}
		})
	}
}
func TestControlStoreRealPartialWriteAndSyncFailures(t *testing.T) {
	for _, kind := range []string{"partial-write", "file-sync", "directory-sync"} {
		t.Run(kind, func(t *testing.T) {
			f := controlOwners(t)
			before := controlLedgerBytes(t, f.ledgerPath)
			s, err := constructControlStore(f.path, f.ledger, f.artifacts, true, func(phase controlStorePhase, file *os.File) error {
				if kind == "partial-write" && phase == controlBeforeWrite {
					_, err := file.Write([]byte(`{"snapshot":`))
					if err != nil {
						t.Fatal(err)
					}
					return io.ErrShortWrite
				}
				if kind == "file-sync" && phase == controlBeforeFileSync || kind == "directory-sync" && phase == controlBeforeDirectorySync {
					return file.Close()
				}
				return nil
			})
			if err == nil || s != nil {
				if s != nil {
					s.Close()
				}
				t.Fatal("real I/O failure acknowledged")
			}
			reopened, err := openControlStore(f.path, f.ledger, f.artifacts)
			if kind == "directory-sync" {
				if err != nil {
					t.Fatal(err)
				}
				reopened.Close()
			} else if err == nil {
				reopened.Close()
				t.Fatal("incomplete snapshot reopened")
			}
			if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("failed control I/O changed ledger")
			}
		})
	}
}
func TestControlStoreDependencyValidationBeforeAndDuringStartup(t *testing.T) {
	for _, kind := range []string{"nil-ledger", "nil-artifacts", "closed-ledger", "closed-artifacts", "changed-inventory", "replaced-ledger-lock", "replaced-artifact-lock"} {
		t.Run(kind, func(t *testing.T) {
			f := controlOwners(t)
			ledger, artifacts := f.ledger, f.artifacts
			before := controlLedgerBytes(t, f.ledgerPath)
			switch kind {
			case "nil-ledger":
				ledger = nil
			case "nil-artifacts":
				artifacts = nil
			case "closed-ledger":
				ledger.Close()
			case "closed-artifacts":
				artifacts.Close()
			}
			hook := func(phase controlStorePhase, _ *os.File) error {
				if phase != controlBeforeRename {
					return nil
				}
				switch kind {
				case "changed-inventory":
					if _, err := ledger.Reserve("competing-writer", "responses-v1-1", 10); err != nil {
						t.Fatal(err)
					}
					before = controlLedgerBytes(t, f.ledgerPath)
				case "replaced-ledger-lock", "replaced-artifact-lock":
					path := f.ledgerPath + ".lock"
					if kind == "replaced-artifact-lock" {
						path = filepath.Join(f.artifactPath, artifactLockName)
					}
					data := mustControlBytes(t, path)
					if err := os.Rename(path, path+".old"); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, data, 0600); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}
			s, err := constructControlStore(f.path, ledger, artifacts, true, hook)
			if err == nil || s != nil {
				if s != nil {
					s.Close()
				}
				t.Fatal("invalid/changed owner accepted")
			}
			if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("control modified ledger")
			}
			if kind == "nil-ledger" || kind == "nil-artifacts" || kind == "closed-ledger" || kind == "closed-artifacts" {
				if _, err := os.Lstat(f.path + ".lock"); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("invalid dependency created marker")
				}
			}
		})
	}
}
func TestControlStoreOpenRejectsWrongDependenciesAndAccountingDrift(t *testing.T) {
	f := controlOwners(t)
	s, err := initializeControlStore(f.path, f.ledger, f.artifacts)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	other := controlOwners(t)
	for _, deps := range []struct {
		ledger    *generation.Ledger
		artifacts *artifactStore
	}{{other.ledger, f.artifacts}, {f.ledger, other.artifacts}} {
		if opened, err := openControlStore(f.path, deps.ledger, deps.artifacts); err == nil {
			opened.Close()
			t.Fatal("wrong dependency identity accepted")
		}
	}
	if _, err := f.ledger.Reserve("new-job", "responses-v1-1", 10); err != nil {
		t.Fatal(err)
	}
	before := controlLedgerBytes(t, f.ledgerPath)
	if opened, err := openControlStore(f.path, f.ledger, f.artifacts); !errors.Is(err, errControlAccountingUnreconciled) {
		if opened != nil {
			opened.Close()
		}
		t.Fatalf("unreconciled accounting drift: %v", err)
	}
	if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("Open reconciled ledger by writing it")
	}
}
func TestControlStoreRejectsPendingAndMalformedStorage(t *testing.T) {
	for _, kind := range []string{"pending", "zero-snapshot", "checksum", "oversized", "marker-version", "marker-ID", "marker-unknown-field", "audit-window", "zero-audit", "snapshot-symlink", "snapshot-hardlink", "lock-symlink", "snapshot-mode", "lock-mode"} {
		t.Run(kind, func(t *testing.T) {
			f := controlOwners(t)
			s, err := initializeControlStore(f.path, f.ledger, f.artifacts)
			if err != nil {
				t.Fatal(err)
			}
			s.Close()
			before := controlLedgerBytes(t, f.ledgerPath)
			replace := func(path string, data []byte) {
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			switch kind {
			case "pending":
				replace(f.path+".pending", []byte("interrupted"))
			case "zero-snapshot":
				replace(f.path, nil)
			case "checksum":
				data := mustControlBytes(t, f.path)
				replace(f.path, append(data, ' '))
			case "oversized":
				file, err := os.OpenFile(f.path, os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				if err := file.Truncate(maxControlBytes + 1); err != nil {
					t.Fatal(err)
				}
				file.Close()
			case "marker-version", "marker-ID", "marker-unknown-field":
				data := mustControlBytes(t, f.path+".lock")
				if kind == "marker-version" {
					data = bytes.Replace(data, []byte(`"version":3`), []byte(`"version":4`), 1)
				} else if kind == "marker-ID" {
					var marker controlStoreMarker
					if err := json.Unmarshal(data, &marker); err != nil {
						t.Fatal(err)
					}
					marker.StoreID = strings.Repeat("0", 32)
					data, _ = json.Marshal(marker)
				} else {
					data = bytes.Replace(data, []byte(`"version":3`), []byte(`"version":3,"extra":true`), 1)
				}
				replace(f.path+".lock", data)
			case "audit-window", "zero-audit":
				snapshot, err := decodeControlSnapshot(mustControlBytes(t, f.path))
				if err != nil {
					t.Fatal(err)
				}
				if kind == "audit-window" {
					snapshot.Migration.WindowID = "wrong-window"
				} else {
					snapshot.Migration = legacyAccountingAudit{}
				}
				payload, _ := json.Marshal(snapshot)
				data, _ := json.Marshal(controlEnvelope{snapshot, sha256Digest(payload)})
				replace(f.path, data)
			case "snapshot-symlink", "lock-symlink":
				path := f.path
				if kind == "lock-symlink" {
					path += ".lock"
				}
				if err := os.Rename(path, path+".original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".original", path); err != nil {
					t.Fatal(err)
				}
			case "snapshot-hardlink":
				if err := os.Link(f.path, f.path+".hardlink"); err != nil {
					t.Fatal(err)
				}
			case "snapshot-mode", "lock-mode":
				path := f.path
				if kind == "lock-mode" {
					path += ".lock"
				}
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			}
			if opened, err := openControlStore(f.path, f.ledger, f.artifacts); err == nil {
				opened.Close()
				t.Fatal("unsafe state opened")
			}
			if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("unsafe Open changed ledger")
			}
		})
	}
}
func TestControlStoreReadDetectsReplacedFilesAndStaysPoisoned(t *testing.T) {
	for _, suffix := range []string{"", ".lock"} {
		t.Run("replace"+suffix, func(t *testing.T) {
			f := controlOwners(t)
			s, err := initializeControlStore(f.path, f.ledger, f.artifacts)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			path := f.path + suffix
			original := mustControlBytes(t, path)
			if err := os.Rename(path, path+".original"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Snapshot(); err == nil {
				t.Fatal("replacement inode accepted")
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".original", path); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Snapshot(); err == nil {
				t.Fatal("poisoned owner recovered implicitly")
			}
		})
	}
}
func TestControlStoreOpenReturnsIndependentNestedObservations(t *testing.T) {
	f := controlOwners(t)
	s, err := initializeControlStore(f.path, f.ledger, f.artifacts)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	// Seed a valid, unpaid queued record offline. This exercises raw snapshot
	// observation only; this boundary has no restore/admission/dispatch API.
	e := controlExecutionFixture()
	e.State = executionQueued
	e.Started = time.Time{}
	e.Deadline = time.Time{}
	e.Attempts = []controlPathAttempt{{strings.Repeat("e", 64), "retained"}}
	snapshot.Executions = []controlExecution{e}
	snapshot.Intents = []controlIntent{controlAttachedIntentFixture(e, 1)}
	encoded, err := encodeControlSnapshot(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path, encoded, 0600); err != nil {
		t.Fatal(err)
	}
	reopened, err := openControlStore(f.path, f.ledger, f.artifacts)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	observed, err := reopened.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	observed.Intents[0].Identity.Name = "changed"
	observed.Intents[0].Descriptor.Identity.Name = "changed"
	observed.Executions[0].Attempts[0].Outcome = "changed"
	observed.Executions = nil
	again, err := reopened.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	got, err := encodeControlSnapshot(again)
	if err != nil || !bytes.Equal(encoded, got) || !bytes.Equal(encoded, mustControlBytes(t, f.path)) {
		t.Fatal("observation aliases changed private/durable state")
	}
}

func TestControlStoreRejectsUnsafeOrMissingDirectoryWithoutCreatingIt(t *testing.T) {
	for _, kind := range []string{"missing", "symlink", "public"} {
		t.Run(kind, func(t *testing.T) {
			f := controlOwners(t)
			parent := t.TempDir()
			if err := os.Chmod(parent, 0700); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(parent, "control")
			if kind == "symlink" {
				target := t.TempDir()
				if err := os.Chmod(target, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, dir); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "public" {
				if err := os.Mkdir(dir, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dir, 0755); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(dir, "jobs.json")
			for _, initialize := range []bool{false, true} {
				if s, err := constructControlStore(path, f.ledger, f.artifacts, initialize, nil); err == nil {
					s.Close()
					t.Fatal("unsafe/missing directory accepted")
				}
			}
			if kind == "missing" {
				if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("constructor created directory")
				}
			}
		})
	}
}
func TestControlStoreNamedDirectoryReplacementInvalidatesOwner(t *testing.T) {
	f := controlOwners(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f.path = filepath.Join(dir, "jobs.json")
	s, err := initializeControlStore(f.path, f.ledger, f.artifacts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	before := controlLedgerBytes(t, f.ledgerPath)
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Snapshot(); err == nil {
		t.Fatal("replaced named directory accepted")
	}
	if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("path failure changed ledger")
	}
}
func TestControlStoreDetectsContentChangeWithRestoredMetadata(t *testing.T) {
	f := controlOwners(t)
	s, err := initializeControlStore(f.path, f.ledger, f.artifacts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	info, err := os.Stat(f.path)
	if err != nil {
		t.Fatal(err)
	}
	data := mustControlBytes(t, f.path)
	data[len(data)-1] = ' '
	if err := os.WriteFile(f.path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(f.path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Snapshot(); err == nil {
		t.Fatal("same inode/size/mtime bypassed checksum")
	}
}
func TestControlStoreOpenRechecksDependencyLifetimeBeforeReturn(t *testing.T) {
	for _, kind := range []string{"ledger", "artifact"} {
		t.Run(kind, func(t *testing.T) {
			f := controlOwners(t)
			s, err := initializeControlStore(f.path, f.ledger, f.artifacts)
			if err != nil {
				t.Fatal(err)
			}
			s.Close()
			before := controlLedgerBytes(t, f.ledgerPath)
			reopened, err := constructControlStore(f.path, f.ledger, f.artifacts, false, func(phase controlStorePhase, _ *os.File) error {
				if phase == controlBeforeReturn {
					if kind == "ledger" {
						return f.ledger.Close()
					}
					return f.artifacts.Close()
				}
				return nil
			})
			if err == nil || reopened != nil {
				if reopened != nil {
					reopened.Close()
				}
				t.Fatal("closed dependency passed final startup check")
			}
			if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("dependency close changed ledger")
			}
		})
	}
}
func TestControlStoreRefusesUnexpectedDestinationBeforeRename(t *testing.T) {
	f := controlOwners(t)
	unexpected := []byte("concurrent destination must survive")
	s, err := constructControlStore(f.path, f.ledger, f.artifacts, true, func(phase controlStorePhase, _ *os.File) error {
		if phase == controlBeforeRename {
			return os.WriteFile(f.path, unexpected, 0600)
		}
		return nil
	})
	if err == nil || s != nil {
		if s != nil {
			s.Close()
		}
		t.Fatal("unexpected destination replaced")
	}
	if !bytes.Equal(unexpected, mustControlBytes(t, f.path)) {
		t.Fatal("atomic rename overwrote unowned destination")
	}
}
