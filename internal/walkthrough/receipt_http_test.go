package walkthrough

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func durableHTTPFixture(t *testing.T) (*offlineAdmissionOwner, *atomic.Int64) {
	t.Helper()
	_, source, draft, review := engineInvestigation(t)
	calls := new(atomic.Int64)
	o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	})
	return o, calls
}
func durableHTTPServer(t *testing.T, o *offlineAdmissionOwner, principal string, timeout time.Duration) *httptest.Server {
	t.Helper()
	service, err := newDurableService(o)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("POST /v1/repos/{owner}/{name}/walkthrough", service.Handler())
	mux.Handle("GET /v1/walkthroughs/{id}", service.Handler())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if principal != "" {
			ctx = auth.WithPrincipal(ctx, auth.Principal{ID: principal, Kind: "operator"})
		}
		if timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		mux.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(server.Close)
	return server
}
func durableHTTPRequest(t *testing.T, client *http.Client, url, method, body string, keys []string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		req.Header.Add("Idempotency-Key", key)
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return res, raw
}
func checkDurableHTTPProof(t *testing.T, res *http.Response, raw []byte) Job {
	t.Helper()
	digest := sha256.Sum256(raw)
	if res.Header.Get(receiptPayloadDigestHeader) != hex.EncodeToString(digest[:]) || res.ContentLength != int64(len(raw)) || !bytes.HasSuffix(raw, []byte{'\n'}) {
		t.Fatalf("invalid complete-body proof: %v", res.Header)
	}
	if res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("missing security headers")
	}
	var job Job
	if err := json.Unmarshal(raw, &job); err != nil {
		t.Fatal(err)
	}
	return job
}
func TestDurableHTTPRejectsInvalidInputBeforeProbe(t *testing.T) {
	o, calls := durableHTTPFixture(t)
	server := durableHTTPServer(t, o, "operator:test", 0)
	key := fmt.Sprintf("action-http-%016d", 1)
	cases := []struct {
		name, body string
		keys       []string
	}{
		{"missing", "{}", nil}, {"short", "{}", []string{"short"}},
		{"duplicate", "{}", []string{key, key}}, {"joined", "{}", []string{key + "," + key}},
		{"invalid", "{}", []string{key + "/"}}, {"options", `{"model":"other"}`, []string{key}},
		{"null", "null", []string{key}}, {"multiple", "{}{}", []string{key}},
		{"array", "[]", []string{key}}, {"oversized", strings.Repeat(" ", 1025), []string{key}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, raw := durableHTTPRequest(t, server.Client(), server.URL+"/v1/repos/Owner/Repo/walkthrough", "POST", c.body, c.keys)
			if res.StatusCode != 400 || res.Header.Get(receiptPayloadDigestHeader) != "" || bytes.Contains(raw, []byte(key)) {
				t.Fatalf("invalid refusal: %d %s", res.StatusCode, raw)
			}
		})
	}
	snapshot, err := o.runtime.owner.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Intents) != 0 || calls.Load() != 0 {
		t.Fatal("invalid input created work")
	}
}
func TestDurableHTTPReadyRetriesRetainIdentityWithoutPaidReplay(t *testing.T) {
	o, calls := durableHTTPFixture(t)
	server := durableHTTPServer(t, o, "operator:test", 0)
	key := fmt.Sprintf("action-http-%016d", 2)
	url := server.URL + "/v1/repos/Owner/Repo/walkthrough"
	res, raw := durableHTTPRequest(t, server.Client(), url, "POST", "{}", []string{key})
	if res.StatusCode != 202 && res.StatusCode != 200 {
		t.Fatalf("start: %d %s", res.StatusCode, raw)
	}
	first := checkDurableHTTPProof(t, res, raw)
	deadline := time.Now().Add(5 * time.Second)
	job := first
	for job.State != "ready" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		res, raw = durableHTTPRequest(t, server.Client(), server.URL+"/v1/walkthroughs/"+first.ID, "GET", "", nil)
		if res.StatusCode != 200 {
			t.Fatalf("poll: %d %s", res.StatusCode, raw)
		}
		job = checkDurableHTTPProof(t, res, raw)
	}
	if job.State != "ready" || job.Preview == nil || calls.Load() != 2 {
		t.Fatalf("not accepted: %+v calls=%d", job, calls.Load())
	}
	readyBytes := append([]byte(nil), raw...)
	res, raw = durableHTTPRequest(t, server.Client(), url, "POST", "", []string{key})
	retry := checkDurableHTTPProof(t, res, raw)
	if res.StatusCode != 200 || retry.ID != first.ID || !bytes.Equal(raw, readyBytes) || calls.Load() != 2 {
		t.Fatal("retry changed completed result or spent again")
	}
	res, raw = durableHTTPRequest(t, server.Client(), server.URL+"/v1/repos/Owner/Other/walkthrough", "POST", "{}", []string{key})
	if res.StatusCode != 409 {
		t.Fatalf("key conflict: %d %s", res.StatusCode, raw)
	}
	foreign := durableHTTPServer(t, o, "operator:other", 0)
	res, _ = durableHTTPRequest(t, foreign.Client(), foreign.URL+"/v1/walkthroughs/"+first.ID, "GET", "", nil)
	if res.StatusCode != 404 {
		t.Fatal("foreign receipt exposed")
	}
}
func TestDurableHTTPRequiresAuthenticationAndDeadlineSupport(t *testing.T) {
	o, _ := durableHTTPFixture(t)
	unauth := durableHTTPServer(t, o, "", 0)
	res, _ := durableHTTPRequest(t, unauth.Client(), unauth.URL+"/v1/walkthroughs/"+strings.Repeat("a", 32), "GET", "", nil)
	if res.StatusCode != 401 {
		t.Fatalf("unauth=%d", res.StatusCode)
	}
	service, err := newDurableService(o)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil).WithContext(intentCaller("operator:test"))
	req.SetPathValue("id", strings.Repeat("a", 32))
	service.Handler().ServeHTTP(rec, req)
	if rec.Code != 503 {
		t.Fatalf("unsupported deadlines=%d", rec.Code)
	}
}

func TestDurableHTTPBlockedControlRetainsBoundedTasksAndCloseOwnership(t *testing.T) {
	o, calls := durableHTTPFixture(t)
	server := durableHTTPServer(t, o, "operator:test", 80*time.Millisecond)
	store := o.runtime.owner.store
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	store.testHook = func(phase controlStorePhase, _ *os.File) error {
		if phase == controlBeforeFileSync {
			once.Do(func() { close(entered); <-release })
		}
		return nil
	}
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	count := func() int {
		l := o.runtime.lifecycle
		l.admissionMu.Lock()
		defer l.admissionMu.Unlock()
		return l.requestCount
	}
	client := &http.Client{Timeout: time.Second}
	post := func(n int) (int, error) {
		req, _ := http.NewRequest("POST", server.URL+"/v1/repos/Owner/Repo/walkthrough", strings.NewReader("{}"))
		req.Header.Set("Idempotency-Key", fmt.Sprintf("blocked-action-%016d", n))
		res, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res.StatusCode, nil
	}
	first := make(chan struct{})
	go func() { post(0); close(first) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("control sync not reached")
	}
	<-first
	if count() != 1 {
		t.Fatalf("timeout released live task: %d", count())
	}
	// A malformed body releases only its request slot without touching the
	// blocked control lock, so its refusal still arrives promptly.
	res, raw := durableHTTPRequest(t, client, server.URL+"/v1/repos/Owner/Repo/walkthrough", "POST", `{"option":1}`, []string{fmt.Sprintf("blocked-invalid-%016d", 0)})
	if res.StatusCode != 400 || count() != 1 {
		t.Fatalf("body refusal blocked/leaked: %d %s count=%d", res.StatusCode, raw, count())
	}
	for n := 1; n < 16; n++ {
		post(n)
		if count() != n+1 {
			t.Fatalf("slot %d: count=%d", n, count())
		}
	}
	res, raw = durableHTTPRequest(t, client, server.URL+"/v1/repos/Owner/Repo/walkthrough", "POST", "{}", []string{fmt.Sprintf("blocked-excess-%016d", 0)})
	if res.StatusCode != 503 || res.Header.Get("Retry-After") != "" || count() != 16 {
		t.Fatalf("overload: %d %s count=%d", res.StatusCode, raw, count())
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := o.Close(closeCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close=%v", err)
	}
	if time.Since(start) > time.Second || count() != 16 {
		t.Fatal("Close blocked or dropped ownership")
	}
	if _, err := o.ledger.Inventory(); err != nil {
		t.Fatalf("closed ledger before tasks: %v", err)
	}
	unblock()
	doneCtx, doneCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer doneCancel()
	if err := o.Close(doneCtx); err != nil {
		t.Fatal(err)
	}
	if count() != 0 || calls.Load() != 0 {
		t.Fatalf("late task/paid replay count=%d calls=%d", count(), calls.Load())
	}
}

func TestDurableHTTPSlowBodyUsesActualReadDeadline(t *testing.T) {
	o, calls := durableHTTPFixture(t)
	server := durableHTTPServer(t, o, "operator:test", 80*time.Millisecond)
	conn, err := net.Dial("tcp", strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(time.Second))
	_, err = fmt.Fprintf(conn, "POST /v1/repos/Owner/Repo/walkthrough HTTP/1.1\r\nHost: localhost\r\nContent-Length: 2\r\nIdempotency-Key: %s\r\n\r\n{", fmt.Sprintf("slow-body-%016d", 1))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err == nil {
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != 408 {
			t.Fatalf("slowbody=%d", res.StatusCode)
		}
	} else if timed, ok := err.(net.Error); ok && timed.Timeout() {
		t.Fatalf("server did not bound body read: %v", err)
	}
	if time.Since(start) > 750*time.Millisecond {
		t.Fatal("body deadline ignored")
	}
	deadline := time.Now().Add(time.Second)
	for {
		l := o.runtime.lifecycle
		l.admissionMu.Lock()
		count := l.requestCount
		l.admissionMu.Unlock()
		if count == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("body slot leaked")
		}
		time.Sleep(time.Millisecond)
	}
	snapshot, err := o.runtime.owner.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Intents) != 0 || calls.Load() != 0 {
		t.Fatal("incomplete body admitted work")
	}
}

type dropDurableResponse struct {
	http.ResponseWriter
	dropped bool
	once    *atomic.Bool
}

func (w *dropDurableResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *dropDurableResponse) WriteHeader(status int) {
	if status >= 200 && status < 300 && w.once.CompareAndSwap(false, true) {
		conn, _, err := http.NewResponseController(w.ResponseWriter).Hijack()
		if err == nil {
			w.dropped = true
			conn.Close()
			return
		}
	}
	w.ResponseWriter.WriteHeader(status)
}
func (w *dropDurableResponse) Write(b []byte) (int, error) {
	if w.dropped {
		return 0, net.ErrClosed
	}
	return w.ResponseWriter.Write(b)
}

func TestDurableHTTPLostAcknowledgementRetriesOriginalKey(t *testing.T) {
	o, calls := durableHTTPFixture(t)
	service, err := newDurableService(o)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("POST /v1/repos/{owner}/{name}/walkthrough", service.Handler())
	dropped := new(atomic.Bool)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(&dropDurableResponse{ResponseWriter: w, once: dropped}, r.WithContext(auth.WithPrincipal(r.Context(), auth.Principal{ID: "operator:test", Kind: "operator"})))
	}))
	defer server.Close()
	key := fmt.Sprintf("lost-action-%016d", 1)
	req, _ := http.NewRequest("POST", server.URL+"/v1/repos/Owner/Repo/walkthrough", strings.NewReader("{}"))
	req.Header.Set("Idempotency-Key", key)
	// Disable automatic transport retry: the client must make its own explicit
	// original-key retry after the server's acknowledged response is lost.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()
	res, err := client.Do(req)
	if err == nil {
		res.Body.Close()
		t.Fatal("first response was not lost")
	}
	snapshot, err := o.runtime.owner.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Intents) != 1 {
		t.Fatalf("acknowledged intent count=%d", len(snapshot.Intents))
	}
	original := snapshot.Intents[0]
	res, raw := durableHTTPRequest(t, client, server.URL+"/v1/repos/Owner/Repo/walkthrough", "POST", "{}", []string{key})
	job := checkDurableHTTPProof(t, res, raw)
	if job.ID != original.ID {
		t.Fatal("lost response created another intent")
	}
	snapshot, err = o.runtime.owner.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Intents) != 1 || len(snapshot.Executions) != 1 || calls.Load() > 2 {
		t.Fatal("retry created duplicate work")
	}
}

func TestDurableHTTPAttachmentsShareInFlightExecution(t *testing.T) {
	_, source, draft, review := engineInvestigation(t)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	calls := new(atomic.Int64)
	o, _ := workerFixture(t, source, func(c *offlineAdmissionConfig) { c.MaxJobs = 2 }, func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	})
	server := durableHTTPServer(t, o, "operator:test", 0)
	url := server.URL + "/v1/repos/Owner/Repo/walkthrough"
	firstKey := fmt.Sprintf("shared-action-%016d", 1)
	res, raw := durableHTTPRequest(t, server.Client(), url, "POST", "{}", []string{firstKey})
	first := checkDurableHTTPProof(t, res, raw)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("writer not dispatched")
	}
	res, raw = durableHTTPRequest(t, server.Client(), url, "POST", "{}", []string{firstKey})
	duplicate := checkDurableHTTPProof(t, res, raw)
	if duplicate.ID != first.ID || res.StatusCode != 202 {
		t.Fatal("pending retry changed identity")
	}
	res, raw = durableHTTPRequest(t, server.Client(), url, "POST", "{}", []string{fmt.Sprintf("shared-action-%016d", 2)})
	if res.StatusCode != 202 {
		t.Fatalf("attachment denied with one free probe slot: %d %s", res.StatusCode, raw)
	}
	second := checkDurableHTTPProof(t, res, raw)
	if second.ID == first.ID {
		t.Fatal("different action lost its receipt")
	}
	snapshot, err := o.runtime.owner.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Intents) != 2 || len(snapshot.Executions) != 1 || snapshot.Intents[0].ExecutionID != snapshot.Intents[1].ExecutionID || calls.Load() != 1 {
		t.Fatal("attachment did not share physical execution")
	}
	unblock()
}

func TestDurableHTTPRestartAndExpiredOriginalKeyDoNotRegenerate(t *testing.T) {
	_, source, draft, review := engineInvestigation(t)
	calls := new(atomic.Int64)
	transport := engineRoundTrip(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	})
	o, f := workerFixture(t, source, nil, transport)
	server := durableHTTPServer(t, o, "operator:test", 0)
	key := fmt.Sprintf("restart-action-%016d", 1)
	res, raw := durableHTTPRequest(t, server.Client(), server.URL+"/v1/repos/Owner/Repo/walkthrough", "POST", "{}", []string{key})
	original := checkDurableHTTPProof(t, res, raw)
	deadline := time.Now().Add(5 * time.Second)
	for {
		res, raw = durableHTTPRequest(t, server.Client(), server.URL+"/v1/walkthroughs/"+original.ID, "GET", "", nil)
		job := checkDurableHTTPProof(t, res, raw)
		if job.State == "ready" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not ready before restart")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ready := append([]byte(nil), raw...)
	cfg := offlineAdmissionConfig{LedgerPath: f.ledgerPath, ArtifactPath: f.artifactPath, ControlPath: f.path, LedgerLimits: generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, Engine: o.workers.engine.cfg, Acquisition: o.adapter.limits, Admission: o.runtime.policy.limits, Visibility: githubclient.DefaultVisibilityLimits(), MaxJobs: 8, QueueTimeout: 30 * time.Second, SourcePolicySHA256: strings.Repeat("a", 64), OperatorRevision: "offline-v1"}
	server.Close()
	if err := o.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	reopened, err := openOfflineWorkerOwner(context.Background(), offlineWorkerConfig{Admission: cfg, Workers: 1}, source, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected provider replay")
	})}))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(context.Background())
	after := durableHTTPServer(t, reopened, "operator:test", 0)
	res, raw = durableHTTPRequest(t, after.Client(), after.URL+"/v1/repos/Owner/Repo/walkthrough", "POST", "{}", []string{key})
	restored := checkDurableHTTPProof(t, res, raw)
	if res.StatusCode != 200 || restored.ID != original.ID || !bytes.Equal(raw, ready) || calls.Load() != 2 {
		t.Fatal("restart changed accepted receipt or replayed paid work")
	}
	s := reopened.runtime.owner.store
	s.mu.Lock()
	i := reopened.runtime.intentLocked(original.ID)
	expired := i.RetryUntil.Add(time.Hour)
	reopened.runtime.now = func() time.Time { return expired }
	s.unlockControl()
	source.mu.Lock()
	metadata, trees, reads := source.metadata, source.trees, len(source.reads)
	source.mu.Unlock()
	res, raw = durableHTTPRequest(t, after.Client(), after.URL+"/v1/repos/Owner/Repo/walkthrough", "POST", "{}", []string{key})
	terminal := checkDurableHTTPProof(t, res, raw)
	if res.StatusCode != 200 || terminal.ID != original.ID || terminal.State != "unavailable" || terminal.Preview != nil || terminal.ReasonCode != "receipt_expired" || terminal.UnavailabilityKind != "terminal" || calls.Load() != 2 {
		t.Fatalf("expired replay: %d %+v", res.StatusCode, terminal)
	}
	source.mu.Lock()
	defer source.mu.Unlock()
	if source.metadata != metadata || source.trees != trees || len(source.reads) != reads {
		t.Fatal("expired original key reacquired source")
	}
}

func TestDurableHTTPCallerOccupancyDoesNotInventRetryHorizon(t *testing.T) {
	_, source, draft, review := engineInvestigation(t)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	calls := new(atomic.Int64)
	o, _ := workerFixture(t, source, func(c *offlineAdmissionConfig) { c.Admission.ActivePerCaller = 1 }, func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	})
	server := durableHTTPServer(t, o, "operator:test", 0)
	url := server.URL + "/v1/repos/Owner/Repo/walkthrough"
	res, raw := durableHTTPRequest(t, server.Client(), url, "POST", "{}", []string{fmt.Sprintf("caller-action-%016d", 1)})
	checkDurableHTTPProof(t, res, raw)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("writer not dispatched")
	}
	res, raw = durableHTTPRequest(t, server.Client(), url, "POST", "{}", []string{fmt.Sprintf("caller-action-%016d", 2)})
	if res.StatusCode != 503 || res.Header.Get("Retry-After") != "" {
		t.Fatalf("unknown physical wait advertised as timed quota: %d %v %s", res.StatusCode, res.Header, raw)
	}
	unblock()
}
