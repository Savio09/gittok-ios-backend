package walkthrough

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

type adviceRecorder struct{ *httptest.ResponseRecorder }

func (adviceRecorder) SetReadDeadline(time.Time) error  { return nil }
func (adviceRecorder) SetWriteDeadline(time.Time) error { return nil }

func TestSuccessorAdviceHTTPRejectsExactMalformedBodiesWithoutWork(t *testing.T) {
	o, q, source, f := adviceReadyFixture(t)
	service, err := newDurableService(o)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := o.runtime.owner.store.Snapshot()
	ledger := controlLedgerBytes(t, f.ledgerPath)
	calls := source.calls.Load()
	for _, body := range []string{"", "{}", "null", "[]", `{"expected_github_id":0}`, `{"expected_github_id":-1}`, `{"expected_github_id":1.0}`, `{"expected_github_id":1e1}`, `{"expected_github_id":9223372036854775808}`, `{"expected_github_id":"43"}`, `{"expected_github_id":null}`, `{"expected_github_id":43,"expected_github_id":43}`, `{"expected_github_id":43,"extra":1}`, `{"extra":1,"expected_github_id":43}`, `{"expected_github_id":43}{}`, `{"expected_github_id":43} trailing`, strings.Repeat(" ", 1025)} {
		req := httptest.NewRequest("POST", "/v1/walkthroughs/"+q.creator.id+"/successor-advice", strings.NewReader(body)).WithContext(intentCaller("operator:test"))
		req.SetPathValue("id", q.creator.id)
		w := httptest.NewRecorder()
		service.Handler().ServeHTTP(adviceRecorder{w}, req)
		if w.Code != 400 || w.Header().Get(successorAdviceDigestHeader) != "" {
			t.Fatalf("body %q: %d %s", body, w.Code, w.Body.String())
		}
	}
	after, _ := o.runtime.owner.store.Snapshot()
	if !reflect.DeepEqual(before, after) || !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) || source.calls.Load() != calls {
		t.Fatal("invalid advice body caused work/mutation")
	}
}

func TestSuccessorAdviceHTTPCompletenessAndForeignDenial(t *testing.T) {
	o, q, source, _ := adviceReadyFixture(t)
	service, _ := newDurableService(o)
	for _, principal := range []string{"foreign", "operator:test"} {
		before := source.calls.Load()
		req := httptest.NewRequest("POST", "/", strings.NewReader(`{"expected_github_id":42}`)).WithContext(intentCaller(principal))
		req.SetPathValue("id", q.creator.id)
		w := httptest.NewRecorder()
		service.Handler().ServeHTTP(adviceRecorder{w}, req)
		if principal == "foreign" {
			if w.Code != 404 || strings.Contains(w.Body.String(), q.creator.id) {
				t.Fatal("foreign advice disclosure")
			}
			continue
		}
		raw := w.Body.Bytes()
		sum := sha256.Sum256(raw)
		if w.Code != 200 || len(raw) > 2048 || w.Result().ContentLength != int64(len(raw)) || w.Header().Get(successorAdviceDigestHeader) != hex.EncodeToString(sum[:]) || w.Header().Get(receiptPayloadDigestHeader) != "" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("advice wire completeness", w.Code, w.Header())
		}
		if source.calls.Load() != before {
			t.Fatal("same-ID advice performed source I/O")
		}
	}
	req := httptest.NewRequest("POST", "/", strings.NewReader(`{"expected_github_id":42}`)).WithContext(intentCaller("operator:test"))
	req.SetPathValue("id", q.creator.id)
	unsupported := httptest.NewRecorder()
	service.Handler().ServeHTTP(unsupported, req)
	if unsupported.Code != 503 {
		t.Fatal("writer without deadlines accepted")
	}
}

type adviceBodyFailure struct {
	err    error
	closed bool
}

func (b *adviceBodyFailure) Read([]byte) (int, error) { return 0, b.err }
func (b *adviceBodyFailure) Close() error             { b.closed = true; return nil }
func TestSuccessorAdviceBodyReadFailureStillCloses(t *testing.T) {
	failure := errors.New("PRIVATE_READ_FAILURE")
	body := &adviceBodyFailure{err: failure}
	if _, err := readSuccessorAdviceBody(body); !errors.Is(err, failure) || !body.closed {
		t.Fatal("body read error/close lost")
	}
	if id, err := readSuccessorAdviceBody(io.NopCloser(strings.NewReader(`{"expected_github_id":9223372036854775807}`))); err != nil || id != int64(9223372036854775807) {
		t.Fatal("positive int64 boundary")
	}
}

type adviceBlockedWriter struct {
	adviceRecorder
	entered chan struct{}
	release chan struct{}
}

func (w adviceBlockedWriter) Write(raw []byte) (int, error) {
	close(w.entered)
	<-w.release
	return w.adviceRecorder.Write(raw)
}
func TestSuccessorAdviceDoesNotWaitForObservationOnlyOldWriter(t *testing.T) {
	o, q, _, _ := adviceReadyFixture(t)
	service, _ := newDurableService(o)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	writer := adviceBlockedWriter{adviceRecorder{httptest.NewRecorder()}, make(chan struct{}), release}
	req := httptest.NewRequest("GET", "/", nil).WithContext(intentCaller("operator:test"))
	req.SetPathValue("id", q.creator.id)
	done := make(chan struct{})
	go func() { service.Handler().ServeHTTP(writer, req); close(done) }()
	select {
	case <-writer.entered:
	case <-time.After(time.Second):
		t.Fatal("old receipt writer not reached")
	}
	requireAdviceReason(t, o, q.creator.id, 42, "use_existing")
	unblock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("old writer did not return")
	}
}

func TestSuccessorAdviceCancelledHTTPRetainsOwnedAccountingWait(t *testing.T) {
	o, q, _, f := adviceReadyFixture(t)
	service, _ := newDurableService(o)
	o.accountingMu.Lock()
	release := sync.OnceFunc(o.accountingMu.Unlock)
	defer release()
	ctx, cancel := context.WithCancel(intentCaller("operator:test"))
	defer cancel()
	req := httptest.NewRequest("POST", "/", strings.NewReader(`{"expected_github_id":42}`)).WithContext(ctx)
	req.SetPathValue("id", q.creator.id)
	done := make(chan struct{})
	go func() { service.Handler().ServeHTTP(adviceRecorder{httptest.NewRecorder()}, req); close(done) }()
	deadline := time.Now().Add(time.Second)
	for {
		l := o.runtime.lifecycle
		l.admissionMu.Lock()
		count := l.requestCount
		l.admissionMu.Unlock()
		if count == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("request not admitted")
		}
		time.Sleep(time.Millisecond)
	}
	// Wait for the actual observation task to park on the mutex we hold;
	// request admission alone precedes the owned accounting wait.
	for {
		stack := make([]byte, 1<<20)
		stack = stack[:runtime.Stack(stack, true)]
		waiting := false
		for _, g := range strings.Split(string(stack), "\n\n") {
			waiting = waiting || strings.Contains(g, "observeSuccessorDisposition(") && strings.Contains(g, "Mutex).Lock(")
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("advice did not enter owned accounting wait")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancelled HTTP did not return")
	}
	closeCtx, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	if err := o.Close(closeCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("accounting waiter lost owner: %v", err)
	}
	other, err := generation.OpenLedger(f.ledgerPath, generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, time.Now)
	if other != nil {
		other.Close()
	}
	if !errors.Is(err, generation.ErrLedgerLocked) {
		t.Fatalf("ledger released during advice wait: %v", err)
	}
	release()
	if err := o.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSuccessorAdviceHTTPUsesExistingRequestCapacity(t *testing.T) {
	o, q, source, _ := adviceReadyFixture(t)
	service, _ := newDurableService(o)
	var held []*runtimeRequest
	defer func() {
		for _, task := range held {
			task.returned()
		}
	}()
	for n := 0; n < 16; n++ {
		task, _, err := o.runtime.admitRequest(intentCaller("operator:test"), "operator:test")
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, task)
	}
	before := source.calls.Load()
	req := httptest.NewRequest("POST", "/", strings.NewReader(`{"expected_github_id":43}`)).WithContext(intentCaller("operator:test"))
	req.SetPathValue("id", q.creator.id)
	w := httptest.NewRecorder()
	service.Handler().ServeHTTP(adviceRecorder{w}, req)
	if w.Code != 503 || w.Header().Get(successorAdviceDigestHeader) != "" || source.calls.Load() != before {
		t.Fatal("advice bypassed existing request occupancy")
	}
}
