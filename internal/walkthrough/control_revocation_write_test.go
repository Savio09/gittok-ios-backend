package walkthrough

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"syscall"
	"testing"
	"time"
)

func revocationRuntimeFixture(t *testing.T) (*intentRuntime, controlOwnersFixture) {
	t.Helper()
	f := reconciledOpenFixture(t)
	initial, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if err := initial.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot := reconciledFixtureSnapshot(t, f)
	for n, id := range []int64{12, 13} {
		e := revocationExecutionFixture(n+1, id, executionReady)
		if n == 0 {
			call := controlCallFixture()
			call.Disposition = "settled"
			actual := int64(10)
			call.ActualMicros = &actual
			e.Calls = []controlCall{call}
			// Only temporary fixture accounting is prepared before opening the
			// runtime. The transaction must never touch this ledger afterward.
			reconciliationReserve(t, f, e.ID, call.ID, call.MaximumMicros, true)
		}
		snapshot.Executions = append(snapshot.Executions, e)
		snapshot.Intents = append(snapshot.Intents, controlAttachedIntentFixture(e, n+1))
	}
	writeReconciledFixture(t, f, snapshot)
	s, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	limits := DefaultAdmissionLimits()
	limits.ActivePerCaller, limits.CallerStarts = 4, 10
	r, err := s.newIntentRuntime(context.Background(), limits, 4)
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

func TestControlRevocationTransactionCommitsWholeBatchOnce(t *testing.T) {
	r, f := revocationRuntimeFixture(t)
	before, err := r.owner.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	ledger, marker := controlLedgerBytes(t, f.ledgerPath), mustControlBytes(t, f.path+".lock")
	if err := r.revokeRepositories([]int64{13, 12}); err != nil {
		t.Fatal(err)
	}
	after, err := r.owner.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision != before.Revision+1 {
		t.Fatal("batch did not commit exactly one revision")
	}
	for n, e := range after.Executions {
		if e.State != executionUnavailable || e.Generation != before.Executions[n].Generation+1 || e.Publication != nil || e.ArtifactID != "" {
			t.Fatal("partial batch persisted")
		}
		if !reflect.DeepEqual(e.Calls, before.Executions[n].Calls) {
			t.Fatal("revocation altered financial evidence")
		}
	}
	for _, i := range after.Intents {
		if i.State != "unavailable" || i.ArtifactID != "" {
			t.Fatal("receipt escaped atomic batch")
		}
	}
	if !reflect.DeepEqual(after.Accounting, before.Accounting) || !reflect.DeepEqual(after.Migration, before.Migration) || r.owner.startRevision != before.Accounting.OwnerStartRevision {
		t.Fatal("revocation rewrote immutable evidence or incarnation")
	}
	if !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) || !bytes.Equal(marker, mustControlBytes(t, f.path+".lock")) {
		t.Fatal("runtime transaction changed ledger or owner marker")
	}
	data := mustControlBytes(t, f.path)
	for _, ids := range [][]int64{{12, 13}, {999}} {
		if err := r.revokeRepositories(ids); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(data, mustControlBytes(t, f.path)) {
			t.Fatal("validated no-op wrote a new revision")
		}
	}
}

func TestControlRevocationTransactionRejectsCopiedRuntime(t *testing.T) {
	r, f := revocationRuntimeFixture(t)
	before := mustControlBytes(t, f.path)
	copy := *r
	if err := copy.revokeRepositories([]int64{999}); err == nil {
		t.Fatal("foreign wrapper acknowledged a no-op")
	}
	if err := copy.revokeRepositories([]int64{12}); err == nil {
		t.Fatal("foreign wrapper committed revocation")
	}
	if r.owner.store.failed || r.ctx.Err() != nil || !bytes.Equal(before, mustControlBytes(t, f.path)) {
		t.Fatal("foreign wrapper changed legitimate ownership")
	}
}

func TestControlRevocationTransactionPreservesUnassociatedProbe(t *testing.T) {
	r, _ := revocationRuntimeFixture(t)
	intent := startIntent(t, r, 31)
	run, err := r.beginProbe(*intent.probe)
	if err != nil {
		t.Fatal(err)
	}
	defer run.returned()
	if err := r.revokeRepositories([]int64{12, 13}); err != nil {
		t.Fatal(err)
	}
	r.owner.store.mu.Lock()
	preserved := r.policy.pending == 1 && len(r.sessions) == 1 && intent.probe.session.eligible
	r.owner.store.mu.Unlock()
	if !preserved || run.ctx.Err() != nil {
		t.Fatal("revocation invented an association for identity-less physical work")
	}
}

func TestControlRevocationTransactionNoOpStillValidates(t *testing.T) {
	for _, invalid := range []string{"batch", "time", "stopping", "cancelled", "poisoned"} {
		t.Run(invalid, func(t *testing.T) {
			r, f := revocationRuntimeFixture(t)
			before := mustControlBytes(t, f.path)
			ids := []int64{999}
			switch invalid {
			case "batch":
				ids = []int64{999, 999}
			case "time":
				r.now = func() time.Time { return time.Time{} }
			case "stopping":
				if err := r.stop(); err != nil {
					t.Fatal(err)
				}
			case "cancelled":
				r.cancel()
			case "poisoned":
				r.owner.store.mu.Lock()
				r.owner.store.poisonLocked()
				r.owner.store.unlockControl()
			}
			if err := r.revokeRepositories(ids); err == nil {
				t.Fatal("invalid no-op acknowledged")
			}
			if !bytes.Equal(before, mustControlBytes(t, f.path)) {
				t.Fatal("invalid no-op wrote state")
			}
		})
	}
}

func TestControlRevocationTransactionDoesNotTakeArtifactLock(t *testing.T) {
	r, f := revocationRuntimeFixture(t)
	f.artifacts.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- r.revokeRepositories([]int64{12, 13}) }()
	select {
	case err := <-done:
		f.artifacts.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		f.artifacts.mu.Unlock()
		<-done
		t.Fatal("revocation nested an artifact dependency lock")
	}
}

func TestControlRevocationTransactionPoisonsAtEveryWritePhase(t *testing.T) {
	for _, phase := range []controlStorePhase{controlBeforeWrite, controlBeforeFileSync, controlBeforeClose, controlBeforeRename, controlAfterRename, controlBeforeDirectorySync, controlBeforeReadback, controlBeforeReturn} {
		t.Run(string(phase), func(t *testing.T) {
			r, f := revocationRuntimeFixture(t)
			idle, returned, running := startIntent(t, r, 21), startIntent(t, r, 22), startIntent(t, r, 23)
			finishedRun, err := r.beginProbe(*returned.probe)
			if err != nil {
				t.Fatal(err)
			}
			finishedRun.returned()
			run, err := r.beginProbe(*running.probe)
			if err != nil {
				t.Fatal(err)
			}
			defer run.returned()
			ledger := controlLedgerBytes(t, f.ledgerPath)
			r.owner.store.testHook = func(at controlStorePhase, _ *os.File) error {
				if at == phase {
					return errors.New("injected revocation uncertainty")
				}
				return nil
			}
			if err := r.revokeRepositories([]int64{12, 13}); err == nil {
				t.Fatal("uncertain revocation acknowledged")
			}
			r.owner.store.mu.Lock()
			poisoned := r.owner.store.failed && r.policy.pending == 1 && len(r.sessions) == 1 && !idle.probe.session.eligible && !returned.probe.session.eligible && !running.probe.session.eligible
			r.owner.store.mu.Unlock()
			if !poisoned {
				t.Fatal("revocation failure did not retire all sessions while retaining physical work")
			}
			for _, probe := range []*probeHandle{idle.probe, returned.probe, running.probe} {
				select {
				case <-probe.session.ctx.Done():
				default:
					t.Fatal("poison cancellation was not delivered after unlock")
				}
			}
			if err := r.revokeRepositories([]int64{999}); err == nil {
				t.Fatal("poisoned owner acknowledged no-op")
			}
			if err := r.owner.store.Close(); !errors.Is(err, errControlRuntimeBusy) {
				t.Fatal("poisoned physical work lost raw-close guard")
			}
			lock, err := os.OpenFile(f.path+".lock", os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			lockErr := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			_ = lock.Close()
			if !errors.Is(lockErr, syscall.EWOULDBLOCK) {
				t.Fatalf("poison released physical owner flock: %v", lockErr)
			}
			run.returned()
			run.returned()
			r.owner.store.mu.Lock()
			drained := r.policy.pending == 0 && len(r.sessions) == 0
			r.owner.store.mu.Unlock()
			if !drained {
				t.Fatal("actual return did not finish poison cleanup exactly once")
			}
			if !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("failed transaction changed ledger evidence")
			}
		})
	}
}

func TestControlRevocationTransactionRejectsReadbackAndFinalTampering(t *testing.T) {
	for _, phase := range []controlStorePhase{controlBeforeReadback, controlBeforeReturn} {
		t.Run(string(phase), func(t *testing.T) {
			r, f := revocationRuntimeFixture(t)
			r.owner.store.testHook = func(at controlStorePhase, _ *os.File) error {
				if at == phase {
					return os.WriteFile(f.path, []byte("changed after rename"), 0600)
				}
				return nil
			}
			if err := r.revokeRepositories([]int64{12, 13}); err == nil {
				t.Fatal("rename alone acknowledged tampered revocation")
			}
			if _, err := r.owner.store.ownerHandle(); err == nil {
				t.Fatal("final uncertainty minted a valid owner")
			}
		})
	}
}

func TestControlIntentWriterStillRejectsExecutionMutation(t *testing.T) {
	r, f := revocationRuntimeFixture(t)
	before := mustControlBytes(t, f.path)
	candidate, err := r.owner.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	candidate.Executions[0].Generation++
	candidate.Executions[0].Publication.Generation++
	r.owner.store.mu.Lock()
	err = r.owner.store.replaceIntentRuntimeLocked(candidate.Revision, candidate)
	r.owner.store.unlockControl()
	if !errors.Is(err, errControlSnapshot) || !bytes.Equal(before, mustControlBytes(t, f.path)) {
		t.Fatal("factored intent writer accepted changed execution")
	}
	if _, err := r.owner.store.Snapshot(); err != nil {
		t.Fatal("invalid intent candidate poisoned healthy owner")
	}
}
