package walkthrough

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/auth"
)

func intentRuntimeFixture(t *testing.T, maxJobs int) (*intentRuntime, controlOwnersFixture) {
	t.Helper()
	f := reconciledOpenFixture(t)
	s, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	limits := DefaultAdmissionLimits()
	limits.ActivePerCaller = 4
	limits.CallerStarts = 10
	r, err := s.newIntentRuntime(context.Background(), limits, maxJobs)
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := r.Close(ctx); err != nil && !errors.Is(err, errControlStoreUnavailable) {
			t.Error(err)
		}
	})
	return r, f
}
func intentCaller(id string) context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{ID: id, Kind: "operator"})
}
func startIntent(t *testing.T, r *intentRuntime, n int) beginIntentResult {
	t.Helper()
	result, err := r.BeginIntent(intentCaller("operator:test"), fmt.Sprintf("action-key-%016d", n), "Owner", "Repo")
	if err != nil || result.probe == nil {
		t.Fatalf("new intent: %v", err)
	}
	return result
}
func TestBeginIntentConcurrentDuplicateAndConflict(t *testing.T) {
	r, f := intentRuntimeFixture(t, 4)
	ledger := controlLedgerBytes(t, f.ledgerPath)
	before, _ := r.owner.store.Snapshot()
	results := make(chan beginIntentResult, 20)
	errs := make(chan error, 20)
	var group sync.WaitGroup
	for n := 0; n < 20; n++ {
		group.Add(1)
		go func() {
			defer group.Done()
			got, err := r.BeginIntent(intentCaller("operator:test"), "one-durable-action", "Owner", "Repo")
			results <- got
			errs <- err
		}()
	}
	group.Wait()
	close(results)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	id, creators := "", 0
	for got := range results {
		if id == "" {
			id = got.observation.intent.ID
		}
		if got.observation.intent.ID != id {
			t.Fatal("duplicate changed receipt")
		}
		if got.probe != nil {
			creators++
		}
	}
	after, _ := r.owner.store.Snapshot()
	if creators != 1 || len(after.Intents) != 1 || after.Revision != before.Revision+1 || r.policy.pending != 1 || len(r.policy.starts) != 1 {
		t.Fatal("duplicate created extra authority or consumed admission")
	}
	if !reflect.DeepEqual(before.Accounting, after.Accounting) || !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("intent changed accounting")
	}
	match, err := r.BeginIntent(intentCaller("operator:test"), "one-durable-action", "owner", "repo")
	if err != nil || match.probe != nil || match.observation.intent.ID != id {
		t.Fatal("case-equivalent retry failed")
	}
	_, err = r.BeginIntent(intentCaller("operator:test"), "one-durable-action", "owner", "renamed")
	if !errors.Is(err, errIntentConflict) {
		t.Fatalf("conflict: %v", err)
	}
	same, _ := r.owner.store.Snapshot()
	if !reflect.DeepEqual(same, after) {
		t.Fatal("retry/conflict wrote state")
	}
	other, err := r.BeginIntent(intentCaller("operator:other"), "one-durable-action", "owner", "repo")
	if err != nil || other.probe == nil || other.observation.intent.ID == id {
		t.Fatal("cross-principal collision")
	}
}
func TestBeginIntentCancellationDuringCommitNeverHandsOff(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 2)
	caller, cancel := context.WithCancel(intentCaller("operator:test"))
	s := r.owner.store
	fired := false
	s.testHook = func(phase controlStorePhase, _ *os.File) error {
		if phase == controlBeforeFileSync && !fired {
			fired = true
			cancel()
		}
		return nil
	}
	got, err := r.BeginIntent(caller, "cancelled-durable-action", "owner", "repo")
	if !errors.Is(err, context.Canceled) || got.probe != nil {
		t.Fatalf("cancelled commit handed off: %v", err)
	}
	s.testHook = nil
	again, err := r.BeginIntent(intentCaller("operator:test"), "cancelled-durable-action", "owner", "repo")
	if err != nil || again.probe != nil || again.observation.intent.State != "cancelled" || r.policy.pending != 0 || len(r.policy.starts) != 1 {
		t.Fatalf("cancelled tombstone lost or refunded: %v", err)
	}
}
func TestIntentProbeRetirementRetainsPhysicalOccupancyAndFlock(t *testing.T) {
	r, f := intentRuntimeFixture(t, 1)
	first := startIntent(t, r, 1)
	run, err := r.beginProbe(*first.probe)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.beginProbe(*first.probe); err == nil {
		t.Fatal("second physical run")
	}
	if _, err := r.endProbe(*first.probe, probeCallerCancelled); err != nil {
		t.Fatal(err)
	}
	if r.policy.pending != 1 {
		t.Fatal("cancellation released physical occupancy")
	}
	if _, err := r.BeginIntent(intentCaller("operator:other"), "another-new-action", "owner", "other"); err == nil {
		t.Fatal("retired physical work did not fill capacity")
	}
	if err := r.owner.store.Close(); !errors.Is(err, errControlRuntimeBusy) {
		t.Fatalf("raw close released owner: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.Close(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("undrained close: %v", err)
	}
	if next, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, time.Now().UTC()); !errors.Is(err, errControlStoreLocked) {
		if next != nil {
			next.Close()
		}
		t.Fatalf("undrained owner lost flock: %v", err)
	}
	run.returned()
	run.returned()
	if r.policy.pending != 0 {
		t.Fatal("physical return did not release exactly once")
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	next, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if _, err := r.beginProbe(*first.probe); err == nil {
		t.Fatal("closed handle admitted")
	}
}
func TestIntentReadPoisonRetiresEverySession(t *testing.T) {
	for _, read := range []string{"snapshot", "owner"} {
		t.Run(read, func(t *testing.T) {
			r, f := intentRuntimeFixture(t, 4)
			a, b, c := startIntent(t, r, 1), startIntent(t, r, 2), startIntent(t, r, 3)
			returned, _ := r.beginProbe(*a.probe)
			returned.returned()
			running, _ := r.beginProbe(*b.probe)
			if err := os.WriteFile(f.path, []byte("corrupt"), 0600); err != nil {
				t.Fatal(err)
			}
			var err error
			if read == "snapshot" {
				_, err = r.owner.store.Snapshot()
			} else {
				_, err = r.owner.store.ownerHandle()
			}
			r.owner.store.mu.Lock()
			poisoned := r.owner.store.failed && r.policy.pending == 1 && len(r.sessions) == 1
			r.owner.store.mu.Unlock()
			if err == nil || !poisoned {
				t.Fatal("read poison retained idle/returned authority")
			}
			for _, h := range []*probeHandle{a.probe, b.probe, c.probe} {
				select {
				case <-h.session.ctx.Done():
				default:
					t.Fatal("poison did not request cancellation outside lock")
				}
			}
			running.returned()
			if r.policy.pending != 0 || len(r.sessions) != 0 {
				t.Fatal("return after poison retained session")
			}
		})
	}
}
func TestIntentForeignHandleDoesNotPoisonOwner(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 2)
	a := startIntent(t, r, 1)
	fake := *a.probe
	fake.owner.startRevision++
	if _, err := r.beginProbe(fake); err == nil {
		t.Fatal("foreign incarnation accepted")
	}
	if r.owner.store.failed || !a.probe.session.eligible {
		t.Fatal("foreign handle poisoned legitimate session")
	}
	run, err := r.beginProbe(*a.probe)
	if err != nil {
		t.Fatal(err)
	}
	run.returned()
}

func TestIntentCopiedRuntimeCannotRetireRegisteredOwner(t *testing.T) {
	for _, operation := range []string{"end", "stop"} {
		t.Run(operation, func(t *testing.T) {
			r, _ := intentRuntimeFixture(t, 2)
			first := startIntent(t, r, 1)
			copy := *r
			var err error
			if operation == "end" {
				_, err = copy.endProbe(*first.probe, probeCallerCancelled)
			} else {
				err = copy.stop()
			}
			if err == nil {
				t.Fatal("unregistered runtime retired the registered owner's probe")
			}
			if r.owner.store.failed || !first.probe.session.eligible || r.policy.pending != 1 || r.ctx.Err() != nil {
				t.Fatal("foreign runtime changed registered ownership")
			}
		})
	}
}

func TestIntentCopiedRuntimeCloseCannotCloseRegisteredOwner(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 2)
	copied := *r
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	if r.owner.store.closed {
		t.Fatal("stop unexpectedly closed store")
	}
	if err := copied.Close(context.Background()); !errors.Is(err, errControlStoreUnavailable) {
		t.Fatalf("copy close error = %v", err)
	}
	if r.owner.store.closed {
		t.Fatal("rejected copied runtime Close closed registered owner's store")
	}
}

func TestBeginIntentRejectsInvalidInputBeforeAdmission(t *testing.T) {
	r, f := intentRuntimeFixture(t, 2)
	cancelled, cancel := context.WithCancel(intentCaller("operator:test"))
	cancel()
	for _, tc := range []struct {
		name             string
		caller           context.Context
		key, owner, repo string
	}{
		{"nil caller", nil, "valid-action-key", "owner", "repo"},
		{"untrusted caller", context.Background(), "valid-action-key", "owner", "repo"},
		{"empty principal", intentCaller(""), "valid-action-key", "owner", "repo"},
		{"invalid utf8", intentCaller("operator:\xff"), "valid-action-key", "owner", "repo"},
		{"cancelled caller", cancelled, "valid-action-key", "owner", "repo"},
		{"bad key", intentCaller("operator:test"), "short", "owner", "repo"},
		{"bad owner", intentCaller("operator:test"), "valid-action-key", "../owner", "repo"},
		{"bad repo", intentCaller("operator:test"), "valid-action-key", "owner", "../repo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := mustControlBytes(t, f.path)
			got, err := r.BeginIntent(tc.caller, tc.key, tc.owner, tc.repo)
			if err == nil || got.probe != nil || !bytes.Equal(before, mustControlBytes(t, f.path)) {
				t.Fatal("invalid request changed durable state or received authority")
			}
			if r.policy.pending != 0 || len(r.policy.starts) != 0 || len(r.sessions) != 0 {
				t.Fatal("invalid request acquired admission")
			}
		})
	}
}

func TestBeginIntentDuplicateBypassesSaturatedAdmission(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 1)
	r.policy.limits.CallerStarts = 1
	r.policy.limits.GlobalStarts = 1
	r.policy.limits.MaxTracked = 1
	first := startIntent(t, r, 1)
	before, _ := r.owner.store.Snapshot()
	duplicate, err := r.BeginIntent(intentCaller("operator:test"), "action-key-0000000000000001", "OWNER", "REPO")
	if err != nil || duplicate.probe != nil || !reflect.DeepEqual(duplicate.observation, first.observation) {
		t.Fatalf("saturated duplicate failed: %v", err)
	}
	if _, err := r.BeginIntent(intentCaller("operator:test"), "fresh-durable-action", "owner", "repo"); err == nil {
		t.Fatal("new key bypassed saturated admission")
	}
	after, _ := r.owner.store.Snapshot()
	if !reflect.DeepEqual(before, after) || r.policy.pending != 1 || len(r.policy.starts) != 1 {
		t.Fatal("duplicate or rejected new key changed admission")
	}
}

func TestIntentPhysicalReturnTransfersOriginalCooldown(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 1)
	first := startIntent(t, r, 1)
	run, err := r.beginProbe(*first.probe)
	if err != nil {
		t.Fatal(err)
	}
	ended, err := r.endProbe(*first.probe, probeSourceUnavailable)
	if err != nil {
		t.Fatal(err)
	}
	deadline := ended.intent.CooldownUntil
	setNow := func(now time.Time) {
		r.owner.store.mu.Lock()
		r.now = func() time.Time { return now }
		r.owner.store.mu.Unlock()
	}
	setNow(deadline.Add(-time.Second))
	if _, err := r.BeginIntent(intentCaller("operator:other"), "blocked-by-physical", "owner", "other"); err == nil {
		t.Fatal("terminal physical work released capacity")
	}
	run.returned()
	if r.policy.pending != 0 || r.policy.targets[first.probe.session.target].coolUntil != deadline {
		t.Fatal("physical return extended the durable cooldown")
	}
	if _, err := r.BeginIntent(intentCaller("operator:other"), "blocked-by-cooldown", "owner", "other"); err == nil {
		t.Fatal("cooldown transfer opened global capacity")
	}
	setNow(deadline)
	if _, err := r.BeginIntent(intentCaller("operator:other"), "after-old-cooldown", "owner", "repo"); err != nil {
		t.Fatalf("physical return reset cooldown: %v", err)
	}
}

func TestIntentCancellationDuringPhysicalStages(t *testing.T) {
	for _, stage := range []string{"before begin", "metadata", "ref", "after return"} {
		t.Run(stage, func(t *testing.T) {
			r, _ := intentRuntimeFixture(t, 2)
			caller, cancel := context.WithCancel(intentCaller("operator:test"))
			defer cancel()
			first, err := r.BeginIntent(caller, "cancel-physical-action", "owner", "repo")
			if err != nil {
				t.Fatal(err)
			}
			var physicalDone chan struct{}
			var release chan struct{}
			if stage != "before begin" {
				run, err := r.beginProbe(*first.probe)
				if err != nil {
					t.Fatal(err)
				}
				physicalDone, release = make(chan struct{}), make(chan struct{})
				started := make(chan struct{})
				go func() {
					defer close(physicalDone)
					defer run.returned()
					// The blocked stage deliberately ignores cancellation, as a
					// metadata or ref transport may do until its actual return.
					close(started)
					<-release
				}()
				<-started
				if stage == "after return" {
					close(release)
					<-physicalDone
				}
			}
			cancel()
			select {
			case <-first.probe.session.ctx.Done():
			case <-time.After(2 * time.Second):
				t.Fatal("caller cancellation did not retire probe")
			}
			snapshot, err := r.owner.store.Snapshot()
			if err != nil || snapshot.Intents[0].State != "cancelled" {
				t.Fatalf("missing cancellation tombstone: %v", err)
			}
			r.owner.store.mu.Lock()
			pending := r.policy.pending
			r.owner.store.mu.Unlock()
			if stage == "metadata" || stage == "ref" {
				if pending != 1 {
					t.Error("logical cancellation released blocked physical work")
				}
				close(release)
				<-physicalDone
			} else if pending != 0 {
				t.Error("idle/returned cancellation retained capacity")
			}
			if _, err := r.beginProbe(*first.probe); err == nil {
				t.Fatal("cancelled handle began physical work")
			}
		})
	}
}

func TestIntentWriteFailureRetiresAllAuthorityUntilPhysicalReturn(t *testing.T) {
	for _, phase := range []controlStorePhase{controlBeforeWrite, controlBeforeFileSync, controlBeforeClose, controlBeforeRename, controlAfterRename, controlBeforeDirectorySync, controlBeforeReadback, controlBeforeReturn} {
		t.Run(string(phase), func(t *testing.T) {
			r, f := intentRuntimeFixture(t, 4)
			first, second := startIntent(t, r, 1), startIntent(t, r, 2)
			run, err := r.beginProbe(*first.probe)
			if err != nil {
				t.Fatal(err)
			}
			ledger := controlLedgerBytes(t, f.ledgerPath)
			r.owner.store.testHook = func(at controlStorePhase, _ *os.File) error {
				if at == phase {
					return errors.New("injected")
				}
				return nil
			}
			got, err := r.BeginIntent(intentCaller("operator:test"), "failed-durable-action", "owner", "other")
			r.owner.store.mu.Lock()
			failed := r.owner.store.failed
			r.owner.store.mu.Unlock()
			if err == nil || got.probe != nil || !failed {
				t.Fatal("uncertain insertion handed out authority")
			}
			if r.policy.pending != 1 || len(r.sessions) != 1 || first.probe.session.eligible || second.probe.session.eligible {
				t.Fatal("write poison did not retain exactly the physical reservation")
			}
			run.returned()
			run.returned()
			if r.policy.pending != 0 || len(r.sessions) != 0 {
				t.Fatal("poison cleanup did not release exactly once")
			}
			if !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("runtime write mutated ledger")
			}
		})
	}
}

func seedIntentSnapshot(t *testing.T, s *controlStore, candidate controlSnapshot) {
	t.Helper()
	s.mu.Lock()
	err := s.replaceIntentRuntimeLocked(s.snapshot.Revision, candidate)
	s.unlockControl()
	if err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}
}

func TestBeginIntentDurableSaturationStillObservesOldKey(t *testing.T) {
	for _, bound := range []string{"records", "bytes"} {
		t.Run(bound, func(t *testing.T) {
			r, f := intentRuntimeFixture(t, 2)
			candidate, _ := r.owner.store.Snapshot()
			// Retained terminal receipts have no live owners. Full-growth rows
			// exercise prepaid byte capacity; compact rows reach the record cap.
			for n := 1; n <= maxControlRecords; n++ {
				i := controlIntentFixture(n)
				i.State, i.Reason, i.Interest = "cancelled", "cancelled", "cancelled"
				i.Terminal = i.Updated
				if n == 1 {
					i.Principal = "operator:test"
					i.KeyDigest, _ = intentKeyDigest("old-retained-action")
				}
				if bound == "records" {
					raw, _ := json.Marshal(i)
					i.GrowthCeiling = len(raw)
				}
				candidate.Intents = append(candidate.Intents, i)
				if bound == "bytes" {
					if _, err := encodeControlSnapshot(candidate); errors.Is(err, errControlCapacity) {
						candidate.Intents = candidate.Intents[:len(candidate.Intents)-1]
						break
					} else if err != nil {
						t.Fatal(err)
					}
				}
			}
			seedIntentSnapshot(t, r.owner.store, candidate)
			before := mustControlBytes(t, f.path)
			got, err := r.BeginIntent(intentCaller("operator:test"), "old-retained-action", "owner", "repo")
			if err != nil || got.probe != nil || got.observation.intent.State != "cancelled" {
				t.Fatalf("durably full store lost retained retry: %v", err)
			}
			_, err = r.BeginIntent(intentCaller("operator:test"), "new-over-capacity-action", "owner", "repo")
			if !errors.Is(err, errControlCapacity) || r.owner.store.failed {
				t.Fatalf("new key bypassed capacity or poisoned owner: %v", err)
			}
			if r.policy.pending != 0 || len(r.sessions) != 0 || len(r.policy.starts) != 1 || !bytes.Equal(before, mustControlBytes(t, f.path)) {
				t.Fatal("capacity refusal wrote a tombstone, refunded rate, or retained pending")
			}
		})
	}
}

func TestBeginIntentRetainedRetryNeverReopensAfterRetryUntil(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 2)
	first := startIntent(t, r, 1)
	terminal, err := r.endProbe(*first.probe, probeIdentityWithheld)
	if err != nil {
		t.Fatal(err)
	}
	r.owner.store.mu.Lock()
	r.now = func() time.Time { return terminal.intent.RetryUntil.Add(24 * time.Hour) }
	r.owner.store.mu.Unlock()
	before, _ := r.owner.store.Snapshot()
	got, err := r.BeginIntent(intentCaller("operator:test"), "action-key-0000000000000001", "owner", "repo")
	if err != nil || got.probe != nil || !reflect.DeepEqual(got.observation, terminal) {
		t.Fatalf("old key changed outcome: %v", err)
	}
	after, _ := r.owner.store.Snapshot()
	if !reflect.DeepEqual(before, after) {
		t.Fatal("old retry wrote new eligibility")
	}
}

func TestBeginIntentTimeAndRevisionPreflightRetainOnlyRateCharge(t *testing.T) {
	for _, boundary := range []string{"zero", "overflow time", "revision"} {
		t.Run(boundary, func(t *testing.T) {
			r, f := intentRuntimeFixture(t, 2)
			if boundary == "revision" {
				// The private writer owns the increment, including the last
				// representable revision. Seed a canonical baseline at its limit.
				s := r.owner.store
				snapshot, _ := s.Snapshot()
				snapshot.Revision = math.MaxUint64
				data, err := encodeControlSnapshot(snapshot)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(f.path, data, 0600); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(f.path)
				if err != nil {
					t.Fatal(err)
				}
				s.snapshot, s.snapshotInfo, s.digest = snapshot, info, sha256.Sum256(data)
			} else {
				now := time.Time{}
				if boundary == "overflow time" {
					now = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)
				}
				r.now = func() time.Time { return now }
			}
			before := mustControlBytes(t, f.path)
			got, err := r.BeginIntent(intentCaller("operator:test"), "invalid-boundary-action", "owner", "repo")
			if err == nil || got.probe != nil || r.owner.store.failed || r.policy.pending != 0 || len(r.policy.starts) != 1 || !bytes.Equal(before, mustControlBytes(t, f.path)) {
				t.Fatalf("invalid boundary mutated state or lost charged attempt: %v", err)
			}
		})
	}
}

func TestIntentRestartInterruptsCommittedProbeWithoutNewOwner(t *testing.T) {
	f := reconciledOpenFixture(t)
	s, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	before, _ := s.Snapshot()
	lost := controlIntentFixture(1)
	lost.Principal = "operator:test"
	lost.KeyDigest, _ = intentKeyDigest("lost-response-action")
	candidate := cloneControlSnapshot(before)
	candidate.Intents = append(candidate.Intents, lost)
	seedIntentSnapshot(t, s, candidate)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	r, err := next.newIntentRuntime(context.Background(), DefaultAdmissionLimits(), 2)
	if err != nil {
		next.Close()
		t.Fatal(err)
	}
	defer r.Close(context.Background())
	got, err := r.BeginIntent(intentCaller("operator:test"), "lost-response-action", "owner", "repo")
	if err != nil || got.probe != nil || got.observation.intent.ID != lost.ID || got.observation.intent.State != "interrupted" {
		t.Fatalf("restart recreated a probe owner: %v", err)
	}
	if r.owner.startRevision <= before.Accounting.OwnerStartRevision || r.policy.pending != 0 || len(r.policy.starts) != 0 {
		t.Fatal("restart reused incarnation or charged a retry")
	}
}

func TestIntentRuntimeRequiresReconciledSingleOwner(t *testing.T) {
	f := reconciledOpenFixture(t)
	inspection, err := openControlStore(f.path, f.ledger, f.artifacts)
	if err != nil {
		t.Fatal(err)
	}
	if runtime, err := inspection.newIntentRuntime(context.Background(), DefaultAdmissionLimits(), 2); err == nil || runtime != nil {
		t.Fatal("inspection owner created a live runtime")
	}
	if err := inspection.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	for _, maxJobs := range []int{0, 65} {
		if runtime, err := s.newIntentRuntime(context.Background(), DefaultAdmissionLimits(), maxJobs); err == nil || runtime != nil || s.runtime != nil {
			t.Fatal("invalid construction published runtime")
		}
	}
	r, err := s.newIntentRuntime(context.Background(), DefaultAdmissionLimits(), 2)
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	defer r.Close(context.Background())
	if other, err := s.newIntentRuntime(context.Background(), DefaultAdmissionLimits(), 2); err == nil || other != nil || s.runtime != r {
		t.Fatal("second wrapper replaced sole policy owner")
	}
}

func TestIntentRuntimeRestoresAbsoluteCooldownAndRejectsTrackingOverflow(t *testing.T) {
	for _, tracked := range []int{1, 2} {
		t.Run(fmt.Sprint(tracked), func(t *testing.T) {
			f := reconciledOpenFixture(t)
			snapshot := reconciledFixtureSnapshot(t, f)
			until := time.Now().UTC().Add(time.Hour)
			for n := 1; n <= 2; n++ {
				i := controlIntentFixture(n)
				i.RequestedName = fmt.Sprintf("repo%d", n)
				i.RequestHash, _ = intentRequestFingerprint(i.RequestedOwner, i.RequestedName)
				i.State, i.Reason, i.Terminal, i.CooldownUntil = "failed", "source_unavailable", i.Updated, until
				snapshot.Intents = append(snapshot.Intents, i)
			}
			writeReconciledFixture(t, f, snapshot)
			s, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, time.Now().UTC())
			if err != nil {
				t.Fatal(err)
			}
			limits := DefaultAdmissionLimits()
			limits.MaxTracked, limits.FailureCooldown = tracked, time.Second
			r, err := s.newIntentRuntime(context.Background(), limits, 4)
			if tracked == 1 {
				defer s.Close()
				if err == nil || r != nil || s.runtime != nil {
					t.Fatal("cooldown overflow published runtime")
				}
				return
			}
			if err != nil {
				s.Close()
				t.Fatal(err)
			}
			defer r.Close(context.Background())
			for _, entry := range r.policy.targets {
				if !entry.coolUntil.Equal(until) {
					t.Fatal("configuration change reset restored deadline")
				}
			}
			if _, err := r.BeginIntent(intentCaller("operator:test"), "fresh-cooldown-action", "OWNER", "REPO1"); err == nil {
				t.Fatal("restored cooldown alias bypassed")
			}
		})
	}
}

func TestIntentAdmissionCountsRetainedFailuresDisjointly(t *testing.T) {
	now := time.Now().UTC()
	s := &controlStore{}
	r := &intentRuntime{owner: controlOwner{store: s}, now: func() time.Time { return now }, sessions: map[string]*probeSession{}}
	for n := 1; n <= 4; n++ {
		i := controlIntentFixture(n)
		i.State, i.CooldownUntil = "failed", now.Add(time.Minute)
		if n <= 2 {
			i.ExecutionID = "shared-execution"
		}
		s.snapshot.Intents = append(s.snapshot.Intents, i)
	}
	// Two attached failures are one execution unit; the third is an
	// independent failure, and the fourth is already charged as pending.
	r.sessions[s.snapshot.Intents[3].ID] = &probeSession{}
	got, err := r.admissionOccupancyLocked("owner/other")
	if err != nil || got != 2 {
		t.Fatalf("shared or pending failure counted twice: %d %v", got, err)
	}
}

func TestIntentTerminalWriteFailureStillRequiresPhysicalDrain(t *testing.T) {
	for _, operation := range []string{"end", "close"} {
		t.Run(operation, func(t *testing.T) {
			r, f := intentRuntimeFixture(t, 2)
			first := startIntent(t, r, 1)
			run, err := r.beginProbe(*first.probe)
			if err != nil {
				t.Fatal(err)
			}
			defer run.returned()
			failed := make(chan struct{})
			var failedOnce sync.Once
			r.owner.store.testHook = func(at controlStorePhase, _ *os.File) error {
				if at == controlBeforeFileSync {
					failedOnce.Do(func() { close(failed) })
					return errors.New("terminal write failed")
				}
				return nil
			}
			if operation == "end" {
				_, err = r.endProbe(*first.probe, probeSourceUnavailable)
			} else {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				err = r.Close(ctx)
			}
			// Close now returns on its caller deadline independently of durable
			// terminalization. Observe the actual write before asserting retirement.
			select {
			case <-failed:
			case <-time.After(time.Second):
				t.Fatal("physical shutdown did not attempt terminal write")
			}
			r.owner.store.mu.Lock()
			pending, eligible := r.policy.pending, first.probe.session.eligible
			r.owner.store.unlockControl()
			if err == nil || pending != 1 || eligible {
				t.Fatal("terminal uncertainty released physical owner")
			}
			if err := r.owner.store.Close(); !errors.Is(err, errControlRuntimeBusy) {
				t.Fatal("raw close released poisoned live owner")
			}
			// Pending evidence can make Open fail before it reaches flock;
			// check the OS lock directly to prove ownership is still retained.
			lock, err := os.OpenFile(f.path+".lock", os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			lockErr := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			_ = lock.Close()
			if !errors.Is(lockErr, syscall.EWOULDBLOCK) {
				t.Fatalf("terminal failure lost flock: %v", lockErr)
			}
			run.returned()
			if err := r.Close(context.Background()); !errors.Is(err, errControlStoreUnavailable) {
				t.Fatalf("poison drain outcome: %v", err)
			}
		})
	}
}
