package walkthrough

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestWorkerAccountingAcknowledgementFaultNeverDispatches(t *testing.T) {
	for _, phase := range []controlStorePhase{controlBeforeWrite, controlBeforeFileSync, controlBeforeClose, controlBeforeRename, controlAfterRename, controlBeforeDirectorySync, controlBeforeReadback, controlBeforeReturn} {
		t.Run(string(phase), func(t *testing.T) {
			_, source, _, _ := engineInvestigation(t)
			var sends atomic.Int32
			var logs diagnosticLog
			o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) { sends.Add(1); return nil, errors.New("must not send") }, slog.New(slog.NewJSONHandler(&logs, nil)))
			s := o.runtime.owner.store
			fired := false
			s.mu.Lock()
			s.testHook = func(at controlStorePhase, _ *os.File) error {
				if at == phase && !fired {
					for _, q := range o.runtime.queues {
						if q.worker != nil && q.worker.calls != nil && q.worker.calls.disposition == "reserved" {
							fired = true
							return errors.New("checkpoint fault")
						}
					}
				}
				return nil
			}
			s.unlockControl()
			q := workerAdmit(t, o, 1)
			waitWorkerClean(t, q)
			records := accountingRecords(t, logs.text())
			if len(records) != 1 || records[0]["msg"] != "walkthrough_accounting_unavailable" || records[0]["reason"] != "acknowledgement_failed" || len(q.worker.calls.pendingObservations) != 0 {
				t.Fatalf("failed acknowledgement reported amounts: %+v", records)
			}
			if !fired || sends.Load() != 0 {
				t.Fatalf("fault=%v sends=%d", fired, sends.Load())
			}
			inventory, err := o.ledger.Inventory()
			if err != nil {
				t.Fatal(err)
			}
			rows := inventory.Entries()
			if len(rows) != 1 || rows[0].Settled {
				t.Fatalf("unacknowledged reservation refunded: %+v", rows)
			}
			s.mu.Lock()
			failed := s.failed
			s.testHook = nil
			s.unlockControl()
			if !failed {
				t.Fatal("uncertainty did not poison")
			}
		})
	}
}
func TestWorkerUncertainArtifactRetainsPinAndDrain(t *testing.T) {
	_, source, draft, review := engineInvestigation(t)
	calls := 0
	o, f := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	})
	repairFailedCleanupFixture(t, o)
	// Test teardown only: remove injected uncertain bytes and repair private lease
	// bookkeeping after all retained-ownership assertions, before the old fixture.
	t.Cleanup(func() {
		o.artifacts.mu.Lock()
		defer o.artifacts.mu.Unlock()
		o.artifacts.testHook = nil
		for _, lease := range o.artifacts.leases {
			_ = os.Remove(filepath.Join(f.artifactPath, lease.artifactID+".pending"))
			lease.created = nil
		}
	})
	o.artifacts.testHook = func(at artifactStorePhase, _ *os.File) error {
		if at == artifactAfterCreate {
			return errors.New("uncertain artifact write")
		}
		return nil
	}
	q := workerAdmit(t, o, 1)
	deadline := time.Now().Add(3 * time.Second)
	for {
		s := o.runtime.owner.store
		s.mu.Lock()
		returned := q.worker != nil && q.worker.returned
		failed := q.releaseErr != nil
		s.unlockControl()
		if returned && failed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("artifact failure did not retire")
		}
		time.Sleep(time.Millisecond)
	}
	status, c, err := q.handle.Terminate(githubclient.QueueStopped)
	if status == githubclient.TerminationComplete || err == nil {
		t.Fatalf("false artifact release: %v %v", status, err)
	}
	select {
	case <-c.Done():
		t.Fatal("uncertain artifact drained")
	default:
	}
	assertCleanupShutdownRetained(t, o, 1, 0)
	if o.adapter.gate.Stats().Leases < 1 {
		t.Fatal("uncertain artifact lost pin")
	}
}
func TestWorkerShutdownPersistsInterruptedAfterLatePhysicalReturn(t *testing.T) {
	_, source, draft, _ := engineInvestigation(t)
	entered, release := make(chan struct{}), make(chan struct{})
	o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		close(entered)
		<-release
		return engineHTTP(t, engineCall(t, "submit_story", draft, "late")), nil
	})
	q := workerAdmit(t, o, 1)
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := o.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown drained physical call: %v", err)
	}
	close(release)
	e := waitWorkerClean(t, q)
	if e.State != executionInterrupted || len(e.Calls) != 1 || e.Calls[0].Disposition != "settled" {
		t.Fatalf("shutdown outcome %+v", e)
	}
	if err := o.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func TestWorkerFailureCooldownUsesOriginalTerminalTime(t *testing.T) {
	_, source, _, _ := engineInvestigation(t)
	o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		return engineHTTP(t, engineMessage(t, map[string]bool{"invalid": true})), nil
	})
	q := workerAdmit(t, o, 1)
	e := waitWorkerClean(t, q)
	s := o.runtime.owner.store
	s.mu.Lock()
	defer s.unlockControl()
	expected := e.Terminal.Add(o.runtime.policy.limits.FailureCooldown)
	for _, i := range s.snapshot.Intents {
		if i.ExecutionID == q.id && !i.CooldownUntil.Equal(expected) {
			t.Fatalf("cooldown retimestamped: %+v", i)
		}
	}
	target := o.runtime.policy.targets[canonicalAdmissionTarget(q.identity.RepoID)]
	if target == nil || !target.coolUntil.Equal(expected) {
		t.Fatal("physical cleanup lost original cooldown")
	}
}

func TestWorkerPoisonedControlDoesNotSettleLateUsage(t *testing.T) {
	_, source, draft, _ := engineInvestigation(t)
	entered, release := make(chan struct{}), make(chan struct{})
	o, f := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		close(entered)
		<-release
		return engineHTTP(t, engineCall(t, "submit_story", draft, "late")), nil
	})
	q := workerAdmit(t, o, 1)
	<-entered
	before := controlLedgerBytes(t, f.ledgerPath)
	s := o.runtime.owner.store
	s.mu.Lock()
	s.poisonLocked()
	s.unlockControl()
	close(release)
	waitWorkerClean(t, q)
	if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("poisoned owner mutated ledger on late response")
	}
}

type workerRevokedReadSource struct {
	*investigationFake
	private          atomic.Bool
	entered, release chan struct{}
	once             sync.Once
}

func (g *workerRevokedReadSource) GetRepo(context.Context, string, string) (githubclient.Repo, error) {
	repo := g.repo
	repo.Public = !g.private.Load()
	return repo, nil
}
func (g *workerRevokedReadSource) GetFileContents(ctx context.Context, o, n, ref string, p []string, l githubclient.ContentLimits) (githubclient.FetchedContents, error) {
	g.once.Do(func() { close(g.entered); <-g.release })
	return g.investigationFake.GetFileContents(ctx, o, n, ref, p, l)
}
func TestWorkerRevocationKeepsLateSourceEvidenceWithoutResurrection(t *testing.T) {
	_, base, _, _ := engineInvestigation(t)
	source := &workerRevokedReadSource{investigationFake: base, entered: make(chan struct{}), release: make(chan struct{})}
	var paid atomic.Int32
	o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		paid.Add(1)
		return nil, errors.New("unexpected dispatch")
	})
	q := workerAdmit(t, o, 1)
	<-source.entered
	source.private.Store(true)
	if permit, err := o.adapter.gate.Acquire(context.Background(), q.worker.identity()); err == nil {
		permit.Close()
		t.Fatal("private observation accepted")
	}
	before, err := o.runtime.owner.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	old := *executionIn(&before, q.id)
	if old.State != executionUnavailable {
		t.Fatal("revocation not durable before physical return")
	}
	close(source.release)
	e := waitWorkerClean(t, q)
	if paid.Load() != 0 || e.State != old.State || e.Generation != old.Generation || !e.Terminal.Equal(old.Terminal) || len(e.Attempts) != 1 || e.Attempts[0].Outcome != "unavailable" {
		t.Fatalf("late source result resurrected/lost evidence: %+v", e)
	}
}
