package walkthrough

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func requireAdviceReason(t *testing.T, o *offlineAdmissionOwner, id string, target int64, want string) successorAdvice {
	t.Helper()
	type answer struct {
		a   successorAdvice
		err error
	}
	done := make(chan answer, 1)
	go func() {
		a, err := o.readSuccessorAdvice(intentCaller("operator:test"), id, target)
		done <- answer{a, err}
	}()
	select {
	case got := <-done:
		if got.err != nil || got.a.Reason != want {
			t.Fatalf("advice %s: %+v %v", want, got.a, got.err)
		}
		return got.a
	case <-time.After(2 * time.Second):
		t.Fatal("advice blocked on a retired physical owner")
	}
	return successorAdvice{}
}

func TestSuccessorAdviceRetainedProbeAndSourceAssociation(t *testing.T) {
	for _, phase := range []string{"metadata", "ref", "association"} {
		t.Run(phase, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var once sync.Once
			block := func() { once.Do(func() { close(entered); <-release }) }
			client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) {
				if phase == "metadata" {
					block()
				}
				return metadataRepo(), nil
			}, resolve: func(context.Context, string, string, string) (string, error) {
				if phase == "ref" {
					block()
				}
				return "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", nil
			}}
			o, _ := offlineAdmissionCustom(t, nil, nil, client)
			started := startIntent(t, o.runtime, 1)
			done := make(chan error, 1)
			if phase == "association" {
				if _, err := o.adapter.acquire(*started.probe); err != nil {
					t.Fatal(err)
				}
				s := o.runtime.owner.store
				s.mu.Lock()
				a := o.runtime.associations[started.probe.session.run]
				original := a.release
				a.release = func(request bool) { block(); original(request) }
				s.unlockControl()
				go func() { _, err := o.runtime.endProbe(*started.probe, probeCallerCancelled); done <- err }()
			} else {
				go func() { _, err := o.adapter.acquireAndAdmit(*started.probe); done <- err }()
			}
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("owned source not entered")
			}
			if phase != "association" {
				if _, err := o.runtime.endProbe(*started.probe, probeCallerCancelled); err != nil {
					t.Fatal(err)
				}
			}
			requireAdviceReason(t, o, started.probe.id, 43, "prior_draining")
			unblock()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("source owner did not return")
			}
			requireAdviceReason(t, o, started.probe.id, 43, "eligible")
		})
	}
}

func TestSuccessorAdviceFinalWorkerObservationStillOwnsQueue(t *testing.T) {
	_, source, draft, review := engineInvestigation(t)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	logger := slog.New(diagnosticHandler{Handler: slog.NewJSONHandler(io.Discard, nil), before: func(_ context.Context, r slog.Record) {
		if r.Message == "walkthrough_execution_observed" {
			close(entered)
			<-release
		}
	}})
	calls := 0
	o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	}, logger)
	q := workerAdmit(t, o, 1)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("final observation not reached")
	}
	got := requireAdviceReason(t, o, q.creator.id, q.identity.RepoID, "prior_draining")
	if got.Predecessor.DurableState != "ready" {
		t.Fatal("test did not hold terminal queue")
	}
	unblock()
	waitWorkerClean(t, q)
	requireAdviceReason(t, o, q.creator.id, q.identity.RepoID, "use_existing")
}

func TestSuccessorAdviceUnknownProviderRemainsFinancialBarrier(t *testing.T) {
	_, source, _, _ := engineInvestigation(t)
	o, f := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) { return nil, errors.New("PRIVATE_PROVIDER_OUTCOME") })
	q := workerAdmit(t, o, 1)
	e := waitWorkerClean(t, q)
	if len(e.Calls) != 1 || e.Calls[0].Disposition != "unknown" {
		t.Fatal("expected actual unknown outcome")
	}
	ledger := controlLedgerBytes(t, f.ledgerPath)
	requireAdviceReason(t, o, q.creator.id, 43, "accounting_unresolved")
	if string(ledger) != string(controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("advice mutated unknown accounting")
	}
}

func TestSuccessorAdviceCopiedForeignAndCancelledOwners(t *testing.T) {
	o, q, source, _ := adviceReadyFixture(t)
	copied := *o
	cancelled, cancel := context.WithCancel(intentCaller("operator:test"))
	cancel()
	cases := []struct {
		owner *offlineAdmissionOwner
		ctx   context.Context
		want  error
	}{
		{&copied, intentCaller("operator:test"), errProbeOwner},
		{o, intentCaller("foreign"), ErrJobUnavailable},
		{o, context.Background(), ErrJobUnavailable},
		{o, cancelled, context.Canceled},
	}
	before := source.calls.Load()
	// Foreign/cancelled requests must return without waiting for accounting.
	o.accountingMu.Lock()
	defer o.accountingMu.Unlock()
	for _, tc := range cases {
		done := make(chan error, 1)
		go func() { _, err := tc.owner.readSuccessorAdvice(tc.ctx, q.creator.id, 43); done <- err }()
		select {
		case err := <-done:
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
		case <-time.After(time.Second):
			t.Fatal("denied request entered accounting")
		}
	}
	if source.calls.Load() != before {
		t.Fatal("denied advice performed source I/O")
	}
}

func TestSuccessorAdviceRetainedPreparationFailureRefuses(t *testing.T) {
	o, f := offlineAdmissionFixture(t)
	repairFailedCleanupFixture(t, o)
	started := startIntent(t, o.runtime, 91)
	s := o.runtime.owner.store
	s.mu.Lock()
	s.testHook = func(at controlStorePhase, _ *os.File) error {
		if at == controlBeforeWrite {
			o.artifacts.mu.Lock()
			o.artifacts.failed = true
			o.artifacts.mu.Unlock()
			return errors.New("temporary fixture write failure")
		}
		return nil
	}
	s.unlockControl()
	if _, err := o.adapter.acquireAndAdmit(*started.probe); err == nil {
		t.Fatal("fixture should retain uncertain preparation")
	}
	s.mu.Lock()
	retained := len(o.runtime.preparationCleanup)
	sessions := len(o.runtime.sessions)
	s.unlockControl()
	if retained != 1 || sessions != 0 {
		t.Fatalf("missing post-return preparation owner: %d/%d", retained, sessions)
	}
	before := controlLedgerBytes(t, f.ledgerPath)
	if _, err := o.readSuccessorAdvice(intentCaller("operator:test"), started.probe.id, 43); err == nil {
		t.Fatal("uncertain preparation authorized advice")
	}
	if string(before) != string(controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("refusal changed ledger")
	}
}

func TestSuccessorAdviceFailedAndInterruptedExpiryPreservesOutcome(t *testing.T) {
	for _, state := range []string{"failed", "interrupted"} {
		t.Run(state, func(t *testing.T) {
			i := controlIntentFixture(7)
			i.Principal = "operator:test"
			i.State = state
			i.Reason = "interrupted"
			i.Terminal = i.Updated
			if state == "failed" {
				i.Reason = "source_unavailable"
			}
			o, _ := offlineAdmissionCustom(t, nil, func(s *controlSnapshot) { s.Intents = []controlIntent{i} }, nil)
			o.runtime.owner.store.mu.Lock()
			o.runtime.now = func() time.Time { return i.RetryUntil.Add(time.Second) }
			o.runtime.policy.now = o.runtime.now
			o.runtime.owner.store.unlockControl()
			got := requireAdviceReason(t, o, i.ID, 43, "eligible")
			if got.Predecessor.DurableState != state || got.Predecessor.DurableReason != i.Reason || got.Predecessor.Availability.State != "unavailable" || got.Predecessor.Availability.Reason != "receipt_expired" {
				t.Fatalf("expired advice erased outcome: %+v", got)
			}
			snapshot, err := o.runtime.owner.store.Snapshot()
			if err != nil || snapshot.Intents[0].State != state {
				t.Fatal("advice rewrote terminal history", err)
			}
		})
	}
}

func TestSuccessorAdviceInventoryMismatchPoisonsWithoutRepair(t *testing.T) {
	o, q, _, f := adviceReadyFixture(t)
	o.accountingMu.Lock()
	_, err := o.ledger.Reserve("temporary-unacknowledged-fixture", "call", 1)
	o.accountingMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	before := controlLedgerBytes(t, f.ledgerPath)
	if _, err := o.readSuccessorAdvice(intentCaller("operator:test"), q.creator.id, 43); !errors.Is(err, errControlAccountingUnreconciled) {
		t.Fatalf("mismatch did not refuse: %v", err)
	}
	s := o.runtime.owner.store
	s.mu.Lock()
	failed := s.failed
	s.unlockControl()
	if !failed || string(before) != string(controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("advice repaired or accepted unacknowledged inventory")
	}
}
