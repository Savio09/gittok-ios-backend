package githubclient

import (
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
)

type diagnosticBodyFuncs struct {
	read  func([]byte) (int, error)
	close func() error
}

func (b diagnosticBodyFuncs) Read(p []byte) (int, error) { return b.read(p) }
func (b diagnosticBodyFuncs) Close() error               { return b.close() }
func diagnosticWait(t *testing.T, c <-chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(3 * time.Second):
		t.Fatal("boundary not reached")
	}
}
func diagnosticActive(s *Scheduler) int { s.mu.Lock(); defer s.mu.Unlock(); return s.active }
func diagnosticResponse(t *testing.T, logs *httpDiagnosticLog, s *Scheduler, body io.ReadCloser) *http.Response {
	t.Helper()
	c := New("", WithScheduler(s), WithHTTPDiagnostics(slog.New(slog.NewJSONHandler(logs, nil))), WithHTTPClient(&http.Client{Transport: testBudgetTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: body}, nil
	})}))
	r, err := http.NewRequestWithContext(NewRequestBudget(1, 1024).Context(context.Background()), "GET", "https://PRIVATE.invalid/PRIVATE_PATH", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := c.httpClient.Transport.RoundTrip(r)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestHTTPDiagnosticsCloseWaitsForObservedReadWithoutHoldingIOLock(t *testing.T) {
	var logs httpDiagnosticLog
	s := testScheduler(t)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	reads, closes := atomic.Int32{}, atomic.Int32{}
	body := diagnosticBodyFuncs{read: func(p []byte) (int, error) {
		if reads.Add(1) == 1 {
			close(entered)
			<-release
		}
		return copy(p, "é"), io.EOF
	}, close: func() error { closes.Add(1); return errors.New("PRIVATE_CLOSE") }}
	response := diagnosticResponse(t, &logs, s, body)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 8)
		n, err := response.Body.Read(buf)
		if n != 2 || err != io.EOF {
			t.Error("read changed")
		}
	}()
	diagnosticWait(t, entered)
	if len(httpDiagnosticRecords(t, &logs)) != 0 || diagnosticActive(s) != 1 {
		t.Fatal("blocked Read finalized")
	}
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		if response.Body.Close() == nil {
			t.Error("close error erased")
		}
	}()
	diagnosticWait(t, closeDone)
	if diagnosticActive(s) != 0 || len(httpDiagnosticRecords(t, &logs)) != 0 {
		t.Fatal("Close changed lease release or emitted before active read retired")
	}
	unblock()
	diagnosticWait(t, readDone)
	records := httpDiagnosticRecords(t, &logs)
	if len(records) != 1 || records[0]["body_bytes_read"] != float64(2) || records[0]["close_failed"] != true {
		t.Fatalf("incomplete final aggregate %+v", records)
	}
	_ = response.Body.Close()
	_, _ = response.Body.Read(make([]byte, 8))
	if closes.Load() != 2 || reads.Load() != 2 || len(httpDiagnosticRecords(t, &logs)) != 1 {
		t.Fatal("repeat delegation changed or emitted twice")
	}
}

func TestHTTPDiagnosticsFirstCompletedCloseOwnsOutcome(t *testing.T) {
	var logs httpDiagnosticLog
	s := testScheduler(t)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var closes atomic.Int32
	body := diagnosticBodyFuncs{read: func([]byte) (int, error) { return 0, io.EOF }, close: func() error {
		if closes.Add(1) == 1 {
			close(entered)
			<-release
			return errors.New("PRIVATE_FIRST_CLOSE")
		}
		return nil
	}}
	response := diagnosticResponse(t, &logs, s, body)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if response.Body.Close() == nil {
			t.Error("first invocation lost error")
		}
	}()
	diagnosticWait(t, entered)
	if diagnosticActive(s) != 1 || len(httpDiagnosticRecords(t, &logs)) != 0 {
		t.Fatal("blocked Close released early")
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	records := httpDiagnosticRecords(t, &logs)
	if len(records) != 1 || records[0]["close_failed"] != false || diagnosticActive(s) != 0 {
		t.Fatal("first completed Close not authoritative")
	}
	unblock()
	diagnosticWait(t, done)
	if len(httpDiagnosticRecords(t, &logs)) != 1 || closes.Load() != 2 {
		t.Fatal("later Close changed final observation")
	}
}

type httpDiagnosticHandler struct {
	slog.Handler
	before func(context.Context, slog.Record)
	fail   bool
}

func (h httpDiagnosticHandler) Handle(ctx context.Context, r slog.Record) error {
	h.before(ctx, r)
	err := h.Handler.Handle(ctx, r)
	if h.fail {
		return errors.New("PRIVATE_SINK")
	}
	return err
}
func (h httpDiagnosticHandler) WithAttrs(a []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(a)
	return h
}
func (h httpDiagnosticHandler) WithGroup(g string) slog.Handler {
	h.Handler = h.Handler.WithGroup(g)
	return h
}

func TestHTTPDiagnosticsSinkAfterLeaseReleaseOutsideLocks(t *testing.T) {
	var logs httpDiagnosticLog
	s := testScheduler(t)
	budget := NewRequestBudget(3, 1024)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	logger := slog.New(httpDiagnosticHandler{Handler: slog.NewJSONHandler(&logs, nil), before: func(ctx context.Context, _ slog.Record) {
		if ctx != context.Background() {
			t.Error("domain context reached sink")
		}
		close(entered)
		<-release
	}, fail: true})
	c := New("", WithScheduler(s), WithHTTPDiagnostics(logger), WithHTTPClient(&http.Client{Transport: testBudgetTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}))
	done := make(chan struct{})
	go func() {
		defer close(done)
		var v any
		if err := c.get(budget.Context(context.Background()), "/PRIVATE", &v); err != nil {
			t.Error(err)
		}
	}()
	diagnosticWait(t, entered)
	locks := make(chan struct{})
	go func() {
		defer close(locks)
		s.mu.Lock()
		active := s.active
		s.mu.Unlock()
		budget.mu.Lock()
		budget.mu.Unlock()
		if active != 0 {
			t.Error("sink retained completed lease")
		}
	}()
	diagnosticWait(t, locks)
	select {
	case <-done:
		t.Fatal("sink ownership detached")
	default:
	}
	unblock()
	diagnosticWait(t, done)
	if len(httpDiagnosticRecords(t, &logs)) != 1 {
		t.Fatal("sink error changed observation")
	}
}

func TestHTTPDiagnosticsNoPhysicalObservationBeforeEntry(t *testing.T) {
	for _, scenario := range []string{"cancelled", "budget", "queue-cancel", "scheduler-refused"} {
		t.Run(scenario, func(t *testing.T) {
			var logs httpDiagnosticLog
			s := testScheduler(t)
			budget := NewRequestBudget(1, 1024)
			c := New("", WithScheduler(s), WithHTTPDiagnostics(slog.New(slog.NewJSONHandler(&logs, nil))), WithHTTPClient(&http.Client{Transport: testBudgetTransport(func(*http.Request) (*http.Response, error) {
				t.Error("refused request dispatched")
				return nil, errors.New("PRIVATE")
			})}))
			ctx, cancel := context.WithCancel(budget.Context(context.Background()))
			defer cancel()
			switch scenario {
			case "cancelled":
				cancel()
			case "budget":
				_ = budget.check(true)
			case "scheduler-refused":
				s.Close()
			case "queue-cancel":
				a, _ := s.acquire(context.Background(), "/")
				b, _ := s.acquire(context.Background(), "/")
				defer a.finish()
				defer b.finish()
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, err := c.GetRepo(ctx, "PRIVATE", "PRIVATE")
				if err == nil {
					t.Error("refusal lost")
				}
			}()
			if scenario == "queue-cancel" {
				schedulerQueue(t, s, 1, 0)
				cancel()
			}
			diagnosticWait(t, done)
			if logs.text() != "" {
				t.Fatal("invented physical attempt")
			}
			want := 0
			if scenario == "budget" {
				want = 1
			}
			if budget.AttemptsUsed() != want {
				t.Fatal("changed quota")
			}
		})
	}
}

const diagnosticRepo = `{"id":12,"owner":{"login":"owner"},"name":"project","full_name":"owner/project","private":false,"default_branch":"main"}`

func TestHTTPDiagnosticsSharedVisibilityCountsPhysicalFlightOnce(t *testing.T) {
	for _, cancelAll := range []bool{false, true} {
		t.Run(map[bool]string{false: "one-waiter-cancels", true: "all-waiters-cancel"}[cancelAll], func(t *testing.T) {
			var logs httpDiagnosticLog
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var calls atomic.Int32
			c := New("", WithMaxRetries(0), WithHTTPDiagnostics(slog.New(slog.NewJSONHandler(&logs, nil))), WithHTTPClient(&http.Client{Transport: testBudgetTransport(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				close(entered)
				<-release
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(diagnosticRepo))}, nil
			})}))
			g, err := NewVisibilityGate(context.Background(), c, DefaultVisibilityLimits(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { unblock(); g.WaitPolls() }()
			var cancels []context.CancelFunc
			results := make(chan error, 20)
			for range 20 {
				ctx, cancel := context.WithCancel(context.Background())
				cancels = append(cancels, cancel)
				defer cancel()
				go func() {
					p, err := g.Acquire(ctx, visibilityExpected())
					if p != nil {
						p.Close()
					}
					results <- err
				}()
			}
			diagnosticWait(t, entered)
			waitVisibilityCounts(t, g, 1, 20)
			cancels[0]()
			if err := <-results; !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if cancelAll {
				for _, cancel := range cancels[1:] {
					cancel()
				}
				for range 19 {
					if err := <-results; !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
				}
			}
			if logs.text() != "" || calls.Load() != 1 {
				t.Fatal("waiters counted/emitted ahead of physical return")
			}
			joined := make(chan struct{})
			if cancelAll {
				go func() { g.WaitPolls(); close(joined) }()
				select {
				case <-joined:
					t.Fatal("cancel released physical flight")
				default:
				}
			}
			unblock()
			if cancelAll {
				diagnosticWait(t, joined)
			} else {
				for range 19 {
					if err := <-results; err != nil {
						t.Fatal(err)
					}
				}
				g.WaitPolls()
			}
			if len(httpDiagnosticRecords(t, &logs)) != 1 || calls.Load() != 1 {
				t.Fatal("shared flight multiplied")
			}
		})
	}
}

func TestHTTPDiagnosticsOwnedVisibilityRemainsUnshared(t *testing.T) {
	var logs httpDiagnosticLog
	c := New("", WithHTTPDiagnostics(slog.New(slog.NewJSONHandler(&logs, nil))), WithHTTPClient(&http.Client{Transport: testBudgetTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(diagnosticRepo))}, nil
	})}))
	g, err := NewOwnedVisibilityGate(context.Background(), c, DefaultVisibilityLimits(), func([]int64) (func(), error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	owner := newLookupTestOwner(g)
	if _, err := g.LookupOwned(owner, owner.slug); err != nil {
		t.Fatal(err)
	}
	defer func() {
		owner.mu.Lock()
		owner.returned = true
		release := owner.release
		owner.mu.Unlock()
		release(true)
	}()
	for range 2 {
		p, err := g.CheckOwned(owner, visibilityExpected())
		if err != nil {
			t.Fatal(err)
		}
		p.Close()
	}
	if requestBudget(owner.Context()).AttemptsUsed() != 3 || len(httpDiagnosticRecords(t, &logs)) != 3 {
		t.Fatal("owned fresh checks lost physical identity")
	}
}
