package walkthrough

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestControlAdmissionQueuesAttachesAndDurablyStops(t *testing.T) {
	o, f := offlineAdmissionFixture(t)
	ledger := controlLedgerBytes(t, f.ledgerPath)
	first := startIntent(t, o.runtime, 201)
	got, err := o.adapter.acquireAndAdmit(*first.probe)
	if err != nil || got.kind != githubclient.AdmissionQueued {
		t.Fatalf("queue: %+v %v", got, err)
	}
	second := startIntent(t, o.runtime, 202)
	attached, err := o.adapter.acquireAndAdmit(*second.probe)
	if err != nil || attached.kind != githubclient.AdmissionAttached {
		t.Fatalf("attach: %+v %v", attached, err)
	}
	s := o.runtime.owner.store
	s.mu.Lock()
	if len(s.snapshot.Executions) != 1 || o.runtime.policy.pending != 0 || len(o.runtime.queues) != 1 {
		t.Fatal("duplicate execution or pending leak")
	}
	for _, i := range s.snapshot.Intents {
		if i.State != "queued" || i.AdmissionAudit == nil || i.ExecutionID != s.snapshot.Executions[0].ID {
			t.Fatal("missing durable attachment/proof")
		}
	}
	s.unlockControl()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := o.Close(ctx); err != nil {
		t.Fatal(err)
	}
	raw := mustControlBytes(t, f.path)
	snapshot, err := decodeControlSnapshot(raw)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Executions[0].State != executionInterrupted {
		t.Fatal("stop drained before durable terminal commit")
	}
	for _, i := range snapshot.Intents {
		if i.State != "interrupted" {
			t.Fatal("stop missed attached receipt")
		}
	}
	if !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("admission spent ledger")
	}
}

func TestControlAdmissionWriteUncertaintyPoisonsAndDrains(t *testing.T) {
	for _, phase := range []controlStorePhase{controlBeforeWrite, controlBeforeFileSync, controlBeforeClose, controlBeforeRename, controlAfterRename, controlBeforeDirectorySync, controlBeforeReadback, controlBeforeReturn} {
		t.Run(string(phase), func(t *testing.T) {
			o, f := offlineAdmissionFixture(t)
			before := controlLedgerBytes(t, f.ledgerPath)
			h := startIntent(t, o.runtime, 211)
			s := o.runtime.owner.store
			s.mu.Lock()
			s.testHook = func(at controlStorePhase, _ *os.File) error {
				if at == phase {
					return errors.New("injected admission uncertainty")
				}
				return nil
			}
			s.unlockControl()
			if _, err := o.adapter.acquireAndAdmit(*h.probe); err == nil {
				t.Fatal("uncertain admission succeeded")
			}
			s.mu.Lock()
			failed, pending, queues := s.failed, o.runtime.policy.pending, len(o.runtime.queues)
			s.testHook = nil
			s.unlockControl()
			if !failed || pending != 0 || queues != 0 {
				t.Fatalf("uncertainty leaked authority: failed=%v pending=%d queues=%d", failed, pending, queues)
			}
			o.artifacts.mu.Lock()
			leases := len(o.artifacts.leases)
			o.artifacts.mu.Unlock()
			if leases != 0 {
				t.Fatal("uncertain admission leaked speculative lease")
			}
			if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("admission changed accounting")
			}
		})
	}
}
func TestControlQueueTerminalWriteUncertaintyReportsFailedShutdown(t *testing.T) {
	for _, phase := range []controlStorePhase{controlBeforeWrite, controlBeforeFileSync, controlBeforeClose, controlBeforeRename, controlAfterRename, controlBeforeDirectorySync, controlBeforeReadback, controlBeforeReturn} {
		t.Run(string(phase), func(t *testing.T) {
			o, f := offlineAdmissionFixture(t)
			before := controlLedgerBytes(t, f.ledgerPath)
			h := startIntent(t, o.runtime, 212)
			if _, err := o.adapter.acquireAndAdmit(*h.probe); err != nil {
				t.Fatal(err)
			}
			s := o.runtime.owner.store
			s.mu.Lock()
			s.testHook = func(at controlStorePhase, _ *os.File) error {
				if at == phase {
					return errors.New("injected terminal uncertainty")
				}
				return nil
			}
			s.unlockControl()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := o.Close(ctx); !errors.Is(err, errControlStoreUnavailable) {
				t.Fatalf("terminal uncertainty reported successful shutdown: %v", err)
			}
			s.mu.Lock()
			queues, pending, closed := len(o.runtime.queues), len(o.runtime.queueCleanup), s.closed
			s.unlockControl()
			if queues != 0 || pending != 0 || !closed {
				t.Fatal("uncertainty did not physically drain")
			}
			if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("terminalization changed ledger")
			}
		})
	}
}
func TestControlQueueNestedPoisonDeliversCompletion(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	h := startIntent(t, o.runtime, 213)
	got, err := o.adapter.acquireAndAdmit(*h.probe)
	if err != nil {
		t.Fatal(err)
	}
	r := o.runtime
	s := r.owner.store
	nested := make(chan *githubclient.QueueCompletion, 1)
	s.mu.Lock()
	q := r.queues[got.observation.intent.ExecutionID]
	s.testHook = func(at controlStorePhase, _ *os.File) error {
		if at == controlBeforeFileSync {
			s.afterUnlock = append(s.afterUnlock, func() {
				status, done, err := q.handle.Terminate(githubclient.QueueStopped)
				if status != githubclient.TerminationPending || err != nil {
					t.Errorf("nested termination: %v %v", status, err)
				}
				nested <- done
			})
			return errors.New("nested poison")
		}
		return nil
	}
	s.unlockControl()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = o.Close(ctx)
	if !errors.Is(err, errControlStoreUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("nested poison failed to drain: %v", err)
	}
	done := <-nested
	select {
	case <-done.Done():
	case <-time.After(time.Second):
		t.Fatal("pending observer never received completion")
	}
	if status, _ := done.Result(); status != githubclient.TerminationComplete {
		t.Fatal("completion not final")
	}
}

func TestControlQueueBlockedCleanupRetainsDrainAndPhysicalLease(t *testing.T) {
	o, f := offlineAdmissionFixture(t)
	h := startIntent(t, o.runtime, 220)
	got, err := o.adapter.acquireAndAdmit(*h.probe)
	if err != nil {
		t.Fatal(err)
	}
	r := o.runtime
	s := r.owner.store
	terminal := make(chan struct{})
	s.mu.Lock()
	q := r.queues[got.observation.intent.ExecutionID]
	s.testHook = func(at controlStorePhase, _ *os.File) error {
		if at == controlBeforeReturn && s.snapshot.Executions[0].State == executionInterrupted {
			s.afterUnlock = append(s.afterUnlock, func() { close(terminal) })
		}
		return nil
	}
	s.unlockControl()
	o.artifacts.mu.Lock()
	unlocked := false
	defer func() {
		if !unlocked {
			o.artifacts.mu.Unlock()
		}
	}()
	closed := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		closed <- o.Close(ctx)
	}()
	select {
	case <-terminal:
	case <-time.After(time.Second):
		t.Fatal("normal stop did not persist queued terminal state")
	}
	status, completion, err := q.handle.Terminate(githubclient.QueueStopped)
	if status != githubclient.TerminationPending || err != nil {
		t.Fatalf("copy did not share pending cleanup: %v %v", status, err)
	}
	select {
	case <-completion.Done():
		t.Fatal("completion preceded actual resource cleanup")
	default:
	}
	if err := s.Close(); !errors.Is(err, errControlRuntimeBusy) {
		t.Fatal("raw close bypassed pending cleanup")
	}
	if err := <-closed; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked cleanup did not hold drain: %v", err)
	}
	if _, err := generation.OpenLedger(f.ledgerPath, generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, time.Now); !errors.Is(err, generation.ErrLedgerLocked) {
		t.Fatal("drain timeout released ledger ownership")
	}
	o.artifacts.mu.Unlock()
	unlocked = true
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := o.Close(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-completion.Done():
	default:
		t.Fatal("resource cleanup did not deliver completion")
	}
}

func TestControlAdmissionCreatorPendingSurvivesEarlierAttachmentReturn(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	r := o.runtime
	s := r.owner.store
	first := startIntent(t, r, 221)
	committed, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	fired := false
	s.mu.Lock()
	s.testHook = func(at controlStorePhase, _ *os.File) error {
		if at == controlBeforeReturn && !fired && len(s.snapshot.Executions) == 1 {
			fired = true
			s.afterUnlock = append(s.afterUnlock, func() { close(committed); <-release })
		}
		return nil
	}
	s.unlockControl()
	done := make(chan error, 1)
	go func() { _, err := o.adapter.acquireAndAdmit(*first.probe); done <- err }()
	select {
	case <-committed:
	case <-time.After(time.Second):
		t.Fatal("creator admission did not acknowledge")
	}
	second := startIntent(t, r, 222)
	if got, err := o.adapter.acquireAndAdmit(*second.probe); err != nil || got.kind != githubclient.AdmissionAttached {
		t.Fatalf("attachment: %v", err)
	}
	s.mu.Lock()
	pending := r.policy.pending
	global, err := r.admissionOccupancyLocked("owner/unrelated")
	caller := r.activeCallerLocked("operator:test")
	physical := first.probe.session.physical
	starts := len(r.policy.starts)
	s.unlockControl()
	if err != nil || pending != 1 || global != 0 || caller != 1 || physical != probeInFlight || starts != 2 {
		t.Fatalf("incorrect handoff occupancy pending=%d global=%d caller=%d physical=%d starts=%d err=%v", pending, global, caller, physical, starts, err)
	}
	once.Do(func() { close(release) })
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	pending = r.policy.pending
	global, err = r.admissionOccupancyLocked("owner/unrelated")
	s.testHook = nil
	s.unlockControl()
	if err != nil || pending != 0 || global != 1 {
		t.Fatal("creator return failed to exchange one execution unit")
	}
}

func TestControlAdmissionAcknowledgementWinsLateCallerCancellation(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	r := o.runtime
	s := r.owner.store
	caller, cancel := context.WithCancel(intentCaller("operator:late-cancel"))
	defer cancel()
	h, err := r.BeginIntent(caller, "admission-late-cancellation", "owner", "repo")
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.testHook = func(at controlStorePhase, _ *os.File) error {
		if at == controlBeforeFileSync {
			cancel()
		}
		return nil
	}
	s.unlockControl()
	got, err := o.adapter.acquireAndAdmit(*h.probe)
	s.mu.Lock()
	s.testHook = nil
	i := observeIntent(*r.intentLocked(h.probe.id))
	s.unlockControl()
	if err != nil || got.kind != githubclient.AdmissionQueued || i.intent.State != "queued" || i.intent.Interest != "attached" {
		t.Fatalf("late cancellation erased acknowledged handoff: %+v %v", got, err)
	}
}

func TestControlAdmissionExpiryDuringCommitRegistersOnlyRetiringOwner(t *testing.T) {
	o, _ := offlineAdmissionCustom(t, func(c *offlineAdmissionConfig) { c.QueueTimeout = 100 * time.Millisecond }, nil, nil)
	r := o.runtime
	s := r.owner.store
	h := startIntent(t, r, 223)
	s.mu.Lock()
	delayed := false
	s.testHook = func(at controlStorePhase, _ *os.File) error {
		if at == controlBeforeFileSync && !delayed {
			delayed = true
			time.Sleep(150 * time.Millisecond)
		}
		return nil
	}
	s.unlockControl()
	got, err := o.adapter.acquireAndAdmit(*h.probe)
	if err != nil || got.kind != githubclient.AdmissionRetiring {
		t.Fatalf("expired commit exposed usable queue: %v %v", got.kind, err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		remaining := len(r.queues)
		i := observeIntent(*r.intentLocked(h.probe.id))
		s.testHook = nil
		s.unlockControl()
		if remaining == 0 {
			if i.intent.State != "expired" || i.intent.Reason != "queue_expired" {
				t.Fatal("expiry did not terminalize")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("expired queue did not drain")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestControlAdmissionAttachesAtArtifactAndExecutionTableCapacity(t *testing.T) {
	// Disk writes and race instrumentation can take longer than a probe on a
	// busy runner. Advance time only when the admission goroutines are waiting.
	synctest.Test(t, checkAdmissionAtCapacity)
}

func checkAdmissionAtCapacity(t *testing.T) {
	o, _ := offlineAdmissionCustom(t, nil, func(s *controlSnapshot) {
		e := controlExecutionFixture()
		e.State = executionInterrupted
		e.Reason = "interrupted"
		e.Eligible = false
		e.Terminal = e.Updated
		for n := 0; n < maxControlRecords-1; n++ {
			e.ID = fmt.Sprintf("%032x", n+100)
			for k := 0; k < 4; k++ {
				raw, _ := json.Marshal(e)
				e.GrowthCeiling = len(raw)
			}
			s.Executions = append(s.Executions, e)
		}
	}, nil)
	r := o.runtime
	// Close after the extra leases have been released and verify full drainage.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := o.Close(ctx); err != nil {
			t.Fatalf("capacity fixture close: %v", err)
		}
		if !r.lifecycle.physicalDrained.Load() {
			t.Fatal("capacity fixture did not physically drain")
		}
		select {
		case <-r.drained:
		default:
			t.Fatal("capacity fixture retained runtime work")
		}
	})
	first := startIntent(t, r, 224)
	if _, err := o.adapter.acquireAndAdmit(*first.probe); err != nil {
		t.Fatal(err)
	}
	var extra []artifactReservation
	defer func() {
		for _, lease := range extra {
			if err := o.artifacts.Release(lease); err != nil {
				t.Error(err)
			}
		}
	}()
	saturated := false
	for n := 0; n < 16; n++ {
		lease, err := o.artifacts.Reserve(artifactReservationRequest{ExecutionID: fmt.Sprintf("extra-%d", n), Generation: 1, ContentKey: strings.Repeat("e", 64), MaximumBytes: maxArtifactEncodedBytes, Deadline: time.Now().Add(time.Minute)})
		if errors.Is(err, errArtifactStoreCapacity) {
			saturated = true
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		extra = append(extra, lease)
	}
	if !saturated {
		t.Fatal("fixture did not exhaust new artifact capacity")
	}
	second := startIntent(t, r, 225)
	got, err := o.adapter.acquireAndAdmit(*second.probe)
	if err != nil || got.kind != githubclient.AdmissionAttached {
		t.Fatalf("saturated sharing required new resources: %v", err)
	}
	s := r.owner.store
	s.mu.Lock()
	count := len(s.snapshot.Executions)
	s.unlockControl()
	if count != maxControlRecords {
		t.Fatal("attachment changed execution table")
	}
}

func TestControlAdmissionRacingPreparationsReleaseLosingLease(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	r := o.runtime
	first, second := startIntent(t, r, 230), startIntent(t, r, 231)
	o.artifacts.mu.Lock()
	locked := true
	defer func() {
		if locked {
			o.artifacts.mu.Unlock()
		}
	}()
	type answer struct {
		result admitProbeResult
		err    error
	}
	done := make(chan answer, 2)
	for _, h := range []probeHandle{*first.probe, *second.probe} {
		go func(h probeHandle) { got, err := o.adapter.acquireAndAdmit(h); done <- answer{got, err} }(h)
		time.Sleep(10 * time.Millisecond)
	}
	deadline := time.Now().Add(time.Second)
	for o.adapter.gate.Stats().Leases < 4 {
		if time.Now().After(deadline) {
			t.Fatal("both probes did not prepare before reservation")
		}
		time.Sleep(time.Millisecond)
	}
	o.artifacts.mu.Unlock()
	locked = false
	queued, attached := 0, 0
	for n := 0; n < 2; n++ {
		got := <-done
		if got.err != nil {
			t.Fatal(got.err)
		}
		switch got.result.kind {
		case githubclient.AdmissionQueued:
			queued++
		case githubclient.AdmissionAttached:
			attached++
		}
	}
	o.artifacts.mu.Lock()
	leases := len(o.artifacts.leases)
	o.artifacts.mu.Unlock()
	if queued != 1 || attached != 1 || leases != 1 {
		t.Fatalf("race did not share/release loser: queued=%d attached=%d leases=%d", queued, attached, leases)
	}
}

func TestControlAdmissionFixedDeadlineIncludesBlockedReserve(t *testing.T) {
	o, _ := offlineAdmissionCustom(t, func(c *offlineAdmissionConfig) { c.QueueTimeout = 40 * time.Millisecond }, nil, nil)
	r := o.runtime
	h := startIntent(t, r, 232)
	o.artifacts.mu.Lock()
	locked := true
	defer func() {
		if locked {
			o.artifacts.mu.Unlock()
		}
	}()
	done := make(chan error, 1)
	go func() { _, err := o.adapter.acquireAndAdmit(*h.probe); done <- err }()
	deadline := time.Now().Add(time.Second)
	for o.adapter.gate.Stats().Leases < 2 {
		if time.Now().After(deadline) {
			t.Fatal("probe did not enter preparation")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)
	o.artifacts.mu.Unlock()
	locked = false
	if err := <-done; err == nil {
		t.Fatal("reservation wait renewed fixed queue deadline")
	}
	s := r.owner.store
	s.mu.Lock()
	executions, pending := len(s.snapshot.Executions), r.policy.pending
	s.unlockControl()
	if executions != 0 || pending != 0 {
		t.Fatal("expired preparation acquired durable authority")
	}
}

func TestControlAdmissionRejectsUnsupportedCommitWithoutRevokingSibling(t *testing.T) {
	var extended atomic.Bool
	client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) { return metadataRepo(), nil }, resolve: func(context.Context, string, string, string) (string, error) {
		if extended.Load() {
			return strings.Repeat("b", 64), nil
		}
		return strings.Repeat("a", 40), nil
	}}
	o, _ := offlineAdmissionCustom(t, nil, nil, client)
	r := o.runtime
	first := startIntent(t, r, 233)
	got, err := o.adapter.acquireAndAdmit(*first.probe)
	if err != nil {
		t.Fatal(err)
	}
	extended.Store(true)
	second := startIntent(t, r, 234)
	if _, err := o.adapter.acquireAndAdmit(*second.probe); !errors.Is(err, errJobIdentity) {
		t.Fatalf("unsupported commit accepted: %v", err)
	}
	s := r.owner.store
	s.mu.Lock()
	i := observeIntent(*r.intentLocked(second.probe.id))
	q := r.queues[got.observation.intent.ExecutionID]
	eligible := q != nil && q.eligible
	s.unlockControl()
	if !eligible || i.intent.State != "failed" || i.intent.Identity != nil {
		t.Fatal("unsupported target revoked a verified sibling or invented identity")
	}
}

func TestControlAdmissionInvalidCopiesCannotBorrowAuthority(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	r := o.runtime
	h := startIntent(t, r, 235)
	s := r.owner.store
	before, _ := s.Snapshot()
	copyAdapter := *o.adapter
	if _, err := copyAdapter.acquireAndAdmit(*h.probe); err == nil {
		t.Fatal("copied adapter began admission")
	}
	after, _ := s.Snapshot()
	if !reflect.DeepEqual(before, after) || h.probe.session.physical != probeUnstarted {
		t.Fatal("invalid adapter mutated original handle")
	}
	got, err := o.adapter.acquireAndAdmit(*h.probe)
	if err != nil {
		t.Fatal(err)
	}
	seed := h.probe.session.run.seed
	copySeed := *seed
	if _, err := o.adapter.admitSeed(&copySeed); err == nil {
		t.Fatal("copied seed resumed returned run")
	}
	s.mu.Lock()
	q := r.queues[got.observation.intent.ExecutionID]
	s.unlockControl()
	copyQueue := *q
	guard := copyQueue.LockQueue(o.adapter.gate)
	_, err = guard.ValidateQueue(githubclient.QueueIdentity{ExecutionID: q.id, Generation: q.generation, Identity: githubclient.VisibilityIdentity{RepoID: q.identity.RepoID, Owner: q.identity.Owner, Name: q.identity.Name}})
	cleanup := guard.Unlock()
	if cleanup != nil {
		cleanup()
	}
	if err == nil {
		t.Fatal("copied runtime queue owner accepted")
	}
	s.mu.Lock()
	healthy := !s.failed && r.queues[q.id] == q && q.eligible
	s.unlockControl()
	if !healthy {
		t.Fatal("invalid owner poisoned legitimate queue")
	}
}

func TestControlAdmissionAccountingDriftStopsWithoutSpending(t *testing.T) {
	o, f := offlineAdmissionFixture(t)
	h := startIntent(t, o.runtime, 236)
	// Deliberately violate the private owner's exclusivity in this test only.
	// Inventory detects existing drift; it is not a lock against arbitrary writers.
	if _, err := o.ledger.Reserve("external-misuse", "responses-v1-1", 1); err != nil {
		t.Fatal(err)
	}
	before := controlLedgerBytes(t, f.ledgerPath)
	if _, err := o.adapter.acquireAndAdmit(*h.probe); !errors.Is(err, errControlAccountingUnreconciled) {
		t.Fatalf("drift did not block: %v", err)
	}
	s := o.runtime.owner.store
	s.mu.Lock()
	failed, executions := s.failed, len(s.snapshot.Executions)
	s.unlockControl()
	if !failed || executions != 0 || !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("drift admitted or mutated accounting")
	}
}

func TestControlAdmissionReadyReuseRefusesWithoutNewCapacity(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	r := o.runtime
	s := r.owner.store
	e := controlReadyExecutionFixture()
	e.Identity = Identity{RepoID: 12, Owner: "owner", Name: "repo", Commit: strings.Repeat("a", 40)}
	e.Descriptor = o.descriptor
	e.Descriptor.Identity = e.Identity
	e.ContentKey, _ = contentIdentityKey(e.Descriptor)
	s.mu.Lock()
	candidate := cloneControlSnapshot(s.snapshot)
	candidate.Executions = append(candidate.Executions, e)
	err := s.commitRuntimeSnapshotLocked(s.snapshot.Revision, candidate)
	s.unlockControl()
	if err != nil {
		t.Fatal(err)
	}
	h := startIntent(t, r, 237)
	o.artifacts.mu.Lock()
	locked := true
	defer func() {
		if locked {
			o.artifacts.mu.Unlock()
		}
	}()
	done := make(chan error, 1)
	go func() { _, err := o.adapter.acquireAndAdmit(*h.probe); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrSourceUnavailable) {
			t.Fatalf("ready reuse: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ready refusal acquired artifact lock")
	}
	o.artifacts.mu.Unlock()
	locked = false
	after, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Executions) != 1 || !reflect.DeepEqual(after.Executions[0], e) {
		t.Fatal("ready refusal changed history or created competitor")
	}
}

func TestControlAdmissionSourceBarrierCannotBeBypassedByAlias(t *testing.T) {
	o, f := offlineAdmissionFixture(t)
	r := o.runtime
	s := r.owner.store
	before := controlLedgerBytes(t, f.ledgerPath)
	s.mu.Lock()
	s.accountingBarriers.sources = map[stableSourceIdentity][]string{{RepoID: 12, Commit: strings.Repeat("a", 40)}: {"opaque-review-required"}}
	s.unlockControl()
	for n, alias := range []string{"alias-a", "alias-b"} {
		h := metadataIntent(t, r, 250+n, alias)
		if _, err := o.adapter.acquireAndAdmit(h); !errors.Is(err, errControlAccountingUnreconciled) {
			t.Fatalf("alias bypassed stable accounting barrier: %v", err)
		}
	}
	s.mu.Lock()
	executions := len(s.snapshot.Executions)
	s.unlockControl()
	if executions != 0 || !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("accounting barrier changed financial bytes or admitted")
	}
}
