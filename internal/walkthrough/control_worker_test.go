package walkthrough

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestWorkerExecutionReachesReady(t *testing.T) {
	_, source, draft, review := engineInvestigation(t)
	calls := 0
	owner, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	})
	started := startIntent(t, owner.runtime, 1)
	admitted, err := owner.adapter.acquireAndAdmit(*started.probe)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		snapshot, err := owner.runtime.owner.store.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		var receipt controlIntent
		for _, i := range snapshot.Intents {
			if i.ID == admitted.observation.intent.ID {
				receipt = i
			}
		}
		if receipt.State == "ready" {
			if calls != 2 {
				t.Fatalf("calls=%d", calls)
			}
			if receipt.ArtifactID == "" {
				t.Fatal("no durable artifact")
			}
			break
		}
		if !activeExecutionState(executionState(receipt.State)) {
			t.Fatalf("terminal instead of ready calls=%d: %+v", calls, snapshot.Executions)
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker stuck: %+v", snapshot.Executions)
		}
		time.Sleep(time.Millisecond)
	}
}

func workerFixture(t *testing.T, source PublicGitHub, configure func(*offlineAdmissionConfig), transport engineRoundTrip, loggers ...*slog.Logger) (*offlineAdmissionOwner, controlOwnersFixture) {
	t.Helper()
	f := reconciledOpenFixture(t)
	if err := f.ledger.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.artifacts.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := offlineAdmissionConfig{LedgerPath: f.ledgerPath, ArtifactPath: f.artifactPath, ControlPath: f.path, LedgerLimits: generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, Engine: engineConfig(), Acquisition: analysis.DefaultLimits(), Admission: DefaultAdmissionLimits(), Visibility: githubclient.DefaultVisibilityLimits(), MaxJobs: 8, QueueTimeout: 30 * time.Second, SourcePolicySHA256: strings.Repeat("a", 64), OperatorRevision: "offline-v1"}
	cfg.Admission.GlobalStarts = 100
	cfg.Admission.CallerStarts = 60
	cfg.Admission.ActivePerCaller = 8
	if configure != nil {
		configure(&cfg)
	}
	var logger *slog.Logger
	if len(loggers) > 0 {
		logger = loggers[0]
	}
	o, err := openOfflineWorkerOwner(context.Background(), offlineWorkerConfig{Admission: cfg, Workers: 1, Logger: logger}, source, WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := o.Close(ctx); err != nil && !errors.Is(err, errControlStoreUnavailable) {
			t.Error(err)
		}
	})
	return o, f
}
func workerAdmit(t *testing.T, o *offlineAdmissionOwner, n int) *queuedExecution {
	t.Helper()
	started := startIntent(t, o.runtime, n)
	admitted, err := o.adapter.acquireAndAdmit(*started.probe)
	if err != nil {
		t.Fatal(err)
	}
	s := o.runtime.owner.store
	s.mu.Lock()
	defer s.unlockControl()
	q := o.runtime.queues[admitted.observation.intent.ExecutionID]
	if q == nil {
		t.Fatal("missing queue owner")
	}
	return q
}
func waitWorkerClean(t *testing.T, q *queuedExecution) controlExecution {
	t.Helper()
	s := q.runtime.owner.store
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		cleaned := q.cleaned
		copy := cloneControlSnapshot(s.snapshot)
		err := q.workerErr
		s.unlockControl()
		if cleaned {
			e := executionIn(&copy, q.id)
			if e == nil {
				t.Fatal("lost execution")
			}
			return *e
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker did not drain: %v, %+v", err, copy.Executions)
		}
		time.Sleep(time.Millisecond)
	}
}
func TestWorkerDirectCancellationWaitsForActualReturnAndSettlesLateUsage(t *testing.T) {
	_, source, draft, _ := engineInvestigation(t)
	entered, release := make(chan struct{}), make(chan struct{})
	o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		close(entered)
		<-release
		return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
	})
	q := workerAdmit(t, o, 1)
	<-entered
	status, completion, err := q.handle.Terminate(githubclient.QueueCancelled)
	if err != nil || status != githubclient.TerminationPending {
		t.Fatalf("premature termination %v %v", status, err)
	}
	select {
	case <-completion.Done():
		t.Fatal("drained live provider")
	default:
	}
	o.artifacts.mu.Lock()
	leases := len(o.artifacts.leases)
	o.artifacts.mu.Unlock()
	if leases != 1 {
		t.Fatalf("lost reservation: %d", leases)
	}
	close(release)
	e := waitWorkerClean(t, q)
	if e.State != executionCancelled || len(e.Calls) != 1 || e.Calls[0].Disposition != "settled" {
		t.Fatalf("lost late settlement/terminal intent: %+v", e)
	}
	select {
	case <-completion.Done():
	default:
		t.Fatal("final completion never closed")
	}
}
func TestWorkerUnknownProviderOutcomeRetainsCharge(t *testing.T) {
	_, source, _, _ := engineInvestigation(t)
	o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) { return nil, errors.New("offline unknown response") })
	q := workerAdmit(t, o, 1)
	e := waitWorkerClean(t, q)
	if len(e.Calls) != 1 || e.Calls[0].Disposition != "unknown" {
		t.Fatalf("unknown was refunded: %+v", e.Calls)
	}
	inv, err := o.ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	row, exists, err := inv.Find(q.id, e.Calls[0].ID)
	if err != nil || !exists || row.Settled {
		t.Fatalf("unknown charge lost: %+v %v", row, err)
	}
}
func TestWorkerPublicationLateDurableOrphanNeverReady(t *testing.T) {
	_, source, draft, review := engineInvestigation(t)
	calls := 0
	var logs diagnosticLog
	o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	}, slog.New(slog.NewJSONHandler(&logs, nil)))
	o.artifacts.testHook = func(at artifactStorePhase, _ *os.File) error {
		if at == artifactBeforeDirectorySync {
			o.artifacts.now = func() time.Time { return time.Now().Add(time.Minute) }
		}
		return nil
	}
	q := workerAdmit(t, o, 1)
	e := waitWorkerClean(t, q)
	if e.State == executionReady || e.ArtifactID != "" || e.Publication != nil {
		t.Fatalf("late orphan published: %+v", e)
	}
	checkDiagnosticOutcome(t, logs.text(), q.id, "failed", "other_failure", true)
	files, err := o.artifacts.Inventory()
	if err != nil || len(files) != 1 {
		t.Fatalf("orphan lost: %v %d", err, len(files))
	}
}
func TestWorkerPerCallCapOneUsesRealAccounting(t *testing.T) {
	_, source, _, _ := engineInvestigation(t)
	calls := 0
	o, _ := workerFixture(t, source, func(c *offlineAdmissionConfig) { c.Engine.MaxOutputTokens = 2 }, func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"status":"completed","model":"explicit-test-model","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2},"output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"not a draft"}]}]}`))}, nil
	})
	q := workerAdmit(t, o, 1)
	e := waitWorkerClean(t, q)
	if calls != 1 || len(e.Calls) != 1 || e.Calls[0].MaxOutputTokens != 1 || e.Calls[0].Disposition != "settled" || e.State == executionReady {
		t.Fatalf("unsupported cap1 consumer: calls=%d %+v", calls, e)
	}
}

func TestWorkerRevisionPairPlansBothCallsBeforeEitherDispatch(t *testing.T) {
	_, source, draft, review := engineInvestigation(t)
	calls := 0
	pairObserved := false
	reviewing := true
	var o *offlineAdmissionOwner
	o, _ = workerFixture(t, source, func(c *offlineAdmissionConfig) { c.Engine = revisionConfig() }, func(*http.Request) (*http.Response, error) {
		calls++
		snapshot, err := o.runtime.owner.store.Snapshot()
		if err != nil {
			return nil, err
		}
		var e controlExecution
		for _, row := range snapshot.Executions {
			if activeExecutionState(row.State) {
				e = row
			}
		}
		if calls == 2 || calls == 4 {
			reviewing = reviewing && e.State == executionReviewing
		}
		switch calls {
		case 1:
			return engineHTTP(t, engineCall(t, "submit_story", draft, "initial")), nil
		case 2:
			return engineHTTP(t, engineMessage(t, revisionRejected(review))), nil
		case 3:
			pairObserved = len(e.Calls) == 4 && e.Calls[2].Disposition == "dispatching" && e.Calls[2].PreparedSHA256 != "" && e.Calls[3].Disposition == "reserved" && e.Calls[3].PreparedSHA256 == ""
			return engineHTTP(t, engineCall(t, "submit_story", draft, "rewrite")), nil
		default:
			return engineHTTP(t, engineMessage(t, review)), nil
		}
	})
	e := waitWorkerClean(t, workerAdmit(t, o, 1))
	if e.State != executionReady || calls != 4 || !pairObserved || !reviewing {
		t.Fatalf("pair consumer: calls=%d pair=%v reviewing=%v %+v", calls, pairObserved, reviewing, e)
	}
	for _, call := range e.Calls {
		if call.Disposition != "settled" || call.PreparedSHA256 == "" {
			t.Fatalf("incomplete accounted call: %+v", call)
		}
	}
}
func TestWorkerLedgerBudgetRefusalProvesAbsenceBeforeTerminal(t *testing.T) {
	_, source, _, _ := engineInvestigation(t)
	calls := 0
	var logs diagnosticLog
	o, _ := workerFixture(t, source, func(c *offlineAdmissionConfig) {
		c.Engine.InputMicrosPerMillion = 1000000
		c.Engine.OutputMicrosPerMillion = 2000000
	}, func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("must not dispatch") }, slog.New(slog.NewJSONHandler(&logs, nil)))
	q := workerAdmit(t, o, 1)
	e := waitWorkerClean(t, q)
	if calls != 0 || e.State != executionFailed || e.Reason != "budget_exhausted" || len(e.Calls) != 1 || e.Calls[0].Disposition != "not_reserved" {
		t.Fatalf("budget refusal: calls=%d %+v", calls, e)
	}
	inv, err := o.ledger.Inventory()
	if err != nil || len(inv.Entries()) != 0 {
		t.Fatalf("refusal reserved: %v %+v", err, inv.Entries())
	}
	records := checkDiagnosticOutcome(t, logs.text(), q.id, "failed", "budget_exhausted", true)
	final := records[len(records)-1]
	for _, key := range []string{"provider_http_attempts", "provider_http_ms", "provider_request_body_bytes", "provider_body_bytes_read"} {
		if final[key] != float64(0) {
			t.Fatalf("budget refusal invented provider activity: %+v", final)
		}
	}
}

func TestWorkerReadyReopensAndReusesWithoutPaidReplay(t *testing.T) {
	_, source, draft, review := engineInvestigation(t)
	calls := 0
	o, f := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	})
	q := workerAdmit(t, o, 1)
	e := waitWorkerClean(t, q)
	if e.State != executionReady {
		t.Fatalf("not ready: %+v", e)
	}
	raw := mustControlBytes(t, filepath.Join(f.artifactPath, e.ArtifactID+".json"))
	financial := controlLedgerBytes(t, f.ledgerPath)
	cfg := offlineAdmissionConfig{LedgerPath: f.ledgerPath, ArtifactPath: f.artifactPath, ControlPath: f.path, LedgerLimits: generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, Engine: o.workers.engine.cfg, Acquisition: o.adapter.limits, Admission: o.runtime.policy.limits, Visibility: githubclient.DefaultVisibilityLimits(), MaxJobs: 8, QueueTimeout: 30 * time.Second, SourcePolicySHA256: strings.Repeat("a", 64), OperatorRevision: "offline-v1"}
	if err := o.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	reopened, err := openOfflineAdmissionOwner(context.Background(), cfg, source)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(context.Background())
	first := startIntent(t, reopened.runtime, 1200)
	result, err := reopened.adapter.acquireAndAdmit(*first.probe)
	if err != nil || result.observation.intent.State != "ready" {
		t.Fatalf("restored ready reuse: %+v %v", result, err)
	}
	if result.observation.intent.ArtifactID != e.ArtifactID || calls != 2 || !bytes.Equal(raw, mustControlBytes(t, filepath.Join(f.artifactPath, e.ArtifactID+".json"))) || !bytes.Equal(financial, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("reopen replayed or changed immutable artifact/accounting")
	}
}

func TestWorkerAcceptedPartialArtifactIsNotReusable(t *testing.T) {
	_, source, draft, review := engineInvestigation(t)
	source.entries = append(source.entries, githubclient.TreeEntry{Path: "package.json", Type: "blob", Mode: "100644"})
	for n := range draft.Statements {
		for k := range draft.Statements[n].Sources {
			if draft.Statements[n].Sources[k].FileID == "source-2" {
				draft.Statements[n].Sources[k].FileID = "source-3"
			}
		}
	}
	calls := 0
	o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	})
	q := workerAdmit(t, o, 1)
	e := waitWorkerClean(t, q)
	if e.State != executionReady || e.Reusable || q.worker.investigation.Outcome().Cacheable() {
		t.Fatalf("partial work became reusable: %+v outcome=%v", e, q.worker.investigation.Outcome())
	}
	next := startIntent(t, o.runtime, 1222)
	if _, err := o.adapter.acquireAndAdmit(*next.probe); err == nil {
		t.Fatal("partial artifact reused")
	}
	if calls != 2 {
		t.Fatal("partial reuse refusal dispatched")
	}
}
