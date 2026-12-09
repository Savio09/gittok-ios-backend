package walkthrough

import (
	"bytes"
	"reflect"
	"testing"
	"time"
)

func TestSuccessorDispositionConclusiveAccountingOnly(t *testing.T) {
	o, q, _, f := adviceReadyFixture(t)
	baseline, err := o.runtime.owner.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := o.ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	ledger := controlLedgerBytes(t, f.ledgerPath)
	for _, mode := range []string{"settled", "planned", "reserved", "dispatching", "unknown", "not_reserved_but_present", "actual_mismatch", "maximum_mismatch", "review_required", "global_review", "source_barrier", "unrelated_source_barrier", "active_shared_execution", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			candidate := cloneControlSnapshot(baseline)
			i := candidate.Intents[0]
			e := executionIn(&candidate, q.id)
			barriers := controlAccountingBarriers{valid: true, sources: map[stableSourceIdentity][]string{}}
			want := "accounting_unresolved"
			switch mode {
			case "settled":
				want = "eligible"
			case "planned", "reserved", "dispatching", "unknown":
				e.Calls[0].Disposition = mode
				e.Calls[0].ActualMicros = nil
			case "not_reserved_but_present":
				e.Calls[0].Disposition = "not_reserved"
				e.Calls[0].ActualMicros = nil
			case "actual_mismatch":
				actual := *e.Calls[0].ActualMicros + 1
				e.Calls[0].ActualMicros = &actual
			case "maximum_mismatch":
				e.Calls[0].MaximumMicros++
			case "review_required":
				candidate.Accounting.Entries[0].ReviewRequired = true
			case "global_review":
				candidate.Accounting.Entries[0].ReviewRequired = true
				candidate.Accounting.Entries[0].GlobalReviewRequired = true
			case "source_barrier":
				source, _ := sourceIdentityFor(e.Identity)
				barriers.sources[source] = []string{"retained"}
			case "unrelated_source_barrier":
				barriers.sources[stableSourceIdentity{RepoID: 999, Commit: e.Identity.Commit}] = []string{"retained"}
				want = "eligible"
			case "active_shared_execution":
				i.State = "cancelled"
				i.Interest = "cancelled"
				e.State = executionWriting
				want = "prior_active"
			case "legacy":
				i.LegacyVersion = 2
				i.KeyDigest = ""
				want = "unsupported_predecessor"
			}
			before := cloneControlSnapshot(candidate)
			if got := successorDisposition(candidate, i, inventory, barriers); got != want {
				t.Fatalf("got %s want %s", got, want)
			}
			if !reflect.DeepEqual(candidate, before) || !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("projection mutated evidence")
			}
		})
	}
}

func TestSuccessorAdvicePolicyDoesNotChargeStartsOrRenewCooldown(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	started := startIntent(t, o.runtime, 1)
	if _, err := o.runtime.endProbe(*started.probe, probeSourceUnavailable); err != nil {
		t.Fatal(err)
	}
	s := o.runtime.owner.store
	s.mu.Lock()
	prior := *o.runtime.intentLocked(started.probe.id)
	now := prior.Terminal.Add(time.Millisecond)
	o.runtime.now = func() time.Time { return now }
	o.runtime.policy.now = o.runtime.now
	starts := append([]time.Time(nil), o.runtime.policy.starts...)
	s.unlockControl()
	requireAdviceReason(t, o, prior.ID, 43, "target_cooldown")
	s.mu.Lock()
	now = prior.CooldownUntil.Add(time.Millisecond)
	s.unlockControl()
	requireAdviceReason(t, o, prior.ID, 43, "eligible")
	requireAdviceReason(t, o, prior.ID, 43, "eligible")
	s.mu.Lock()
	defer s.unlockControl()
	if !reflect.DeepEqual(starts, o.runtime.policy.starts) || o.runtime.intentLocked(prior.ID).CooldownUntil != prior.CooldownUntil {
		t.Fatal("advice charged starts or renewed cooldown")
	}
}
