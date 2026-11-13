package walkthrough

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func admittedCleanupQueue(t *testing.T) (*offlineAdmissionOwner, *queuedExecution) {
	t.Helper()
	o, _ := offlineAdmissionFixture(t)
	h := startIntent(t, o.runtime, 891)
	got, err := o.adapter.acquireAndAdmit(*h.probe)
	if err != nil {
		t.Fatal(err)
	}
	s := o.runtime.owner.store
	s.mu.Lock()
	q := o.runtime.queues[got.observation.intent.ExecutionID]
	s.unlockControl()
	return o, q
}
func TestQueueCleanupDirectTerminationRetiresOwner(t *testing.T) {
	o, q := admittedCleanupQueue(t)
	status, c, err := q.handle.Terminate(githubclient.QueueCancelled)
	if err != nil || status != githubclient.TerminationComplete {
		t.Fatalf("termination %v %v", status, err)
	}
	<-c.Done()
	s := o.runtime.owner.store
	deadline := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		retained, eligible := o.runtime.queues[q.id] == q, q.eligible
		s.unlockControl()
		if !retained {
			if eligible {
				t.Fatal("cleaned owner eligible")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("completed direct termination stranded runtime owner")
		}
		time.Sleep(time.Millisecond)
	}
}
func TestQueueCleanupPendingNotCommittedProgresses(t *testing.T) {
	o, q := admittedCleanupQueue(t)
	r := o.runtime
	s := r.owner.store
	entered, release := make(chan struct{}), make(chan struct{})
	s.mu.Lock()
	oldNow := r.now
	r.now = func() time.Time {
		s.afterUnlock = append(s.afterUnlock, func() { close(entered); <-release })
		return time.Time{}
	}
	s.unlockControl()
	done := make(chan githubclient.TerminationStatus, 1)
	go func() { status, _, _ := q.handle.Terminate(githubclient.QueueCancelled); done <- status }()
	<-entered
	s.mu.Lock()
	r.now = oldNow
	s.unlockControl()
	q.wake <- struct{}{}
	// The gate is definitely running a competing attempt while its callback is held.
	status, _, err := q.handle.Terminate(githubclient.QueueStopped)
	if status != githubclient.TerminationPending || err != nil {
		t.Fatalf("competing attempt %v %v", status, err)
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	if status := <-done; status != githubclient.TerminationNotCommitted {
		t.Fatalf("attempt %v", status)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	err = o.Close(ctx)
	if ctx.Err() != nil {
		q.handle.Terminate(githubclient.QueueStopped)
		t.Fatalf("Pending observer stranded after NotCommitted: %v", err)
	}
	if !errors.Is(err, errControlStoreUnavailable) {
		t.Fatalf("preflight failure not reported: %v", err)
	}
}
func TestQueueCleanupReleaseFailureKeepsCompletionOpen(t *testing.T) {
	o, q := admittedCleanupQueue(t)
	repairFailedCleanupFixture(t, o)
	o.artifacts.mu.Lock()
	o.artifacts.failed = true
	o.artifacts.mu.Unlock()
	status, c, err := q.handle.Terminate(githubclient.QueueCancelled)
	if c == nil {
		t.Fatal("missing exact completion")
	}
	select {
	case <-c.Done():
		t.Errorf("failed physical release closed final completion (status=%v err=%v)", status, err)
	default:
	}
	if status != githubclient.TerminationCleanupFailed || err == nil {
		t.Errorf("release outcome %v %v", status, err)
	}
	attempt := c.Attempt()
	if attempt == nil {
		t.Fatal("missing failed attempt")
	}
	<-attempt.Done()
	copied := *attempt
	if outcome, e := copied.Result(); outcome != githubclient.TerminationCleanupFailed || e == nil {
		t.Fatalf("attempt lost cleanup failure: %v %v", outcome, e)
	}
	if result, _ := c.Result(); result != githubclient.TerminationPending {
		t.Fatal("final completion falsely resolved")
	}
	assertCleanupShutdownRetained(t, o, 1, 0)
	if o.adapter.gate.Stats().Leases < 1 {
		t.Error("failed release dropped original gate pin")
	}
}
func TestQueueCleanupSpeculativeFailureRetainsDrain(t *testing.T) {
	o, f := offlineAdmissionFixture(t)
	repairFailedCleanupFixture(t, o)
	r := o.runtime
	s := r.owner.store
	h := startIntent(t, r, 893)
	s.mu.Lock()
	s.testHook = func(at controlStorePhase, _ *os.File) error {
		if at == controlBeforeWrite {
			o.artifacts.mu.Lock()
			o.artifacts.failed = true
			o.artifacts.mu.Unlock()
			return errors.New("write fault")
		}
		return nil
	}
	s.unlockControl()
	if _, err := o.adapter.acquireAndAdmit(*h.probe); err == nil {
		t.Fatal("expected admission failure")
	}
	s.mu.Lock()
	sessions, pending := len(r.sessions), r.policy.pending
	s.unlockControl()
	if sessions != 0 || pending != 0 {
		t.Fatal("actual return retained physical session")
	}
	select {
	case <-r.drained:
		t.Error("failed speculative release lost independent drain charge")
	default:
	}
	if o.adapter.gate.Stats().Leases < 1 {
		t.Error("failed speculative release dropped original preparation pin")
	}
	assertCleanupShutdownRetained(t, o, 0, 1)
	if opened, err := generation.OpenLedger(f.ledgerPath, generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, time.Now); !errors.Is(err, generation.ErrLedgerLocked) {
		if opened != nil {
			opened.Close()
		}
		t.Fatalf("failed cleanup released exclusive ledger ownership: %v", err)
	}
}

func assertCleanupShutdownRetained(t *testing.T, o *offlineAdmissionOwner, queues, preparations int) {
	t.Helper()
	r := o.runtime
	s := r.owner.store
	s.mu.Lock()
	gotQ, gotP, pending := len(r.queues), len(r.preparationCleanup), r.policy.pending
	occupancy, err := r.admissionOccupancyLocked("unrelated/target")
	targets := 0
	for _, target := range r.policy.targets {
		targets += target.inFlight
	}
	s.unlockControl()
	o.artifacts.mu.Lock()
	leases := len(o.artifacts.leases)
	o.artifacts.mu.Unlock()
	if leases != queues+preparations || targets != queues+preparations {
		t.Fatalf("cleanup lost physical/target reservation: leases=%d targets=%d", leases, targets)
	}
	if err != nil || gotQ != queues || gotP != preparations || pending != 0 || occupancy != queues+preparations {
		t.Fatalf("cleanup accounting: queues=%d prep=%d pending=%d occupancy=%d err=%v", gotQ, gotP, pending, occupancy, err)
	}
	if err := s.Close(); !errors.Is(err, errControlRuntimeBusy) {
		t.Fatalf("raw close discarded cleanup: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := o.Close(ctx); !errors.Is(err, errControlStoreUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("failed cleanup shutdown result: %v", err)
	}
	select {
	case <-r.drained:
		t.Fatal("failed resources drained")
	default:
	}
	s.mu.Lock()
	closed := s.closed
	s.unlockControl()
	if closed {
		t.Fatal("failed resources closed dependencies")
	}
	if _, err := o.ledger.Inventory(); err != nil {
		t.Fatalf("retained ledger was closed: %v", err)
	}
}

// This is fixture teardown only: a failed artifact store has no production
// recovery API. Restore its private test state only after retention assertions.
func repairFailedCleanupFixture(t *testing.T, o *offlineAdmissionOwner) {
	t.Helper()
	t.Cleanup(func() {
		r := o.runtime
		s := r.owner.store
		s.mu.Lock()
		var queues, prepared []*queuedExecution
		for _, q := range r.queues {
			queues = append(queues, q)
		}
		for q := range r.preparationCleanup {
			prepared = append(prepared, q)
		}
		s.testHook = nil
		s.unlockControl()
		for _, q := range queues {
			_, c, _ := q.handle.Terminate(githubclient.QueueStopped)
			if c != nil {
				if a := c.Attempt(); a != nil {
					<-a.Done()
				}
			}
		}
		o.artifacts.mu.Lock()
		o.artifacts.failed = false
		o.artifacts.mu.Unlock()
		for _, q := range append(queues, prepared...) {
			if err := o.artifacts.Release(q.reservation); err != nil {
				t.Error(err)
			}
			s.mu.Lock()
			q.released = true
			q.releaseErr = nil
			s.unlockControl()
			if q.preparation != nil {
				q.preparation.Close()
			}
		}
		for _, q := range queues {
			_, c, err := q.handle.Terminate(githubclient.QueueStopped)
			if err != nil {
				t.Error(err)
			}
			if c != nil {
				<-c.Done()
			}
		}
		s.mu.Lock()
		for _, q := range queues {
			q.cleaned = true
			delete(r.queues, q.id)
			delete(r.queueCleanup, q)
		}
		for _, q := range prepared {
			delete(r.preparationCleanup, q)
		}
		r.signalDrainLocked()
		s.unlockControl()
	})
}

func TestQueueCleanupAttachedLoserRetainsPreparationOnReleaseFailure(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	repairFailedCleanupFixture(t, o)
	r := o.runtime
	s := r.owner.store
	first, second := startIntent(t, r, 894), startIntent(t, r, 895)
	s.mu.Lock()
	commits := 0
	s.testHook = func(at controlStorePhase, _ *os.File) error {
		if at == controlBeforeReturn {
			commits++
			if commits == 2 {
				o.artifacts.mu.Lock()
				o.artifacts.failed = true
				o.artifacts.mu.Unlock()
			}
		}
		return nil
	}
	s.unlockControl()
	o.artifacts.mu.Lock()
	type answer struct {
		result admitProbeResult
		err    error
	}
	done := make(chan answer, 2)
	for _, h := range []probeHandle{*first.probe, *second.probe} {
		go func(h probeHandle) { got, err := o.adapter.acquireAndAdmit(h); done <- answer{got, err} }(h)
	}
	deadline := time.Now().Add(time.Second)
	for o.adapter.gate.Stats().Leases < 4 {
		if time.Now().After(deadline) {
			o.artifacts.mu.Unlock()
			t.Fatal("both preparations not created")
		}
		time.Sleep(time.Millisecond)
	}
	o.artifacts.mu.Unlock()
	attached := false
	for n := 0; n < 2; n++ {
		got := <-done
		if got.result.kind == githubclient.AdmissionAttached {
			attached = true
			if got.err == nil {
				t.Error("attached loser hid cleanup failure")
			}
		} else if got.err != nil {
			t.Fatal(got.err)
		}
	}
	if !attached {
		t.Fatal("race did not attach loser")
	}
	s.mu.Lock()
	s.testHook = nil
	callers := r.activeCallerLocked("operator:test")
	sessions := len(r.sessions)
	s.unlockControl()
	if callers != 2 || sessions != 0 {
		t.Fatalf("caller interest double counted or physical return lost: callers=%d sessions=%d", callers, sessions)
	}
	assertCleanupShutdownRetained(t, o, 1, 1)
	if o.adapter.gate.Stats().Leases != 2 {
		t.Fatal("winner or losing preparation pin lost")
	}
}

func TestQueueCleanupConcurrentPoisonAttemptDeliversCompletion(t *testing.T) {
	o, q := admittedCleanupQueue(t)
	r := o.runtime
	s := r.owner.store
	entered, release := make(chan struct{}), make(chan struct{})
	s.mu.Lock()
	oldNow := r.now
	r.now = func() time.Time {
		s.afterUnlock = append(s.afterUnlock, func() { close(entered); <-release })
		return time.Time{}
	}
	s.unlockControl()
	initial := make(chan githubclient.TerminationStatus, 1)
	go func() { status, _, _ := q.handle.Terminate(githubclient.QueueCancelled); initial <- status }()
	<-entered
	status, c, err := q.handle.Terminate(githubclient.QueueStopped)
	if status != githubclient.TerminationPending || err != nil {
		t.Fatal("initial operation not pending")
	}
	firstAttempt := c.Attempt()
	o.artifacts.mu.Lock()
	artifactLocked := true
	defer func() {
		if artifactLocked {
			o.artifacts.mu.Unlock()
		}
	}()
	competing := make(chan struct{})
	type competingResult struct {
		status     githubclient.TerminationStatus
		completion *githubclient.QueueCompletion
		err        error
	}
	competitorDone := make(chan competingResult, 1)
	s.mu.Lock()
	r.now = oldNow
	// Explicitly establish poison in a detached callback and await the first
	// attempt before launching another no-write caller. Either caller may win;
	// both must observe the same physical cleanup and final completion.
	s.afterUnlock = append(s.afterUnlock, func() {
		s.mu.Lock()
		s.poisonLocked()
		s.unlockControl()
		<-firstAttempt.Done()
		go func() {
			status, completion, err := q.handle.Terminate(githubclient.QueueStopped)
			competitorDone <- competingResult{status, completion, err}
		}()
		until := time.Now().Add(time.Second)
		for c.Attempt() == firstAttempt && time.Now().Before(until) {
			time.Sleep(time.Millisecond)
		}
		close(competing)
	})
	s.mu.Unlock()
	close(release)
	if <-initial != githubclient.TerminationNotCommitted {
		t.Fatal("initial attempt committed")
	}
	select {
	case <-competing:
	case <-time.After(time.Second):
		t.Fatal("poison competitor not launched")
	}
	secondAttempt := c.Attempt()
	if secondAttempt == firstAttempt {
		t.Fatal("poison competitor did not own a new attempt")
	}
	select {
	case <-secondAttempt.Done():
		t.Fatal("poison cleanup completed before physical release")
	default:
	}
	status, _, err = q.handle.Terminate(githubclient.QueueStopped)
	if status != githubclient.TerminationPending || err != nil {
		t.Fatal("poison competitor not pending")
	}
	o.artifacts.mu.Unlock()
	artifactLocked = false
	got := <-competitorDone
	if (got.status != githubclient.TerminationComplete && got.status != githubclient.TerminationPending) || got.err != nil || got.completion != c {
		t.Fatalf("concurrent poison observer: %+v", got)
	}
	<-secondAttempt.Done()
	if status, err := secondAttempt.Result(); status != githubclient.TerminationComplete || err != nil {
		t.Fatalf("shared poison attempt failed: %v %v", status, err)
	}
	<-c.Done()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := o.Close(ctx); !errors.Is(err, errControlStoreUnavailable) || ctx.Err() != nil {
		t.Fatalf("runner failed to observe competing poison cleanup: %v", err)
	}
}
