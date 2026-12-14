package walkthrough

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type diagnosticLog struct {
	sync.Mutex
	bytes.Buffer
}

func (b *diagnosticLog) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.Write(p)
}
func (b *diagnosticLog) text() string { b.Lock(); defer b.Unlock(); return b.Buffer.String() }

type diagnosticHandler struct {
	slog.Handler
	before  func(context.Context, slog.Record)
	failure error
}

func (h diagnosticHandler) Handle(ctx context.Context, r slog.Record) error {
	h.before(ctx, r)
	err := h.Handler.Handle(ctx, r)
	if h.failure != nil {
		return h.failure
	}
	return err
}
func (h diagnosticHandler) WithAttrs(a []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(a)
	return h
}
func (h diagnosticHandler) WithGroup(g string) slog.Handler {
	h.Handler = h.Handler.WithGroup(g)
	return h
}
func diagnosticStage(r slog.Record) string {
	var stage string
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "stage" {
			stage = a.Value.String()
		}
		return true
	})
	return stage
}

func checkDiagnosticOutcome(t *testing.T, text, id, state, reason string, started bool) []map[string]any {
	t.Helper()
	all := diagnosticRecords(t, text)
	accountingRecords(t, text)
	var records []map[string]any
	for _, r := range all {
		if receiptDiagnosticRecord(t, r) {
			continue
		}
		if r["execution_id"] == id {
			records = append(records, r)
		}
	}
	if len(records) < 2 || records[0]["msg"] != "walkthrough_queued" {
		t.Fatalf("no admitted lifecycle: %+v", records)
	}
	last := records[len(records)-1]
	if last["msg"] != "walkthrough_execution_observed" || last["control_state"] != state || last["reason"] != reason || last["worker_started"] != started {
		t.Fatalf("terminal event %+v", last)
	}
	for _, key := range []string{"provider_error_http_status", "provider_http_attempts", "provider_http_ms", "provider_request_body_bytes", "provider_body_bytes_read"} {
		value, ok := last[key].(float64)
		if !ok || value < 0 || !started && value != 0 {
			t.Fatalf("invalid provider aggregate %s: %+v", key, last)
		}
	}
	startedCount := 0
	for _, r := range records {
		allowed := "|time|level|msg|execution_id|"
		switch r["msg"] {
		case "walkthrough_queued":
		case "walkthrough_worker_started":
			allowed += "queue_wait_ms|"
			startedCount++
			if r["queue_wait_ms"].(float64) < 0 {
				t.Fatal("negative queue wait")
			}
		case "walkthrough_stage_completed":
			allowed += "stage|interval|duration_ms|"
			if r["duration_ms"].(float64) < 0 {
				t.Fatal("negative duration")
			}
		case "walkthrough_accounting_observed", "walkthrough_accounting_unavailable":
			continue
		case "walkthrough_execution_observed":
			allowed += "control_state|reason|worker_started|provider_error_http_status|provider_http_attempts|provider_http_ms|provider_request_body_bytes|provider_body_bytes_read|"
		default:
			t.Fatalf("unknown event %+v", r)
		}
		for key := range r {
			if !strings.Contains(allowed, "|"+key+"|") {
				t.Fatalf("unexpected field %s", key)
			}
		}
	}
	if (startedCount == 1) != started || startedCount > 1 {
		t.Fatal("incorrect worker claims")
	}
	return records
}

func TestWorkerDiagnosticsActualOutcomesStagesAndPrivacy(t *testing.T) {
	raw := captureEngineLogs(t)
	for _, scenario := range []string{"ready", "revision", "rejected", "provider", "malformed", "tools", "disabled", "sink-error"} {
		t.Run(scenario, func(t *testing.T) {
			_, source, draft, review := engineInvestigation(t)
			var logs diagnosticLog
			logger := slog.New(diagnosticHandler{Handler: slog.NewJSONHandler(&logs, nil), before: func(ctx context.Context, _ slog.Record) {
				if ctx != context.Background() {
					t.Error("handler received domain context")
				}
			}})
			if scenario == "disabled" {
				logger = nil
			}
			if scenario == "sink-error" {
				logger = slog.New(diagnosticHandler{Handler: slog.NewJSONHandler(&logs, nil), before: func(context.Context, slog.Record) {}, failure: errors.New("PRIVATE_SINK_ERROR")})
			}
			var calls atomic.Int32
			var offered, received atomic.Int64
			o, _ := workerFixture(t, source, func(c *offlineAdmissionConfig) {
				if scenario == "revision" {
					c.Engine = revisionConfig()
				}
				if scenario == "tools" {
					c.Engine.MaxCalls = 8
				}
			}, func(req *http.Request) (response *http.Response, err error) {
				offered.Add(req.ContentLength)
				defer func() {
					if response != nil {
						raw, readErr := io.ReadAll(response.Body)
						if readErr != nil {
							t.Error(readErr)
						}
						response.Body = io.NopCloser(bytes.NewReader(raw))
						received.Add(int64(len(raw)))
					}
				}()
				n := calls.Add(1)
				if scenario == "provider" {
					return nil, errors.New("PRIVATE_CREDENTIAL_PROVIDER_ERROR")
				}
				if scenario == "malformed" {
					return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("PRIVATE_INVALID_JSON"))}, nil
				}
				if scenario == "tools" {
					switch n {
					case 1:
						return engineHTTP(t, engineCall(t, "read_file", map[string]any{"path": "src/report.rs", "start_line": 1, "line_count": 4}, "read")), nil
					case 2:
						return engineHTTP(t, engineCall(t, "finish_reading", map[string]any{}, "finish")), nil
					case 3:
						return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
					}
				}
				if n == 1 || scenario == "revision" && n == 3 {
					return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
				}
				if scenario == "rejected" || scenario == "revision" && n == 2 {
					return engineHTTP(t, engineMessage(t, revisionRejected(review))), nil
				}
				return engineHTTP(t, engineMessage(t, review)), nil
			}, logger)
			q := workerAdmit(t, o, 1)
			e := waitWorkerClean(t, q)
			state, reason, wantCalls := "ready", "published", int32(2)
			wantStages := "preparing,writing,reviewing,publishing"
			switch scenario {
			case "revision":
				wantCalls = 4
				wantStages = "preparing,writing,reviewing,writing,reviewing,publishing"
			case "tools":
				wantCalls = 4
			case "provider":
				state, reason, wantCalls = "failed", "provider_unavailable", 1
				wantStages = "preparing,writing"
			case "malformed":
				state, reason, wantCalls = "failed", "provider_response", 1
				wantStages = "preparing,writing"
			case "rejected":
				state, reason = "failed", "story_rejected"
				wantStages = "preparing,writing,reviewing"
			}
			if string(e.State) != state || calls.Load() != wantCalls {
				t.Fatalf("behavior changed: %s calls%d", e.State, calls.Load())
			}
			if scenario == "disabled" {
				if logs.text() != "" || q.diagnostics != nil {
					t.Fatal("nil logger enabled events")
				}
				return
			}
			records := checkDiagnosticOutcome(t, logs.text(), q.id, state, reason, true)
			final := records[len(records)-1]
			if final["provider_http_attempts"] != float64(wantCalls) || final["provider_request_body_bytes"] != float64(offered.Load()) || final["provider_body_bytes_read"] != float64(received.Load()) || o.workers.engine.providerHTTP != nil {
				t.Fatalf("wrong owned aggregate: %+v", final)
			}
			var stages []string
			for _, r := range records {
				if r["msg"] == "walkthrough_stage_completed" {
					stages = append(stages, r["stage"].(string))
					if r["interval"] != float64(len(stages)) {
						t.Fatal("unordered interval")
					}
				}
			}
			if strings.Join(stages, ",") != wantStages {
				t.Fatalf("stages %v", stages)
			}
			for _, secret := range []string{"PRIVATE_", "src/report.rs", "owner", "project", "explicit-test-key", "Convert incoming", "operator:test", "responses-v1"} {
				if strings.Contains(logs.text(), secret) {
					t.Fatalf("logged private field %s", secret)
				}
			}
		})
	}
	if raw.Len() != 0 {
		t.Fatalf("worker bypassed injected logger: %q", raw.String())
	}
}

func TestWorkerDiagnosticsBlockedHandlerRetainsOwnershipWithoutDomainLocks(t *testing.T) {
	for _, event := range []string{"walkthrough_queued", "walkthrough_stage_completed", "walkthrough_accounting_observed", "walkthrough_execution_observed"} {
		t.Run(event, func(t *testing.T) {
			_, source, draft, review := engineInvestigation(t)
			var logs diagnosticLog
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var once sync.Once
			logger := slog.New(diagnosticHandler{Handler: slog.NewJSONHandler(&logs, nil), before: func(_ context.Context, r slog.Record) {
				if r.Message == event {
					once.Do(func() { close(entered); <-release })
				}
			}})
			var calls atomic.Int32
			o, f := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
				}
				return engineHTTP(t, engineMessage(t, review)), nil
			}, logger)
			q := workerAdmit(t, o, 1)
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("handler not reached")
			}
			lockDone := make(chan struct{})
			go func() {
				s := o.runtime.owner.store
				s.mu.Lock()
				s.unlockControl()
				o.accountingMu.Lock()
				o.accountingMu.Unlock()
				_ = o.adapter.gate.Stats()
				close(lockDone)
			}()
			select {
			case <-lockDone:
			case <-time.After(time.Second):
				t.Fatal("logger held control/accounting lock")
			}
			boundedLifecycleClose(t, o.Close, unblock)
			if next, err := generation.OpenLedger(f.ledgerPath, generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, time.Now); !errors.Is(err, generation.ErrLedgerLocked) {
				if next != nil {
					next.Close()
				}
				t.Fatalf("blocked handler lost owner: %v", err)
			}
			unblock()
			waitWorkerClean(t, q)
			if event == "walkthrough_accounting_observed" && calls.Load() != 0 {
				t.Fatal("cancelled blocked accounting handler allowed paid dispatch")
			}
			if err := o.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type diagnosticPrivateSource struct {
	*investigationFake
	private atomic.Bool
}

func (s *diagnosticPrivateSource) GetRepo(ctx context.Context, owner, name string) (githubclient.Repo, error) {
	r, err := s.investigationFake.GetRepo(ctx, owner, name)
	r.Public = !s.private.Load()
	return r, err
}

func TestWorkerDiagnosticsCommittedRevocationBeforeFinalObservation(t *testing.T) {
	for _, afterPublish := range []bool{false, true} {
		t.Run(map[bool]string{false: "during-source", true: "after-ready"}[afterPublish], func(t *testing.T) {
			_, base, draft, review := engineInvestigation(t)
			var logs diagnosticLog
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			inflight := &workerRevokedReadSource{investigationFake: base, entered: entered, release: release}
			published := &diagnosticPrivateSource{investigationFake: base}
			var source PublicGitHub = inflight
			if afterPublish {
				source = published
			}
			var once sync.Once
			logger := slog.New(diagnosticHandler{Handler: slog.NewJSONHandler(&logs, nil), before: func(_ context.Context, r slog.Record) {
				if afterPublish && r.Message == "walkthrough_stage_completed" && diagnosticStage(r) == "publishing" {
					once.Do(func() { close(entered); <-release })
				}
			}})
			var calls atomic.Int32
			o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
				}
				return engineHTTP(t, engineMessage(t, review)), nil
			}, logger)
			q := workerAdmit(t, o, 1)
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("revocation boundary not reached")
			}
			if afterPublish {
				snapshot, err := o.runtime.owner.store.Snapshot()
				if err != nil || executionIn(&snapshot, q.id).State != executionReady {
					t.Fatal("not yet committed ready")
				}
				published.private.Store(true)
			} else {
				inflight.private.Store(true)
			}
			if permit, err := o.adapter.gate.Acquire(context.Background(), q.worker.identity()); err == nil {
				permit.Close()
				t.Fatal("private source accepted")
			}
			before, err := o.runtime.owner.store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			old := *executionIn(&before, q.id)
			if old.State != executionUnavailable || old.Reason != "source_unavailable" {
				t.Fatal("revocation not committed")
			}
			unblock()
			e := waitWorkerClean(t, q)
			if e.State != old.State || e.Generation != old.Generation || !e.Terminal.Equal(old.Terminal) {
				t.Fatal("late return changed committed revocation")
			}
			wantCalls := int32(0)
			if afterPublish {
				wantCalls = 2
				if q.workerErr != nil {
					t.Fatalf("post-ready run unexpectedly failed: %v", q.workerErr)
				}
			}
			if calls.Load() != wantCalls {
				t.Fatal("revocation dispatched replacement work")
			}
			checkDiagnosticOutcome(t, logs.text(), q.id, "unavailable", "source_unavailable", true)
			if !afterPublish && strings.Contains(logs.text(), `"stage":"writing"`) {
				t.Fatal("pre-writing source failure fabricated writer work")
			}
		})
	}
}
