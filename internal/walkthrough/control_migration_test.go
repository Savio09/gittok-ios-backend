package walkthrough

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func controlLegacyFixture(t *testing.T, version int, records []journalRecord) (controlOwnersFixture, string, []byte) {
	t.Helper()
	f := controlOwners(t)
	raw, err := json.MarshalIndent(journalSnapshot{Version: version, Records: records}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	if err := os.WriteFile(f.path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path+".lock", nil, 0600); err != nil {
		t.Fatal(err)
	}
	backup := t.TempDir()
	if err := os.Chmod(backup, 0700); err != nil {
		t.Fatal(err)
	}
	return f, backup, raw
}
func controlLegacyRecords() []journalRecord {
	now := controlIntentFixture(1).Created
	identity := controlExecutionFixture().Identity
	var records []journalRecord
	for n, state := range []string{"queued", "ready", "failed", "cancelled", "interrupted", "unavailable"} {
		completed := now.Add(time.Minute)
		if activeState(state) {
			completed = time.Time{}
		}
		records = append(records, journalRecord{ID: fmt.Sprintf("%032x", n+1), OwnerID: "original-owner", State: state, Identity: identity, Created: now, Completed: completed})
	}
	return records
}
func TestControlMigrationPreservesLegacyAndEveryAccountingBarrier(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			records := controlLegacyRecords()
			if version == 1 {
				for i := range records {
					records[i].OwnerID = ""
				}
			}
			f, backupDir, original := controlLegacyFixture(t, version, records)
			for _, id := range []string{records[0].ID, records[1].ID, records[2].ID, records[3].ID, records[4].ID, records[5].ID, strings.Repeat("f", 32)} {
				if _, err := f.ledger.Reserve(id, "responses-v1-1", 10); err != nil {
					t.Fatal(err)
				}
			}
			settled, err := f.ledger.Reserve(records[2].ID, "responses-v1-16", 20)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.ledger.Settle(settled, 10); err != nil {
				t.Fatal(err)
			}
			ledgerBefore := controlLedgerBytes(t, f.ledgerPath)
			lockBefore, err := os.Stat(f.path + ".lock")
			if err != nil {
				t.Fatal(err)
			}
			inventory, err := f.ledger.Inventory()
			if err != nil {
				t.Fatal(err)
			}
			expectedAudit, err := mapLegacyAccounting(inventory, records)
			if err != nil {
				t.Fatal(err)
			}
			s, backup, err := migrateControlStore(f.path, f.ledger, f.artifacts, controlMigrationOptions{BackupDirectory: backupDir, FailureCooldown: 2 * time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			got, err := s.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Migration, expectedAudit) {
				t.Fatalf("lost accounting evidence: %+v vs %+v", got.Migration, expectedAudit)
			}
			if len(got.Migration.UnmappedKeys) != 1 || len(got.Migration.Sources) != 1 || len(got.Migration.Sources[0].Keys) != 6 {
				t.Fatal("lifecycle or settled entry changed uncertainty mapping")
			}
			for n, i := range got.Intents {
				prior := records[n]
				if i.ID != prior.ID || i.Principal != prior.OwnerID || i.Identity == nil || *i.Identity != prior.Identity || !i.Created.Equal(prior.Created) || !i.Terminal.Equal(prior.Completed) || i.LegacyVersion != version || i.KeyDigest != "" || i.RequestHash != "" || i.ExecutionID != "" || i.ArtifactID != "" || i.Descriptor != nil {
					t.Fatalf("legacy identity/history invented or lost: %+v", i)
				}
				expected := prior.State
				if activeState(prior.State) {
					expected = "interrupted"
				}
				if prior.State == "ready" {
					expected = "unavailable"
					if i.Reason != "legacy_artifact_missing" {
						t.Fatal("legacy ready fabricated artifact")
					}
				}
				if i.State != expected {
					t.Fatal("incorrect legacy state")
				}
				if prior.State == "failed" && !i.CooldownUntil.Equal(prior.Completed.Add(2*time.Minute)) {
					t.Fatal("original cooldown changed")
				}
			}
			if len(got.Executions) != 0 || len(got.Intents) != len(records) {
				t.Fatal("migration invented executions or dropped receipts")
			}
			if !bytes.Equal(original, mustControlBytes(t, backup)) {
				t.Fatal("backup not byte exact")
			}
			canonicalBackupDir, err := filepath.EvalSymlinks(backupDir)
			if err != nil {
				t.Fatal(err)
			}
			backupInfo, err := os.Stat(backup)
			if err != nil || privateArtifactInfo(backupInfo) != nil || filepath.Dir(backup) != canonicalBackupDir {
				t.Fatal("backup not private/external")
			}
			lockAfter, err := os.Stat(f.path + ".lock")
			if err != nil || !os.SameFile(lockBefore, lockAfter) {
				t.Fatal("migration replaced existing lock inode")
			}
			s.Close()
			reopened, err := openControlStore(f.path, f.ledger, f.artifacts)
			if err != nil {
				t.Fatal(err)
			}
			reopened.Close()
			if !bytes.Equal(ledgerBefore, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("migration/Open changed ledger snapshot or marker")
			}
		})
	}
}
func TestControlMigrationRequiresExistingUnownedEmptyLegacyLock(t *testing.T) {
	f, backupDir, raw := controlLegacyFixture(t, 2, controlLegacyRecords())
	opts := controlMigrationOptions{BackupDirectory: backupDir, FailureCooldown: time.Minute}
	journal, _, err := openJobJournal(f.path, 128)
	if err != nil {
		t.Fatal(err)
	}
	if s, _, err := migrateControlStore(f.path, f.ledger, f.artifacts, opts); err == nil {
		s.Close()
		t.Fatal("migrated while legacy writer owned lock")
	}
	journal.close()
	if err := os.Remove(f.path + ".lock"); err != nil {
		t.Fatal(err)
	}
	if s, _, err := migrateControlStore(f.path, f.ledger, f.artifacts, opts); err == nil {
		s.Close()
		t.Fatal("migration created missing ownership lock")
	}
	if _, err := os.Lstat(f.path + ".lock"); !os.IsNotExist(err) {
		t.Fatal("missing lock recreated")
	}
	if !bytes.Equal(raw, mustControlBytes(t, f.path)) {
		t.Fatal("refusal changed legacy bytes")
	}
}

func TestControlMigrationRejectsMalformedLegacyWithoutWrites(t *testing.T) {
	for _, kind := range []string{"too-many-records", "duplicate-id", "duplicate-json-member", "duplicate-case-alias", "unicode-version-alias", "unicode-records-alias", "unicode-state-alias", "escaped-unicode-version-alias", "unknown-field", "unknown-version", "invalid-identity", "invalid-owner", "invalid-time", "oversized", "pending", "nonempty-lock"} {
		t.Run(kind, func(t *testing.T) {
			records := controlLegacyRecords()
			if kind == "too-many-records" {
				records = nil
				for n := 0; n < 129; n++ {
					r := controlLegacyRecords()[0]
					r.ID = fmt.Sprintf("%032x", n+1)
					records = append(records, r)
				}
			}
			if kind == "duplicate-id" {
				records[1].ID = records[0].ID
			}
			if kind == "invalid-identity" {
				records[0].Identity.RepoID = 0
			}
			if kind == "invalid-owner" {
				records[0].OwnerID = "owner\ncontrol"
			}
			if kind == "invalid-time" {
				records[1].Completed = records[1].Created.Add(-time.Hour)
			}
			f, backupDir, raw := controlLegacyFixture(t, 2, records)
			switch kind {
			case "duplicate-json-member":
				raw = bytes.Replace(raw, []byte(`"version": 2`), []byte(`"version": 2, "version": 2`), 1)
			case "duplicate-case-alias":
				raw = bytes.Replace(raw, []byte(`"version": 2`), []byte(`"version": 2, "Version": 2`), 1)
			case "unicode-version-alias":
				raw = bytes.Replace(raw, []byte(`"version": 2`), []byte(`"version": 99, "verſion": 2`), 1)
			case "unicode-records-alias":
				raw = bytes.TrimSpace(raw)
				raw = append(raw[:len(raw)-1], []byte(`,"recordſ":null}`)...)
			case "unicode-state-alias":
				raw = bytes.Replace(raw, []byte(`"state": "queued"`), []byte(`"state": "queued", "ſtate": "failed"`), 1)
			case "escaped-unicode-version-alias":
				raw = bytes.Replace(raw, []byte(`"version": 2`), []byte(`"version": 99, "ver\u017fion": 2`), 1)
			case "unknown-field":
				raw = bytes.Replace(raw, []byte(`"version": 2`), []byte(`"version": 2, "extra": true`), 1)
			case "unknown-version":
				raw = bytes.Replace(raw, []byte(`"version": 2`), []byte(`"version": 9`), 1)
			case "oversized":
				raw = bytes.Repeat([]byte(" "), maxControlLegacyBytes+1)
			case "pending":
				if err := os.WriteFile(f.path+".pending", []byte("interrupted"), 0600); err != nil {
					t.Fatal(err)
				}
			case "nonempty-lock":
				if err := os.WriteFile(f.path+".lock", []byte("partial marker"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(f.path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			lockBefore := mustControlBytes(t, f.path+".lock")
			ledgerBefore := controlLedgerBytes(t, f.ledgerPath)
			s, backup, err := migrateControlStore(f.path, f.ledger, f.artifacts, controlMigrationOptions{backupDir, time.Minute})
			if err == nil {
				if s != nil {
					s.Close()
				}
				t.Fatal("malformed legacy migrated")
			}
			entries, err := os.ReadDir(backupDir)
			if err != nil {
				t.Fatal(err)
			}
			if backup != "" || len(entries) != 0 {
				t.Fatal("invalid input created backup")
			}
			if !bytes.Equal(raw, mustControlBytes(t, f.path)) || !bytes.Equal(lockBefore, mustControlBytes(t, f.path+".lock")) || !bytes.Equal(ledgerBefore, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("refusal mutated source or accounting")
			}
		})
	}
}

func TestControlMigrationFailureBoundariesPreserveOriginalOrVerifiedV3(t *testing.T) {
	phases := []controlStorePhase{controlBackupBeforeWrite, controlBackupBeforeFileSync, controlBackupBeforeDirectorySync, controlBackupAfterSync, controlBeforeMarker, controlBeforeMarkerSync, controlAfterMarker, controlBeforeWrite, controlBeforeFileSync, controlBeforeClose, controlBeforeRename, controlAfterRename, controlBeforeDirectorySync, controlBeforeReturn}
	for _, phase := range phases {
		t.Run(string(phase), func(t *testing.T) {
			f, backupDir, raw := controlLegacyFixture(t, 2, controlLegacyRecords())
			before := controlLedgerBytes(t, f.ledgerPath)
			hit := false
			lockBefore, err := os.Stat(f.path + ".lock")
			if err != nil {
				t.Fatal(err)
			}
			s, backup, err := migrateControlStoreWithHook(f.path, f.ledger, f.artifacts, controlMigrationOptions{backupDir, time.Minute}, func(p controlStorePhase, _ *os.File) error {
				if p == phase {
					hit = true
					return errors.New("injected migration failure")
				}
				return nil
			})
			if !hit || err == nil || s != nil {
				if s != nil {
					s.Close()
				}
				t.Fatal("failed migration returned an owner")
			}
			if backup == "" {
				t.Fatal("failed migration hid created backup path")
			}
			if _, err := os.Stat(backup); err != nil {
				t.Fatal("failure removed backup")
			}
			if phase != controlBackupBeforeWrite && !bytes.Equal(raw, mustControlBytes(t, backup)) {
				t.Fatal("completed backup changed on failure")
			}
			lockAfter, err := os.Stat(f.path + ".lock")
			if err != nil || !os.SameFile(lockBefore, lockAfter) {
				t.Fatal("failure replaced legacy lock")
			}
			committed := phase == controlAfterRename || phase == controlBeforeDirectorySync || phase == controlBeforeReturn
			reopened, openErr := openControlStore(f.path, f.ledger, f.artifacts)
			if committed {
				if openErr != nil {
					t.Fatalf("valid migrated bytes could not cross Open persistence barrier: %v", openErr)
				}
				snapshot, err := reopened.Snapshot()
				if err != nil || len(snapshot.Intents) != 6 || snapshot.Intents[1].Reason != "legacy_artifact_missing" {
					t.Fatal("reopened partial migration")
				}
				reopened.Close()
			} else {
				if openErr == nil {
					reopened.Close()
					t.Fatal("interrupted legacy migrated during Open")
				}
				if !bytes.Equal(raw, mustControlBytes(t, f.path)) {
					t.Fatal("pre-replacement failure lost original")
				}
			}
			// Marker/pending evidence is permanent; no implicit retry/reset after that
			// boundary. Earlier backup-only failures retain an untouched legacy source.
			if len(mustControlBytes(t, f.path+".lock")) != 0 {
				if next, _, err := migrateControlStore(f.path, f.ledger, f.artifacts, controlMigrationOptions{backupDir, time.Minute}); err == nil {
					next.Close()
					t.Fatal("interrupted migration auto-resumed")
				}
			}
			if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("migration failure altered ledger snapshot/marker")
			}
		})
	}
}
func TestControlMigrationStopsOnChangedEvidenceBeforeReplacement(t *testing.T) {
	for _, kind := range []string{"inventory", "closed-ledger", "closed-artifact", "replaced-artifact-lock", "legacy-inode", "legacy-bytes", "backup-bytes", "backup-inode", "backup-hardlink", "backup-directory"} {
		t.Run(kind, func(t *testing.T) {
			f, backupDir, raw := controlLegacyFixture(t, 2, controlLegacyRecords())
			expectedSource := append([]byte(nil), raw...)
			ledgerBefore := controlLedgerBytes(t, f.ledgerPath)
			backupSeen := ""
			s, backup, err := migrateControlStoreWithHook(f.path, f.ledger, f.artifacts, controlMigrationOptions{backupDir, time.Minute}, func(phase controlStorePhase, _ *os.File) error {
				if phase != controlBeforeRename {
					return nil
				}
				entries, err := os.ReadDir(backupDir)
				if err != nil || len(entries) != 1 {
					t.Fatal("missing precommit backup")
				}
				backupSeen = filepath.Join(backupDir, entries[0].Name())
				switch kind {
				case "inventory":
					if _, err := f.ledger.Reserve("late-reservation", "responses-v1-1", 10); err != nil {
						t.Fatal(err)
					}
					ledgerBefore = controlLedgerBytes(t, f.ledgerPath)
				case "closed-ledger":
					return f.ledger.Close()
				case "closed-artifact":
					return f.artifacts.Close()
				case "replaced-artifact-lock":
					path := filepath.Join(f.artifactPath, artifactLockName)
					contents := mustControlBytes(t, path)
					if err := os.Rename(path, path+".old"); err != nil {
						t.Fatal(err)
					}
					return os.WriteFile(path, contents, 0600)
				case "legacy-inode":
					if err := os.Rename(f.path, f.path+".old"); err != nil {
						t.Fatal(err)
					}
					return os.WriteFile(f.path, raw, 0600)
				case "legacy-bytes":
					info, err := os.Stat(f.path)
					if err != nil {
						t.Fatal(err)
					}
					expectedSource[len(expectedSource)-1] = ' '
					if err := os.WriteFile(f.path, expectedSource, 0600); err != nil {
						t.Fatal(err)
					}
					return os.Chtimes(f.path, info.ModTime(), info.ModTime())
				case "backup-bytes":
					info, err := os.Stat(backupSeen)
					if err != nil {
						t.Fatal(err)
					}
					changed := append([]byte(nil), raw...)
					changed[len(changed)-1] = ' '
					if err := os.WriteFile(backupSeen, changed, 0600); err != nil {
						t.Fatal(err)
					}
					return os.Chtimes(backupSeen, info.ModTime(), info.ModTime())
				case "backup-inode":
					if err := os.Rename(backupSeen, backupSeen+".old"); err != nil {
						t.Fatal(err)
					}
					return os.WriteFile(backupSeen, raw, 0600)
				case "backup-hardlink":
					return os.Link(backupSeen, backupSeen+".link")
				case "backup-directory":
					if err := os.Rename(backupDir, backupDir+".old"); err != nil {
						t.Fatal(err)
					}
					return os.Mkdir(backupDir, 0700)
				}
				return nil
			})
			if err == nil || s != nil {
				if s != nil {
					s.Close()
				}
				t.Fatal("changed evidence authorized replacement")
			}
			if backup == "" || backupSeen == "" {
				t.Fatal("lost backup evidence path")
			}
			if !bytes.Equal(expectedSource, mustControlBytes(t, f.path)) || !bytes.Equal(ledgerBefore, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("failed migration overwrote source/accounting")
			}
		})
	}
}
func TestControlMigrationBackupAndCooldownInputsFailBeforeMarker(t *testing.T) {
	for _, kind := range []string{"missing-directory", "relative", "symlink", "public", "control-directory", "artifact-directory", "artifact-child", "zero-cooldown", "excessive-cooldown"} {
		t.Run(kind, func(t *testing.T) {
			f, backupDir, raw := controlLegacyFixture(t, 2, controlLegacyRecords())
			opts := controlMigrationOptions{backupDir, time.Minute}
			switch kind {
			case "missing-directory":
				opts.BackupDirectory = filepath.Join(backupDir, "missing")
			case "relative":
				opts.BackupDirectory = "relative"
			case "symlink":
				link := filepath.Join(t.TempDir(), "backup-link")
				if err := os.Symlink(backupDir, link); err != nil {
					t.Fatal(err)
				}
				opts.BackupDirectory = link
			case "public":
				if err := os.Chmod(backupDir, 0755); err != nil {
					t.Fatal(err)
				}
			case "control-directory":
				opts.BackupDirectory = filepath.Dir(f.path)
			case "artifact-directory":
				opts.BackupDirectory = f.artifactPath
			case "artifact-child":
				opts.BackupDirectory = filepath.Join(f.artifactPath, "child")
				if err := os.Mkdir(opts.BackupDirectory, 0700); err != nil {
					t.Fatal(err)
				}
			case "zero-cooldown":
				opts.FailureCooldown = 0
			case "excessive-cooldown":
				opts.FailureCooldown = time.Hour + time.Nanosecond
			}
			s, backup, err := migrateControlStore(f.path, f.ledger, f.artifacts, opts)
			if err == nil {
				if s != nil {
					s.Close()
				}
				t.Fatal("unsafe backup/cooldown accepted")
			}
			if backup != "" {
				t.Fatal("invalid configuration created backup")
			}
			if !bytes.Equal(raw, mustControlBytes(t, f.path)) || len(mustControlBytes(t, f.path+".lock")) != 0 {
				t.Fatal("invalid options touched legacy marker/source")
			}
		})
	}
}
func TestControlMigrationSettledOnlyAndEvictedLegacyAccounting(t *testing.T) {
	for _, settled := range []bool{false, true} {
		t.Run(fmt.Sprintf("settled_%v", settled), func(t *testing.T) {
			f, backupDir, raw := controlLegacyFixture(t, 2, nil)
			reservation, err := f.ledger.Reserve("evicted-receipt", "responses-v1-1", 10)
			if err != nil {
				t.Fatal(err)
			}
			if settled {
				if err := f.ledger.Settle(reservation, 5); err != nil {
					t.Fatal(err)
				}
			}
			before := controlLedgerBytes(t, f.ledgerPath)
			s, backup, err := migrateControlStore(f.path, f.ledger, f.artifacts, controlMigrationOptions{backupDir, time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			snapshot, err := s.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if settled {
				want = 0
			}
			if len(snapshot.Migration.UnmappedKeys) != want || len(snapshot.Migration.Sources) != 0 || len(snapshot.Intents) != 0 || !bytes.Equal(raw, mustControlBytes(t, backup)) {
				t.Fatal("evicted or settled accounting lost/misclassified")
			}
			if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("migration erased accounting")
			}
		})
	}
}
func TestControlMigrationNeverRunsAutomaticallyAndCannotRepeat(t *testing.T) {
	f, backupDir, raw := controlLegacyFixture(t, 2, controlLegacyRecords())
	opts := controlMigrationOptions{backupDir, time.Minute}
	if s, err := openControlStore(f.path, f.ledger, f.artifacts); err == nil {
		s.Close()
		t.Fatal("Open migrated legacy implicitly")
	}
	if s, err := initializeControlStore(f.path, f.ledger, f.artifacts); err == nil {
		s.Close()
		t.Fatal("Initialize replaced legacy")
	}
	if !bytes.Equal(raw, mustControlBytes(t, f.path)) || len(mustControlBytes(t, f.path+".lock")) != 0 {
		t.Fatal("startup changed legacy bytes")
	}
	s, backup, err := migrateControlStore(f.path, f.ledger, f.artifacts, opts)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	v3 := mustControlBytes(t, f.path)
	if next, _, err := migrateControlStore(f.path, f.ledger, f.artifacts, opts); err == nil {
		next.Close()
		t.Fatal("migration repeated on v3")
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil || len(entries) != 1 || !bytes.Equal(v3, mustControlBytes(t, f.path)) || !bytes.Equal(raw, mustControlBytes(t, backup)) {
		t.Fatal("repeat migration changed committed state or backup")
	}
	if legacy, _, err := openJobJournal(f.path, 128); err == nil {
		legacy.close()
		t.Fatal("retired legacy reader accepted v3 state")
	}
}
func TestControlLegacyBackupCreationIsExclusive(t *testing.T) {
	f := controlOwners(t)
	s, err := initializeControlStore(f.path, f.ledger, f.artifacts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	raw := []byte(`{"version":2,"records":[]}`)
	backup, err := createControlLegacyBackup(dir, s, id, 2, raw)
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(backup.path, backup.name)
	backup.close()
	if duplicate, err := createControlLegacyBackup(dir, s, id, 2, []byte("replacement")); err == nil {
		duplicate.close()
		t.Fatal("exclusive backup overwritten")
	}
	if !bytes.Equal(raw, mustControlBytes(t, name)) {
		t.Fatal("backup collision changed original")
	}
}

func TestControlMigrationRealPartialWriteAndSyncFailures(t *testing.T) {
	for _, kind := range []string{"backup-partial", "backup-sync", "backup-directory-sync", "pending-partial", "pending-sync"} {
		t.Run(kind, func(t *testing.T) {
			f, backupDir, raw := controlLegacyFixture(t, 2, controlLegacyRecords())
			before := controlLedgerBytes(t, f.ledgerPath)
			s, backup, err := migrateControlStoreWithHook(f.path, f.ledger, f.artifacts, controlMigrationOptions{backupDir, time.Minute}, func(phase controlStorePhase, file *os.File) error {
				if kind == "backup-partial" && phase == controlBackupBeforeWrite || kind == "pending-partial" && phase == controlBeforeWrite {
					if _, err := file.Write([]byte(`{"partial":`)); err != nil {
						t.Fatal(err)
					}
					return io.ErrShortWrite
				}
				if kind == "backup-sync" && phase == controlBackupBeforeFileSync || kind == "backup-directory-sync" && phase == controlBackupBeforeDirectorySync || kind == "pending-sync" && phase == controlBeforeFileSync {
					return file.Close()
				}
				return nil
			})
			if err == nil || s != nil || backup == "" {
				if s != nil {
					s.Close()
				}
				t.Fatal("partial/sync failure acknowledged or hid created backup")
			}
			if _, err := os.Stat(backup); err != nil {
				t.Fatal("failure deleted backup")
			}
			if !bytes.Equal(raw, mustControlBytes(t, f.path)) || !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("failed write lost source/accounting")
			}
		})
	}
}
