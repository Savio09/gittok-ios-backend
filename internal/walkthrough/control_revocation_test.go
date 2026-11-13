package walkthrough

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func revocationExecutionFixture(n int, repoID int64, state executionState) controlExecution {
	e := controlExecutionFixture()
	if state == executionReady || state == executionPublishing {
		e = controlReadyExecutionFixture()
	}
	e.ID = fmt.Sprintf("%032x", 10000+n)
	e.Identity.RepoID = repoID
	e.Identity.Commit = fmt.Sprintf("%040x", n)
	e.Descriptor.Identity = e.Identity
	e.ContentKey, _ = contentIdentityKey(e.Descriptor)
	e.State = state
	e.Reusable = state == executionReady
	if e.Publication != nil {
		e.Publication.ExecutionID = e.ID
		e.Publication.ArtifactID = fmt.Sprintf("%032x", 20000+n)
		e.ArtifactID = e.Publication.ArtifactID
	}
	if state == executionPublishing {
		e.ArtifactID, e.ArtifactSHA256, e.ArtifactExpires = "", "", time.Time{}
	}
	if state == executionQueued {
		e.Started, e.Deadline = time.Time{}, time.Time{}
	}
	if !activeExecutionState(state) && state != executionReady {
		e.Terminal, e.Eligible, e.Reusable, e.Reason = e.Updated, false, false, "interrupted"
	}
	return e
}
func revocationJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
func revocationSnapshotFixture(t *testing.T) controlSnapshot {
	t.Helper()
	s := controlSnapshotFixture()
	s.Migration.UnmappedKeys = []string{strings.Repeat("9", 64)}
	s.Accounting = &controlAccountingCheckpoint{Version: 1, LedgerID: s.LedgerID, WindowID: s.Migration.WindowID, InventorySHA256: s.Migration.InventorySHA256, OwnerStartRevision: 1, Entries: []controlAccountingObservation{{Key: strings.Repeat("9", 64), MaximumMicros: 50, ReviewRequired: true, GlobalReviewRequired: true}}}
	return s
}
func TestControlRevocationBatchRescansEveryCurrentAttachment(t *testing.T) {
	s := revocationSnapshotFixture(t)
	for n, row := range []struct {
		id    int64
		state executionState
	}{{12, executionReady}, {13, executionWriting}, {12, executionReading}, {99, executionReady}} {
		e := revocationExecutionFixture(n+1, row.id, row.state)
		s.Executions = append(s.Executions, e)
		s.Intents = append(s.Intents, controlAttachedIntentFixture(e, 2*n+1), controlAttachedIntentFixture(e, 2*n+2))
	}
	// This receipt joined after the execution's last update. A later batch
	// must include it without relying on a stale enrollment-time receipt list.
	late := controlAttachedIntentFixture(s.Executions[0], 20)
	late.Admitted, late.Updated = s.Executions[0].Updated.Add(time.Minute), s.Executions[0].Updated.Add(time.Minute)
	s.Intents = append(s.Intents, late)
	if _, err := encodeControlSnapshot(s); err != nil {
		t.Fatal(err)
	}
	before := revocationJSON(t, s)
	got, err := revokeControlRepositories(s, []int64{13, 12}, s.Executions[0].Created.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := encodeControlSnapshot(got); err != nil {
		t.Fatalf("invalid complete batch: %v", err)
	}
	if !bytes.Equal(before, revocationJSON(t, s)) {
		t.Fatal("reducer mutated its input")
	}
	for n, e := range got.Executions {
		if n == 3 {
			if !reflect.DeepEqual(e, s.Executions[n]) {
				t.Fatal("unrelated execution changed")
			}
			continue
		}
		if e.State != executionUnavailable || e.Reason != "source_unavailable" || e.Generation != s.Executions[n].Generation+1 || e.Eligible || e.Reusable || e.Publication != nil || e.ArtifactID != "" || e.ArtifactSHA256 != "" || !e.ArtifactExpires.IsZero() {
			t.Fatalf("execution escaped batch: %+v", e)
		}
		if e.Identity != s.Executions[n].Identity || e.Descriptor != s.Executions[n].Descriptor || e.ContentKey != s.Executions[n].ContentKey || e.GrowthCeiling != s.Executions[n].GrowthCeiling {
			t.Fatal("revocation changed provenance or prepaid growth")
		}
	}
	for n, i := range got.Intents {
		if i.Identity.RepoID == 99 {
			if !reflect.DeepEqual(i, s.Intents[n]) {
				t.Fatal("unrelated receipt changed")
			}
			continue
		}
		if i.State != "unavailable" || i.Reason != "source_unavailable" || i.ArtifactID != "" || i.Terminal.IsZero() || i.Updated.Before(s.Intents[n].Updated) {
			t.Fatal("late/current receipt escaped revocation")
		}
		if i.ExecutionID != s.Intents[n].ExecutionID || i.RetryUntil != s.Intents[n].RetryUntil || i.KeyDigest != s.Intents[n].KeyDigest || !reflect.DeepEqual(i.Identity, s.Intents[n].Identity) || !reflect.DeepEqual(i.Descriptor, s.Intents[n].Descriptor) {
			t.Fatal("receipt provenance changed")
		}
	}
	if got.Executions[0].Terminal.Before(late.Admitted) {
		t.Fatal("terminal execution predates late admission")
	}
	if got.Revision != s.Revision || !bytes.Equal(revocationJSON(t, got.Accounting), revocationJSON(t, s.Accounting)) || !bytes.Equal(revocationJSON(t, got.Migration), revocationJSON(t, s.Migration)) {
		t.Fatal("pure revocation changed revision or accounting")
	}
}

func TestControlRevocationGenerationOverflowRejectsWholeBatch(t *testing.T) {
	s := revocationSnapshotFixture(t)
	s.Executions = []controlExecution{revocationExecutionFixture(1, 12, executionReading), revocationExecutionFixture(2, 13, executionWriting)}
	s.Executions[1].Generation = math.MaxUint64
	before := revocationJSON(t, s)
	got, err := revokeControlRepositories(s, []int64{12, 13}, s.Executions[0].Updated)
	if err == nil || !reflect.DeepEqual(got, controlSnapshot{}) || !bytes.Equal(before, revocationJSON(t, s)) {
		t.Fatal("generation overflow produced a partial candidate or mutated input")
	}
}

func TestControlRevocationPreservesTerminalHistoryAndRevokesCancelledServingInterest(t *testing.T) {
	s := revocationSnapshotFixture(t)
	e := revocationExecutionFixture(1, 12, executionReady)
	s.Executions = []controlExecution{e}
	serving := controlAttachedIntentFixture(e, 1)
	serving.Interest = "cancelled"
	s.Intents = []controlIntent{serving}
	for n, state := range []string{"cancelled", "failed", "interrupted", "expired", "unavailable"} {
		i := controlAttachedIntentFixture(e, n+2)
		i.State, i.Interest, i.ArtifactID, i.Terminal, i.Reason = state, "cancelled", "", i.Updated, state
		if state == "expired" {
			i.Reason = "receipt_expired"
		}
		if state == "failed" {
			i.Reason, i.CooldownUntil = "provider_outcome_unknown", i.Updated.Add(time.Hour)
		}
		if state == "unavailable" {
			i.Reason = "source_unavailable"
		}
		s.Intents = append(s.Intents, i)
	}
	probe := controlIntentFixture(20)
	s.Intents = append(s.Intents, probe)
	for n, state := range []executionState{executionCancelled, executionFailed, executionInterrupted, executionExpired, executionUnavailable} {
		terminal := revocationExecutionFixture(n+10, 12, state)
		terminal.Generation = math.MaxUint64 // No new claim is needed for terminal history.
		s.Executions = append(s.Executions, terminal)
	}
	if _, err := encodeControlSnapshot(s); err != nil {
		t.Fatal(err)
	}
	got, err := revokeControlRepositories(s, []int64{12}, e.Updated.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	controlRoundTrip(t, got)
	if got.Intents[0].State != "unavailable" || got.Intents[0].Interest != "cancelled" || got.Intents[0].ArtifactID != "" {
		t.Fatal("cancelled interest retained a ready serving reference")
	}
	if !reflect.DeepEqual(s.Intents[1:], got.Intents[1:]) || !reflect.DeepEqual(s.Executions[1:], got.Executions[1:]) {
		t.Fatal("terminal history or never-admitted probe changed")
	}
	again, err := revokeControlRepositories(got, []int64{12}, e.Updated.Add(2*time.Hour))
	if err != nil || !reflect.DeepEqual(again, got) {
		t.Fatalf("repeated revocation changed terminal outcome: %v", err)
	}
}

func TestControlRevocationPreservesAllCallEvidenceAndPrepaidGrowth(t *testing.T) {
	s := revocationSnapshotFixture(t)
	e := revocationExecutionFixture(1, 12, executionWriting)
	for n, state := range []string{"planned", "reserved", "dispatching", "unknown", "settled"} {
		call := controlCallFixture()
		call.Ordinal, call.ID, call.Disposition = n+1, fmt.Sprintf("responses-v1-%d", n+1), state
		if state == "dispatching" {
			call.PreparedSHA256 = strings.Repeat("8", 64)
		}
		if state == "settled" {
			actual := int64(7)
			call.ActualMicros = &actual
		}
		e.Calls = append(e.Calls, call)
	}
	e.APIAttempts, e.ConsumedBytes = 7, 1024
	e.Attempts = []controlPathAttempt{{PathSHA256: strings.Repeat("7", 64), Outcome: "retained"}}
	s.Executions = []controlExecution{e}
	s.Intents = []controlIntent{controlAttachedIntentFixture(e, 1)}
	s.Migration.Sources = []legacySourceBarrier{{Identity: stableSourceIdentity{RepoID: 12, Commit: e.Identity.Commit}, Keys: []string{strings.Repeat("6", 64)}}}
	got, err := revokeControlRepositories(s, []int64{12}, e.Updated)
	if err != nil {
		t.Fatal(err)
	}
	controlRoundTrip(t, got)
	if !bytes.Equal(revocationJSON(t, s.Executions[0].Calls), revocationJSON(t, got.Executions[0].Calls)) || got.Executions[0].GrowthCeiling != maxControlExecutionBytes || got.Intents[0].GrowthCeiling != maxControlIntentBytes {
		t.Fatal("revocation settled/refunded evidence or released growth for unknown calls")
	}
	if !reflect.DeepEqual(s.Executions[0].Attempts, got.Executions[0].Attempts) || got.Executions[0].APIAttempts != 7 || got.Executions[0].ConsumedBytes != 1024 {
		t.Fatal("revocation reset acquisition counters")
	}
	if !bytes.Equal(revocationJSON(t, s.Migration), revocationJSON(t, got.Migration)) || !bytes.Equal(revocationJSON(t, s.Accounting), revocationJSON(t, got.Accounting)) {
		t.Fatal("audit/checkpoint bytes changed")
	}
	// A candidate must not alias evidence back into its authoritative input.
	*got.Executions[0].Calls[4].ActualMicros = 1
	got.Executions[0].Attempts[0].Outcome = "unavailable"
	got.Migration.Sources[0].Keys[0] = "changed"
	got.Accounting.Entries[0].MaximumMicros = 1
	got.Intents[0].Identity.Owner = "changed"
	if *s.Executions[0].Calls[4].ActualMicros != 7 || s.Executions[0].Attempts[0].Outcome != "retained" || s.Migration.Sources[0].Keys[0] != strings.Repeat("6", 64) || s.Accounting.Entries[0].MaximumMicros != 50 || s.Intents[0].Identity.Owner != "owner" {
		t.Fatal("candidate retained mutable input aliases")
	}
}

func TestControlRevocationEverySourceServingState(t *testing.T) {
	for _, state := range []executionState{executionQueued, executionReading, executionWriting, executionReviewing, executionPublishing, executionReady} {
		t.Run(string(state), func(t *testing.T) {
			s := revocationSnapshotFixture(t)
			e := revocationExecutionFixture(1, 12, state)
			e.Generation = math.MaxUint64 - 1
			if e.Publication != nil {
				e.Publication.Generation = e.Generation
			}
			i := controlAttachedIntentFixture(e, 1)
			s.Executions, s.Intents = []controlExecution{e}, []controlIntent{i}
			got, err := revokeControlRepositories(s, []int64{12}, time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC))
			if err != nil {
				t.Fatal(err)
			}
			controlRoundTrip(t, got)
			if got.Executions[0].Generation != math.MaxUint64 || got.Executions[0].State != executionUnavailable || got.Intents[0].State != "unavailable" {
				t.Fatal("legal state failed to revoke at representable limits")
			}
		})
	}
}

func TestControlRevocationRejectsInvalidBatchAndTimeWithoutCandidate(t *testing.T) {
	base := revocationSnapshotFixture(t)
	e := revocationExecutionFixture(1, 12, executionReading)
	base.Executions = []controlExecution{e}
	tooMany := make([]int64, maxControlRevocationRepositories+1)
	for n := range tooMany {
		tooMany[n] = int64(n + 1)
	}
	for _, tc := range []struct {
		name string
		ids  []int64
		now  time.Time
	}{
		{"empty", nil, e.Updated}, {"zero", []int64{12, 0}, e.Updated}, {"negative", []int64{12, -1}, e.Updated}, {"duplicate", []int64{12, 12}, e.Updated}, {"too many", tooMany, e.Updated},
		{"zero time", []int64{12}, time.Time{}}, {"overflow time", []int64{12}, time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}, {"non UTC", []int64{12}, time.Date(2026, 11, 10, 0, 0, 0, 0, time.FixedZone("offset", 3600))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := revocationJSON(t, base)
			got, err := revokeControlRepositories(base, tc.ids, tc.now)
			if err == nil || !reflect.DeepEqual(got, controlSnapshot{}) || !bytes.Equal(before, revocationJSON(t, base)) {
				t.Fatal("invalid batch/time produced partial candidate")
			}
		})
	}
	bad := cloneControlSnapshot(base)
	bad.Executions[0].Identity.RepoID = 0
	if got, err := revokeControlRepositories(bad, []int64{12}, e.Updated); err == nil || !reflect.DeepEqual(got, controlSnapshot{}) {
		t.Fatal("malformed input escaped validation")
	}
}

func TestControlRevocationPreservesEmptyEvidenceAndNoMatch(t *testing.T) {
	s := revocationSnapshotFixture(t)
	s.Intents, s.Executions = []controlIntent{}, []controlExecution{}
	s.Migration.Sources, s.Migration.UnmappedKeys = []legacySourceBarrier{}, []string{}
	s.Accounting.Entries = []controlAccountingObservation{}
	s.Revision = math.MaxUint64 // This reducer never owns a revision increment.
	ids := make([]int64, maxControlRevocationRepositories)
	for n := range ids {
		ids[n] = int64(n + 1)
	}
	got, err := revokeControlRepositories(s, ids, time.Now().UTC())
	if err != nil || !bytes.Equal(revocationJSON(t, s), revocationJSON(t, got)) {
		t.Fatalf("no-match changed exact empty evidence: %v", err)
	}
	e := revocationExecutionFixture(1, 12, executionWriting)
	e.Attempts, e.Calls = []controlPathAttempt{}, []controlCall{}
	s.Executions = []controlExecution{e}
	got, err = revokeControlRepositories(s, []int64{12}, e.Updated)
	if err != nil || !bytes.Equal(revocationJSON(t, e.Calls), revocationJSON(t, got.Executions[0].Calls)) || !bytes.Equal(revocationJSON(t, e.Attempts), revocationJSON(t, got.Executions[0].Attempts)) {
		t.Fatalf("empty execution evidence changed: %v", err)
	}
}

func TestControlRevocationBatchPreservesHistoricalCooldown(t *testing.T) {
	for _, state := range []executionState{executionReading, executionReady} {
		t.Run(string(state), func(t *testing.T) {
			s := revocationSnapshotFixture(t)
			first := revocationExecutionFixture(1, 12, state)
			second := revocationExecutionFixture(2, 13, executionReady)
			i := controlAttachedIntentFixture(first, 1)
			i.CooldownUntil = i.Updated.Add(time.Minute)
			s.Executions = []controlExecution{first, second}
			s.Intents = []controlIntent{i, controlAttachedIntentFixture(second, 2)}
			if _, err := encodeControlSnapshot(s); err != nil {
				t.Fatalf("valid serving input rejected: %v", err)
			}
			before := revocationJSON(t, s)
			now := i.Updated.Add(2 * time.Minute)
			got, err := revokeControlRepositories(s, []int64{12, 13}, now)
			if err != nil {
				t.Fatalf("historical cooldown prevented complete revocation: %v", err)
			}
			restored := controlRoundTrip(t, got)
			if !restored.Intents[0].CooldownUntil.Equal(i.CooldownUntil) || !restored.Intents[0].Terminal.Equal(now) || !restored.Executions[0].Terminal.Equal(now) {
				t.Fatal("cooldown was extended/dropped or terminal time moved backward")
			}
			for _, receipt := range restored.Intents {
				if receipt.State != "unavailable" || receipt.Reason != "source_unavailable" || receipt.ArtifactID != "" {
					t.Fatal("one repository escaped complete batch revocation")
				}
			}
			if !bytes.Equal(before, revocationJSON(t, s)) {
				t.Fatal("revocation changed authoritative cooldown history")
			}
		})
	}
}
