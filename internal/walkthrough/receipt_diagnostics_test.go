package walkthrough

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/telemetry"
)

func receiptDiagnosticRecord(t *testing.T, r map[string]any) bool {
	t.Helper()
	if r["msg"] != "walkthrough_receipt_observed" {
		return false
	}
	for k := range r {
		if !strings.Contains("|time|level|msg|request_id|request_kind|receipt_id|receipt_state|execution_id|artifact_id|", "|"+k+"|") {
			t.Fatalf("unexpected receipt field %s", k)
		}
	}
	for _, k := range []string{"request_id", "receipt_id", "execution_id", "artifact_id"} {
		v, exists := r[k]
		if !exists && (k == "execution_id" || k == "artifact_id") {
			continue
		}
		id, ok := v.(string)
		if !ok || !validArtifactID(id) {
			t.Fatalf("invalid %s %+v", k, r)
		}
	}
	if r["level"] != "INFO" || (r["request_kind"] != "start" && r["request_kind"] != "poll") {
		t.Fatalf("invalid association %+v", r)
	}
	switch r["receipt_state"] {
	case "queued", "reading", "writing", "reviewing", "ready", "failed", "cancelled", "unavailable", "interrupted":
	default:
		t.Fatalf("invalid state %+v", r)
	}
	if r["artifact_id"] != nil && (r["execution_id"] == nil || r["receipt_state"] != "ready") {
		t.Fatal("artifact without authorized release")
	}
	return true
}
func receiptDiagnosticRecords(t *testing.T, text string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, r := range diagnosticRecords(t, text) {
		if receiptDiagnosticRecord(t, r) {
			out = append(out, r)
		}
	}
	return out
}

func TestReceiptDiagnosticsBlockedSinkRetainsTaskAndCancellation(t *testing.T) {
	for _, mode := range []string{"caller", "runtime"} {
		t.Run(mode, func(t *testing.T) {
			var logs diagnosticLog
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			logger := slog.New(diagnosticHandler{Handler: slog.NewJSONHandler(&logs, nil), before: func(ctx context.Context, r slog.Record) {
				if r.Message != "walkthrough_receipt_observed" {
					return
				}
				if ctx != context.Background() {
					t.Error("sink received caller context")
				}
				close(entered)
				<-release
			}})
			o, q, source, _ := receiptWorkerFixture(t, false, logger)
			service, err := newDurableService(o)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(intentCaller("operator:test"))
			defer cancel()
			task, _, err := o.runtime.admitRequest(ctx, "operator:test")
			if err != nil {
				t.Fatal(err)
			}
			// Remove asynchronous propagation before cancellation. The runtime check must
			// independently reject success even while task.ctx remains live.
			if mode == "runtime" && !task.stopRuntime() {
				t.Fatal("could not stop propagation")
			}
			result, done := make(chan durableRequestResult, 1), make(chan struct{})
			before := source.calls.Load()
			go func() {
				service.observeRequest(task, durableRequestInput{method: http.MethodGet, id: q.creator.id, requestID: strings.Repeat("a", 32)}, result)
				close(done)
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("sink not reached")
			}
			locks := make(chan error, 1)
			go func() {
				if _, err := o.runtime.owner.store.Snapshot(); err != nil {
					locks <- err
					return
				}
				if _, err := o.ledger.Inventory(); err != nil {
					locks <- err
					return
				}
				o.artifacts.mu.Lock()
				o.artifacts.mu.Unlock()
				o.adapter.gate.Stats()
				l := o.runtime.lifecycle
				l.admissionMu.Lock()
				count := l.requestCount
				l.admissionMu.Unlock()
				if count != 1 {
					locks <- errors.New("request slot released while sink blocked")
					return
				}
				locks <- nil
			}()
			select {
			case err := <-locks:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("sink holds a domain lock")
			}
			if mode == "caller" {
				cancel()
				<-task.ctx.Done()
				// Cancellation does not release physical request ownership.
				o.runtime.lifecycle.admissionMu.Lock()
				count := o.runtime.lifecycle.requestCount
				o.runtime.lifecycle.admissionMu.Unlock()
				if count != 1 {
					t.Fatal("caller released slot")
				}
			} else {
				closeCtx, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
				err := o.Close(closeCtx)
				stop()
				if !errors.Is(err, context.DeadlineExceeded) || o.runtime.ctx.Err() == nil || task.ctx.Err() != nil {
					t.Fatalf("runtime cancellation precondition: %v task=%v runtime=%v", err, task.ctx.Err(), o.runtime.ctx.Err())
				}
				if o.runtime.lifecycle.physicalDrained.Load() {
					t.Fatal("closed dependencies before sink returned")
				}
				if _, err := o.ledger.Inventory(); err != nil {
					t.Fatalf("ledger closed early: %v", err)
				}
			}
			select {
			case <-result:
				t.Fatal("returned before sink")
			default:
			}
			unblock()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("physical task did not return")
			}
			got := <-result
			if !errors.Is(got.err, context.Canceled) || len(got.receipt.body) != 0 || got.receipt.association != (receiptAssociation{}) {
				t.Fatalf("cancelled observation offered success: %+v", got)
			}
			if source.calls.Load() != before+1 {
				t.Fatal("diagnostics performed additional source work")
			}
			if len(receiptDiagnosticRecords(t, logs.text())) != 1 {
				t.Fatal("observation lost or repeated")
			}
			if err := o.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestReceiptDiagnosticsPreCancelledAndReadErrorPrecedence(t *testing.T) {
	for _, mode := range []string{"caller", "runtime"} {
		t.Run(mode, func(t *testing.T) {
			var logs diagnosticLog
			o, q, _, _ := receiptWorkerFixture(t, false, slog.New(slog.NewJSONHandler(&logs, nil)))
			service, _ := newDurableService(o)
			ctx, cancel := context.WithCancel(intentCaller("operator:test"))
			defer cancel()
			task, _, err := o.runtime.admitRequest(ctx, "operator:test")
			if err != nil {
				t.Fatal(err)
			}
			defer task.returned()
			receipt, err := o.readReceipt(ctx, q.creator.id)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "caller" {
				cancel()
			} else {
				if !task.stopRuntime() {
					t.Fatal("propagation already stopped")
				}
				o.runtime.lifecycle.cancel()
			}
			input := durableRequestInput{method: http.MethodGet, requestID: strings.Repeat("a", 32)}
			got := service.receiptResult(task, input, receipt, nil)
			if !errors.Is(got.err, context.Canceled) || len(got.receipt.body) != 0 || len(receiptDiagnosticRecords(t, logs.text())) != 0 {
				t.Fatal("pre-cancelled receipt logged or succeeded")
			}
			failure := errors.New("PRIVATE_READ_FAILURE")
			if got := service.receiptResult(task, input, receipt, failure); got.err != failure {
				t.Fatal("cancellation reclassified read failure")
			}
		})
	}
}

func TestReceiptDiagnosticsActualHTTPRefusalsAndSinkInvariance(t *testing.T) {
	for _, mode := range []string{"enabled", "disabled", "sink-error", "missing-trusted-id"} {
		t.Run(mode, func(t *testing.T) {
			var logs diagnosticLog
			logger := slog.New(diagnosticHandler{Handler: slog.NewJSONHandler(&logs, nil), before: func(ctx context.Context, r slog.Record) {
				if r.Message == "walkthrough_receipt_observed" && ctx != context.Background() {
					t.Error("caller context leaked")
				}
			}, failure: errors.New("PRIVATE_SINK_FAILURE")})
			if mode == "enabled" || mode == "missing-trusted-id" {
				logger = slog.New(slog.NewJSONHandler(&logs, nil))
			}
			if mode == "disabled" {
				logger = nil
			}
			o, q, source, f := receiptWorkerFixture(t, false, logger)
			service, _ := newDurableService(o)
			handler := service.Handler()
			if mode != "missing-trusted-id" {
				handler = telemetry.HTTP(slog.New(slog.NewJSONHandler(&logs, nil)), handler)
			}
			request := func(principal, id, method, body, key string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, "/", strings.NewReader(body))
				if principal != "" {
					req = req.WithContext(intentCaller(principal))
				}
				req.SetPathValue("id", id)
				req.SetPathValue("owner", "Owner")
				req.SetPathValue("name", "Repo")
				req.Header.Set("X-Request-ID", "PRIVATE_UNTRUSTED_ID")
				if key != "" {
					req.Header.Set("Idempotency-Key", key)
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(adviceRecorder{w}, req)
				return w
			}
			for _, tc := range []struct {
				principal, id, method, body, key string
				status                           int
			}{
				{"", q.creator.id, "GET", "", "", 401},
				{"foreign", q.creator.id, "GET", "", "", 404},
				{"operator:test", strings.Repeat("f", 32), "GET", "", "", 404},
				{"operator:test", "invalid", "GET", "", "", 404},
				{"operator:test", "", "POST", "{}", "short", 400},
				{"operator:test", "", "POST", `{"model":"PRIVATE_BODY"}`, "PRIVATE_VALID_KEY", 400},
			} {
				w := request(tc.principal, tc.id, tc.method, tc.body, tc.key)
				if w.Code != tc.status {
					t.Fatalf("refusal status %d want %d", w.Code, tc.status)
				}
			}
			if len(receiptDiagnosticRecords(t, logs.text())) != 0 {
				t.Fatal("denied request emitted association")
			}
			before, _ := o.runtime.owner.store.Snapshot()
			ledger := controlLedgerBytes(t, f.ledgerPath)
			calls := source.calls.Load()
			w := request("operator:test", q.creator.id, "GET", "", "")
			job := checkDurableHTTPProof(t, w.Result(), w.Body.Bytes())
			if w.Code != 200 || job.State != "ready" || source.calls.Load() != calls+1 {
				t.Fatal("sink changed receipt or reads")
			}
			after, _ := o.runtime.owner.store.Snapshot()
			if !reflect.DeepEqual(before, after) || string(ledger) != string(controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("sink changed durable state")
			}
			records := receiptDiagnosticRecords(t, logs.text())
			want := 1
			if mode == "disabled" || mode == "missing-trusted-id" {
				want = 0
			}
			if len(records) != want {
				t.Fatalf("observations %d want %d", len(records), want)
			}
			if want == 1 && (records[0]["request_id"] != w.Header().Get("X-Request-ID") || records[0]["receipt_id"] != q.creator.id || records[0]["execution_id"] != q.id) {
				t.Fatal("trusted correlation mismatch")
			}
			if strings.Contains(logs.text(), "PRIVATE_") {
				t.Fatal("private marker leaked")
			}
		})
	}
}

func TestReceiptDiagnosticsSuppressInvalidScalars(t *testing.T) {
	valid := receiptAssociation{receiptID: strings.Repeat("a", 32), state: "ready", executionID: strings.Repeat("b", 32), artifactID: strings.Repeat("c", 32)}
	for _, mode := range []string{"request-id", "receipt-id", "execution-id", "artifact-id", "state", "artifact-state", "artifact-execution", "method"} {
		t.Run(mode, func(t *testing.T) {
			var logs diagnosticLog
			a := valid
			id, method := strings.Repeat("d", 32), http.MethodGet
			switch mode {
			case "request-id":
				id = "PRIVATE"
			case "receipt-id":
				a.receiptID = "PRIVATE"
			case "execution-id":
				a.executionID = "PRIVATE"
			case "artifact-id":
				a.artifactID = "PRIVATE"
			case "state":
				a.state = "PRIVATE"
			case "artifact-state":
				a.state = "failed"
			case "artifact-execution":
				a.executionID = ""
			case "method":
				method = http.MethodDelete
			}
			a.emit(slog.New(slog.NewJSONHandler(&logs, nil)), id, method)
			if logs.text() != "" {
				t.Fatal("invalid scalar emitted")
			}
		})
	}
}

func TestReceiptDiagnosticsAcquisitionFailureReturnsAuthorizedTerminal(t *testing.T) {
	_, source, _, _ := engineInvestigation(t)
	counted := &receiptReadSource{PublicGitHub: source, poll: func(context.Context, string, string) (githubclient.Repo, error) {
		return githubclient.Repo{}, errors.New("PRIVATE_SOURCE_FAILURE")
	}}
	var logs diagnosticLog
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	paid := 0
	o, _ := workerFixture(t, counted, nil, func(*http.Request) (*http.Response, error) { paid++; return nil, errors.New("unexpected provider") }, logger)
	service, _ := newDurableService(o)
	handler := telemetry.HTTP(logger, service.Handler())
	req := httptest.NewRequest("POST", "/", strings.NewReader("{}")).WithContext(intentCaller("operator:test"))
	req.SetPathValue("owner", "Owner")
	req.SetPathValue("name", "Repo")
	req.Header.Set("Idempotency-Key", "PRIVATE_SOURCE_ACTION")
	w := httptest.NewRecorder()
	handler.ServeHTTP(adviceRecorder{w}, req)
	job := checkDurableHTTPProof(t, w.Result(), w.Body.Bytes())
	records := receiptDiagnosticRecords(t, logs.text())
	if w.Code != 200 || job.Preview != nil || activeState(job.State) || paid != 0 || counted.calls.Load() != 1 || len(records) != 1 {
		t.Fatalf("terminal fallback changed: %d %+v paid=%d reads=%d records=%d", w.Code, job, paid, counted.calls.Load(), len(records))
	}
	r := records[0]
	if r["receipt_id"] != job.ID || r["receipt_state"] != job.State || r["request_kind"] != "start" || r["request_id"] != w.Header().Get("X-Request-ID") || r["execution_id"] != nil || r["artifact_id"] != nil {
		t.Fatalf("terminal association invented metadata %+v", r)
	}
	if strings.Contains(logs.text(), "PRIVATE_") {
		t.Fatal("source failure leaked")
	}
}

func TestReceiptDiagnosticsAdmissionAndReadFailuresEmitNothing(t *testing.T) {
	for _, mode := range []string{"capacity", "paced", "encoding", "control"} {
		t.Run(mode, func(t *testing.T) {
			var logs diagnosticLog
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			o, q, source, _ := receiptWorkerFixture(t, false, logger)
			service, _ := newDurableService(o)
			handler := telemetry.HTTP(logger, service.Handler())
			want := 503
			switch mode {
			case "capacity":
				for range 16 {
					task, _, err := o.runtime.admitRequest(intentCaller("operator:test"), "operator:test")
					if err != nil {
						t.Fatal(err)
					}
					defer task.returned()
				}
			case "paced":
				l := o.runtime.lifecycle
				l.admissionMu.Lock()
				l.principalStarts["operator:test"] = make([]time.Time, 180)
				for n := range l.principalStarts["operator:test"] {
					l.principalStarts["operator:test"][n] = l.requestNow()
				}
				l.admissionMu.Unlock()
				want = 429
			case "encoding":
				s := o.runtime.owner.store
				s.mu.Lock()
				i := o.runtime.intentLocked(q.creator.id)
				i.State = "failed"
				i.Reason = strings.Repeat("x", maxPublicResponseBytes+1)
				s.unlockControl()
			case "control":
				s := o.runtime.owner.store
				s.mu.Lock()
				s.poisonLocked()
				s.unlockControl()
			}
			before := source.calls.Load()
			req := httptest.NewRequest("GET", "/", nil).WithContext(intentCaller("operator:test"))
			req.SetPathValue("id", q.creator.id)
			w := httptest.NewRecorder()
			handler.ServeHTTP(adviceRecorder{w}, req)
			if w.Code != want || len(receiptDiagnosticRecords(t, logs.text())) != 0 || source.calls.Load() != before {
				t.Fatalf("refusal leaked association or did work: %d want=%d", w.Code, want)
			}
		})
	}
}
