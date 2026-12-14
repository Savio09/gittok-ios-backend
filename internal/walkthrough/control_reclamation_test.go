package walkthrough

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestReclaimReducerExpiresSharedAndCancelledReadyWithoutLosingHistory(t *testing.T) {
	s := revocationSnapshotFixture(t)
	expired := revocationExecutionFixture(1, 12, executionReady)
	live := revocationExecutionFixture(2, 13, executionReady)
	live.ArtifactExpires = expired.ArtifactExpires.Add(time.Hour)
	s.Executions = []controlExecution{expired, live}
	s.Intents = []controlIntent{controlAttachedIntentFixture(expired, 1), controlAttachedIntentFixture(expired, 2), controlAttachedIntentFixture(live, 3)}
	s.Intents[1].Interest = "cancelled"
	before := revocationJSON(t, s)
	got, ids, err := expireControlArtifacts(s, expired.ArtifactExpires)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || !ids[expired.ArtifactID] {
		t.Fatal("wrong expired set")
	}
	if !bytes.Equal(before, revocationJSON(t, s)) {
		t.Fatal("mutated input")
	}
	if !reflect.DeepEqual(s.Accounting, got.Accounting) || !reflect.DeepEqual(s.Migration, got.Migration) || !reflect.DeepEqual(s.Executions[1], got.Executions[1]) || !reflect.DeepEqual(s.Intents[2], got.Intents[2]) {
		t.Fatal("changed retained history")
	}
	e := got.Executions[0]
	if e.State != executionUnavailable || e.Reason != "artifact_expired" || e.ArtifactID != "" || e.Publication != nil || e.Generation != expired.Generation+1 || e.Terminal != expired.ArtifactExpires {
		t.Fatalf("bad expiry: %+v", e)
	}
	for n := 0; n < 2; n++ {
		i := got.Intents[n]
		old := s.Intents[n]
		if i.ArtifactID != "" || i.Reason != "artifact_expired" || i.State != "unavailable" || i.Interest != old.Interest || i.RetryUntil != old.RetryUntil || i.KeyDigest != old.KeyDigest || i.ExecutionID != old.ExecutionID {
			t.Fatal("receipt lost history or retained bytes")
		}
	}
	again, ids, err := expireControlArtifacts(got, expired.ArtifactExpires)
	if err != nil || len(ids) != 0 || !reflect.DeepEqual(again, got) {
		t.Fatal("expiry is not idempotent")
	}
}
func TestReclaimReducerRejectsOverflowAtomically(t *testing.T) {
	s := controlSnapshotFixture()
	e := controlReadyExecutionFixture()
	e.Generation = math.MaxUint64
	e.Publication.Generation = e.Generation
	s.Executions = []controlExecution{e}
	before := revocationJSON(t, s)
	_, _, err := expireControlArtifacts(s, e.ArtifactExpires)
	if err == nil || !bytes.Equal(before, revocationJSON(t, s)) {
		t.Fatal("overflow changed candidate")
	}
}

func reclaimFixture(t *testing.T, ready bool) (controlOwnersFixture, *controlStore, time.Time) {
	t.Helper()
	f := reconciledOpenFixture(t)
	now := controlReadyExecutionFixture().ArtifactExpires
	if ready {
		s := reconciledFixtureSnapshot(t, f)
		e := controlReadyExecutionFixture()
		s.Executions = []controlExecution{e}
		s.Intents = []controlIntent{controlAttachedIntentFixture(e, 1), controlAttachedIntentFixture(e, 2)}
		s.Intents[1].Interest = "cancelled"
		writeReconciledFixture(t, f, s)
		reclaimFile(t, f, e.ArtifactID+".json", now)
	}
	s, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return f, s, now
}
func reclaimFile(t *testing.T, f controlOwnersFixture, name string, modified time.Time) string {
	t.Helper()
	p := filepath.Join(f.artifactPath, name)
	if err := os.WriteFile(p, []byte("bounded corrupt or pending bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, modified, modified); err != nil {
		t.Fatal(err)
	}
	return p
}
func TestReclaimAcknowledgedExpiryThenDeletionPreservesAccountingAndKeys(t *testing.T) {
	f, s, now := reclaimFixture(t, true)
	before, _ := s.Snapshot()
	ledger := controlLedgerBytes(t, f.ledgerPath)
	// Add unknown native accounting only after a first reconciliation, then reopen.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reconciliationReserve(t, f, "untracked", "responses-v1-1", 20, false)
	var err error
	s, err = openReconciledControlStore(f.path, f.ledger, f.artifacts, now)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	before, _ = s.Snapshot()
	ledger = controlLedgerBytes(t, f.ledgerPath)
	if len(s.accountingBarriers.GlobalKeys()) == 0 {
		t.Fatal("fixture lacks unknown barrier")
	}
	result, err := s.reclaimArtifacts(now)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := s.Snapshot()
	if result.DetachedExecutions != 1 || result.DeletedFiles != 1 || result.RetainedFiles == nil || *result.RetainedFiles != 0 {
		t.Fatalf("result %+v", result)
	}
	if after.Revision != before.Revision+1 || !reflect.DeepEqual(after.Accounting, before.Accounting) || !reflect.DeepEqual(after.Migration, before.Migration) || len(s.accountingBarriers.GlobalKeys()) == 0 || !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("changed financial history")
	}
	for n, i := range after.Intents {
		if i.KeyDigest != before.Intents[n].KeyDigest || i.State != "unavailable" || i.Reason != "artifact_expired" || i.Interest != before.Intents[n].Interest {
			t.Fatal("lost receipt or ready cancelled reference")
		}
	}
	again, err := s.reclaimArtifacts(now.Add(time.Hour))
	if err != nil || again.DetachedExecutions != 0 || again.DeletedFiles != 0 {
		t.Fatalf("repeat: %+v %v", again, err)
	}
	final, _ := s.Snapshot()
	if final.Revision != after.Revision {
		t.Fatal("no-op committed another revision")
	}
}
func TestReclaimOrphanAgeBoundaryAndUnexpiredBothSuffixes(t *testing.T) {
	f, s, now := reclaimFixture(t, true)
	cases := []struct {
		id      string
		age     time.Duration
		deleted bool
	}{{"1", 24 * time.Hour, true}, {"2", 24*time.Hour - time.Second, false}, {"3", -time.Hour, false}, {"4", 25 * time.Hour, true}}
	for _, c := range cases {
		reclaimFile(t, f, strings.Repeat(c.id, 32)+".pending", now.Add(-c.age))
	}
	// Leave the ready reference unexpired and age both suffixes.
	attached := strings.Repeat("c", 32)
	reclaimFile(t, f, attached+".pending", now.Add(-48*time.Hour))
	result, err := s.reclaimArtifacts(now.Add(-time.Second))
	if err != nil {
		t.Fatal(err)
	}
	// At this earlier instant only the 25h orphan qualifies.
	if result.DetachedExecutions != 0 || result.DeletedFiles != 1 || *result.RetainedFiles != 5 {
		t.Fatalf("early %+v", result)
	}
	for _, suffix := range []string{".pending", ".json"} {
		if _, err := os.Stat(filepath.Join(f.artifactPath, attached+suffix)); err != nil {
			t.Fatal("deleted attached bytes")
		}
	}
	result, err = s.reclaimArtifacts(now)
	if err != nil {
		t.Fatal(err)
	}
	if result.DetachedExecutions != 1 || result.DeletedFiles != 3 || *result.RetainedFiles != 2 {
		t.Fatalf("boundary %+v", result)
	}
}
func TestReclaimControlAckFailuresNeverDelete(t *testing.T) {
	for _, phase := range []controlStorePhase{controlBeforeWrite, controlBeforeFileSync, controlBeforeClose, controlBeforeRename, controlAfterRename, controlBeforeDirectorySync, controlBeforeReadback, controlBeforeReturn} {
		t.Run(string(phase), func(t *testing.T) {
			f, s, now := reclaimFixture(t, true)
			old := reclaimFile(t, f, strings.Repeat("e", 32)+".pending", now.Add(-25*time.Hour))
			calls := 0
			s.testHook = func(p controlStorePhase, _ *os.File) error {
				if p == phase {
					return errors.New("injected")
				}
				return nil
			}
			f.artifacts.testHook = func(p artifactStorePhase, _ *os.File) error {
				if p == artifactBeforeRemove {
					calls++
				}
				return nil
			}
			got, err := s.reclaimArtifacts(now)
			if err == nil || calls != 0 || got.DeletedFiles != 0 || got.DetachedExecutions != 0 || got.RetainedFiles != nil {
				t.Fatalf("ack failure: %+v %v calls%d", got, err, calls)
			}
			if _, err := os.Stat(old); err != nil {
				t.Fatal("orphan deleted before detach ack")
			}
			if _, err := os.Stat(filepath.Join(f.artifactPath, strings.Repeat("c", 32)+".json")); err != nil {
				t.Fatal("attached bytes deleted before detach ack")
			}
		})
	}
}
func TestReclaimDeletionFailureStopsAtExactCandidateAndRetainsUncertainCount(t *testing.T) {
	for _, phase := range []artifactStorePhase{artifactBeforeRemove, artifactAfterRemove, artifactBeforeDeleteSync} {
		t.Run(string(phase), func(t *testing.T) {
			f, s, now := reclaimFixture(t, false)
			first := reclaimFile(t, f, strings.Repeat("1", 32)+".pending", now.Add(-25*time.Hour))
			second := reclaimFile(t, f, strings.Repeat("2", 32)+".json", now.Add(-25*time.Hour))
			hits := 0
			f.artifacts.testHook = func(p artifactStorePhase, _ *os.File) error {
				if p == phase {
					hits++
					return errors.New("uncertain")
				}
				return nil
			}
			got, err := s.reclaimArtifacts(now)
			if err == nil || hits != 1 || got.DeletedFiles != 0 || got.RetainedFiles != nil {
				t.Fatalf("uncertainty %+v %v", got, err)
			}
			if _, err := os.Stat(second); err != nil {
				t.Fatal("continued after uncertainty")
			}
			_, firstErr := os.Stat(first)
			if phase == artifactBeforeRemove && firstErr != nil || phase != artifactBeforeRemove && !errors.Is(firstErr, os.ErrNotExist) {
				t.Fatal("wrong cut point")
			}
			if _, err := f.artifacts.Inventory(); err == nil {
				t.Fatal("artifact owner not poisoned")
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if err := f.artifacts.Close(); err != nil {
				t.Fatal(err)
			}
			a, err := openArtifactStore(f.artifactPath, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			files, err := a.Inventory()
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if phase == artifactBeforeRemove {
				want = 2
			}
			if len(files) != want {
				t.Fatal("fresh owner did not verify namespace")
			}
		})
	}
}
func TestReclaimChangedCandidateNeverRefreshesOrDeletesReplacement(t *testing.T) {
	f, s, now := reclaimFixture(t, false)
	path := reclaimFile(t, f, strings.Repeat("1", 32)+".pending", now.Add(-25*time.Hour))
	hits := 0
	f.artifacts.testHook = func(p artifactStorePhase, _ *os.File) error {
		if p == artifactBeforeRemove {
			hits++
			if err := os.Rename(path, path+".saved"); err != nil {
				return err
			}
			return os.WriteFile(path, []byte("replacement"), 0600)
		}
		return nil
	}
	got, err := s.reclaimArtifacts(now)
	if err == nil || hits != 1 || got.DeletedFiles != 0 || got.RetainedFiles != nil {
		t.Fatal("refreshed candidate")
	}
	if string(mustControlBytes(t, path)) != "replacement" {
		t.Fatal("removed replacement inode")
	}
}
func TestReclaimRefusesLiveRuntimeLeaseAndMismatchedInventory(t *testing.T) {
	for _, kind := range []string{"runtime", "lease", "inventory"} {
		t.Run(kind, func(t *testing.T) {
			f, s, now := reclaimFixture(t, false)
			path := reclaimFile(t, f, strings.Repeat("1", 32)+".pending", now.Add(-25*time.Hour))
			switch kind {
			case "runtime":
				s.runtime = &intentRuntime{}
				defer func() { s.runtime = nil }()
			case "lease":
				f.artifacts.leases["test"] = &artifactLeaseState{artifactID: strings.Repeat("2", 32)}
				defer delete(f.artifacts.leases, "test")
			case "inventory":
				reconciliationReserve(t, f, "new", "responses-v1-1", 20, false)
			}
			if _, err := s.reclaimArtifacts(now); err == nil {
				t.Fatal("accepted mutable/mismatched owner")
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatal("deleted despite invalid ownership")
			}
		})
	}
}

func TestReclaimPreflightRejectsClockChronologyAndRevisionWithoutDeleting(t *testing.T) {
	for _, kind := range []string{"zero-clock", "overflow-clock", "cooldown", "generation", "revision"} {
		t.Run(kind, func(t *testing.T) {
			f, s, now := reclaimFixture(t, true)
			switch kind {
			case "zero-clock":
				now = time.Time{}
			case "overflow-clock":
				now = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
			default:
				snapshot, _ := s.Snapshot()
				switch kind {
				case "cooldown":
					snapshot.Intents[0].CooldownUntil = snapshot.Intents[0].Updated.Add(time.Second)
				case "generation":
					snapshot.Executions[0].Generation = math.MaxUint64
					snapshot.Executions[0].Publication.Generation = math.MaxUint64
				case "revision":
					snapshot.Revision = math.MaxUint64
				}
				data, err := encodeControlSnapshot(snapshot)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(f.path, data, 0600); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(f.path)
				if err != nil {
					t.Fatal(err)
				}
				s.snapshot, s.snapshotInfo, s.digest = snapshot, info, sha256.Sum256(data)
			}
			before := mustControlBytes(t, f.path)
			got, err := s.reclaimArtifacts(now)
			if err == nil || got.DeletedFiles != 0 || got.DetachedExecutions != 0 || got.RetainedFiles != nil || !bytes.Equal(before, mustControlBytes(t, f.path)) {
				t.Fatalf("preflight mutated %+v %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(f.artifactPath, strings.Repeat("c", 32)+".json")); err != nil {
				t.Fatal("deleted on preflight refusal")
			}
		})
	}
}
func TestReclaimMissingExpiredPayloadAndTerminalLinksRetainAllKeys(t *testing.T) {
	f, s, now := reclaimFixture(t, true)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot := reconciledFixtureSnapshot(t, f)
	e := snapshot.Executions[0]
	terminal := controlAttachedIntentFixture(e, 3)
	terminal.Interest, terminal.State, terminal.Reason, terminal.ArtifactID, terminal.Terminal = "cancelled", "cancelled", "cancelled", "", terminal.Updated
	snapshot.Intents = append(snapshot.Intents, terminal)
	writeReconciledFixture(t, f, snapshot)
	if err := os.Remove(filepath.Join(f.artifactPath, e.ArtifactID+".json")); err != nil {
		t.Fatal(err)
	}
	var err error
	s, err = openReconciledControlStore(f.path, f.ledger, f.artifacts, now)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.reclaimArtifacts(now)
	if err != nil || got.DetachedExecutions != 1 || got.DeletedFiles != 0 || *got.RetainedFiles != 0 {
		t.Fatalf("missing expired %+v %v", got, err)
	}
	after, _ := s.Snapshot()
	if len(after.Intents) != 3 || !reflect.DeepEqual(after.Intents[2], terminal) {
		t.Fatal("terminal history changed")
	}
}
func TestReclaimLargestInventoryAndPartialAcknowledgements(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprint(partial), func(t *testing.T) {
			f, s, now := reclaimFixture(t, false)
			for n := 1; n < maxArtifactStoreEntries; n++ {
				reclaimFile(t, f, fmt.Sprintf("%032x.pending", n), now.Add(-25*time.Hour))
			}
			hits := 0
			if partial {
				f.artifacts.testHook = func(p artifactStorePhase, _ *os.File) error {
					if p == artifactAfterRemove {
						hits++
						if hits == 2 {
							return errors.New("second unlink uncertain")
						}
					}
					return nil
				}
			}
			got, err := s.reclaimArtifacts(now)
			if partial {
				if err == nil || got.DeletedFiles != 1 || got.RetainedFiles != nil || hits != 2 {
					t.Fatalf("partial %+v %v", got, err)
				}
				return
			}
			if err != nil || got.DeletedFiles != maxArtifactStoreEntries-1 || got.RetainedFiles == nil || *got.RetainedFiles != 0 {
				t.Fatalf("maximum %+v %v", got, err)
			}
		})
	}
}
func TestReclaimLostDetachAcknowledgementRequiresFreshOwnerAndOrphanAge(t *testing.T) {
	f, s, now := reclaimFixture(t, true)
	s.testHook = func(p controlStorePhase, _ *os.File) error {
		if p == controlBeforeReturn {
			return errors.New("lost ack")
		}
		return nil
	}
	if _, err := s.reclaimArtifacts(now); err == nil {
		t.Fatal("missing fault")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, now)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.reclaimArtifacts(now)
	if err != nil || got.DetachedExecutions != 0 || got.DeletedFiles != 0 || *got.RetainedFiles != 1 {
		t.Fatalf("young retry %+v %v", got, err)
	}
	got, err = s.reclaimArtifacts(now.Add(24 * time.Hour))
	if err != nil || got.DeletedFiles != 1 || *got.RetainedFiles != 0 {
		t.Fatalf("aged retry %+v %v", got, err)
	}
}

func TestReclaimPreservesUnknownSourceBarrierAndCompactedReceiptBounds(t *testing.T) {
	f, s, now := reclaimFixture(t, true)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot := reconciledFixtureSnapshot(t, f)
	unknown := revocationExecutionFixture(9, 99, executionWriting)
	call := controlCallFixture()
	call.Disposition = "unknown"
	unknown.Calls = []controlCall{call}
	snapshot.Executions = append(snapshot.Executions, unknown)
	// The fixture has an existing accounting checkpoint, so native new history is
	// reconciled honestly and creates the source barrier before cleanup.
	reconciliationReserve(t, f, unknown.ID, call.ID, call.MaximumMicros, false)
	// A compact ready receipt reserves its exact encoded length. Expiry shrinks
	// this representation; no cap or compact-record exception is needed.
	for n := range snapshot.Intents {
		i := &snapshot.Intents[n]
		for k := 0; k < 3; k++ {
			raw, _ := json.Marshal(i)
			i.GrowthCeiling = len(raw)
		}
	}
	writeReconciledFixture(t, f, snapshot)
	var err error
	s, err = openReconciledControlStore(f.path, f.ledger, f.artifacts, now)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	before, _ := s.Snapshot()
	source, _ := sourceIdentityFor(unknown.Identity)
	if len(s.accountingBarriers.SourceKeys(source)) != 1 {
		t.Fatal("missing source barrier")
	}
	result, err := s.reclaimArtifacts(now)
	if err != nil || result.DetachedExecutions != 1 {
		t.Fatalf("reclaim %+v %v", result, err)
	}
	after, _ := s.Snapshot()
	if !reflect.DeepEqual(before.Accounting, after.Accounting) || !reflect.DeepEqual(*executionIn(&before, unknown.ID), *executionIn(&after, unknown.ID)) || len(s.accountingBarriers.SourceKeys(source)) != 1 {
		t.Fatal("changed unknown outcome/source barrier")
	}
	for n := range before.Intents {
		if before.Intents[n].GrowthCeiling != after.Intents[n].GrowthCeiling {
			t.Fatal("expanded compact receipt bound")
		}
	}
	bad := before
	bad.Intents[0].GrowthCeiling = 1
	if _, _, err := expireControlArtifacts(bad, now); err == nil {
		t.Fatal("ignored growth validation")
	}
}
