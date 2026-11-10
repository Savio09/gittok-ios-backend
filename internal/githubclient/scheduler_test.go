package githubclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testScheduler(t *testing.T) *Scheduler {
	t.Helper()
	cfg := DefaultScheduleLimits()
	cfg.MinInterval = 0
	s, err := NewScheduler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}
func schedulerQueue(t *testing.T, s *Scheduler, foreground, polls int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		a, b := len(s.queues[0]), len(s.queues[1])
		s.mu.Unlock()
		if a == foreground && b == polls {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("queues=%d,%d wanted=%d,%d", a, b, foreground, polls)
		}
		runtime.Gosched()
	}
}
func TestSchedulerReservesForegroundCapacityAndBoundsPollQueue(t *testing.T) {
	s := testScheduler(t)
	s.limits.MaxQueued = 3
	s.limits.MaxPollQueued = 2
	first, err := s.acquire(PollContext(context.Background()), "/repos/o/r")
	if err != nil {
		t.Fatal(err)
	}
	defer first.finish()
	ctx, cancel := context.WithCancel(PollContext(context.Background()))
	defer cancel()
	results := make(chan error, 2)
	for range 2 {
		go func() {
			lease, err := s.acquire(ctx, "/repos/o/r")
			if lease != nil {
				lease.finish()
			}
			results <- err
		}()
	}
	schedulerQueue(t, s, 0, 2)
	if _, err := s.acquire(ctx, "/repos/o/r"); !errors.Is(err, ErrScheduledBusy) {
		t.Fatalf("poll queue not bounded: %v", err)
	}
	foreground, err := s.acquire(context.Background(), "/search/repositories")
	if err != nil {
		t.Fatalf("polls starved discovery: %v", err)
	}
	foreground.finish()
	cancel()
	for range 2 {
		if err := <-results; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	}
	schedulerQueue(t, s, 0, 0)
}
func TestSchedulerQueuedCancellationDoesNotConsumeRequestBudget(t *testing.T) {
	s := testScheduler(t)
	a, _ := s.acquire(context.Background(), "/repos/o/r")
	defer a.finish()
	b, _ := s.acquire(context.Background(), "/repos/o/r")
	defer b.finish()
	budget := NewRequestBudget(1, 1024)
	var calls atomic.Int32
	c := New("", WithScheduler(s), WithHTTPClient(&http.Client{Transport: testBudgetTransport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(okRepoBody))}, nil
	})}))
	ctx, cancel := context.WithCancel(budget.Context(context.Background()))
	done := make(chan error, 1)
	go func() { _, err := c.GetRepo(ctx, "a", "x"); done <- err }()
	schedulerQueue(t, s, 1, 0)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatal("cancelled queue reached transport")
	}
	if err := budget.check(false); err != nil {
		t.Fatal("queue consumed physical request budget")
	}
}
func TestSchedulerPrimaryBucketsResetAndRejectStaleHeaders(t *testing.T) {
	s := testScheduler(t)
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	reset := now.Add(time.Minute)
	response := func(remaining string, at time.Time) *http.Response {
		return &http.Response{StatusCode: 200, Header: http.Header{"X-Ratelimit-Remaining": []string{remaining}, "X-Ratelimit-Reset": []string{strconv.FormatInt(at.Unix(), 10)}}}
	}
	s.observe("/repos/o/r", response("0", reset))
	if _, err := s.acquire(context.Background(), "/repos/o/r"); !errors.Is(err, ErrRateLimited) {
		t.Fatal("exhausted core budget admitted")
	}
	search, err := s.acquire(context.Background(), "/search/repositories")
	if err != nil {
		t.Fatal("core exhaustion blocked search bucket")
	}
	search.finish()
	s.observe("/repos/o/r", response("20", reset))
	if _, err := s.acquire(context.Background(), "/repos/o/r"); !errors.Is(err, ErrRateLimited) {
		t.Fatal("out-of-order response replenished budget")
	}
	now = reset.Add(time.Second)
	fresh, err := s.acquire(context.Background(), "/repos/o/r")
	if err != nil {
		t.Fatal("reset did not recover", err)
	}
	fresh.finish()
	s.observe("/repos/o/r", response("0", reset))
	fresh, err = s.acquire(context.Background(), "/repos/o/r")
	if err != nil {
		t.Fatal("expired header restored stale cooldown", err)
	}
	fresh.finish()
}
func TestSchedulerSecondaryCooldownSharedAndSafeToReport(t *testing.T) {
	s := testScheduler(t)
	now := time.Now()
	s.now = func() time.Time { return now }
	s.observe("/search/repositories", &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": []string{"180"}}})
	for _, path := range []string{"/search/repositories", "/repos/o/r"} {
		_, err := s.acquire(context.Background(), path)
		var limit *ScheduleError
		if !errors.As(err, &limit) || !errors.Is(err, ErrRateLimited) || limit.RetrySeconds() < 1 || limit.RetrySeconds() > 120 {
			t.Fatalf("unsafe cooldown error %v", err)
		}
	}
	now = now.Add(179 * time.Second)
	if _, err := s.acquire(context.Background(), "/repos/o/r"); !errors.Is(err, ErrRateLimited) {
		t.Fatal("long provider hint truncated internally")
	}
	now = now.Add(time.Second)
	lease, err := s.acquire(context.Background(), "/repos/o/r")
	if err != nil {
		t.Fatal(err)
	}
	lease.finish()
}
func TestSchedulerHoldsSlotUntilBodyClosesAcrossClients(t *testing.T) {
	s := testScheduler(t)
	transport := testBudgetTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(okRepoBody))}, nil
	})
	a := New("", WithScheduler(s), WithHTTPClient(&http.Client{Transport: transport}))
	b := New("", WithScheduler(s), WithHTTPClient(&http.Client{Transport: transport}))
	first, err := a.doOnce(PollContext(context.Background()), "/repos/a/x")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Body.Close()
	ctx, cancel := context.WithCancel(PollContext(context.Background()))
	defer cancel()
	done := make(chan error, 1)
	go func() {
		resp, err := b.doOnce(ctx, "/repos/a/x")
		if resp != nil {
			resp.Body.Close()
		}
		done <- err
	}()
	schedulerQueue(t, s, 0, 1)
	first.Body.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
func TestSchedulerPacesStartsAndCloseReleasesWaiters(t *testing.T) {
	s := testScheduler(t)
	s.limits.MinInterval = 20 * time.Millisecond
	first, _ := s.acquire(context.Background(), "/repos/a/x")
	first.finish()
	start := time.Now()
	second, err := s.acquire(context.Background(), "/repos/a/x")
	if err != nil {
		t.Fatal(err)
	}
	second.finish()
	if time.Since(start) < 10*time.Millisecond {
		t.Fatal("start pacing bypassed")
	}
	third, _ := s.acquire(PollContext(context.Background()), "/repos/a/x")
	defer third.finish()
	done := make(chan error, 1)
	go func() { _, err := s.acquire(PollContext(context.Background()), "/repos/a/x"); done <- err }()
	schedulerQueue(t, s, 0, 1)
	s.Close()
	if err := <-done; !errors.Is(err, ErrScheduledBusy) {
		t.Fatal("close retained waiter", err)
	}
}

func TestSchedulerRateLimitDoesNotRetryAndIsSharedByClients(t *testing.T) {
	s := testScheduler(t)
	var calls atomic.Int32
	transport := testBudgetTransport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": []string{"180"}}, Body: io.NopCloser(strings.NewReader(`{"message":"limited"}`))}, nil
	})
	for range 2 {
		client := New("", WithScheduler(s), WithHTTPClient(&http.Client{Transport: transport}))
		if _, err := client.GetRepo(context.Background(), "a", "x"); !errors.Is(err, ErrRateLimited) {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("shared cooldown dispatched %d attempts", calls.Load())
	}
}
func TestSchedulerBoundedRetryHintCannotOverflow(t *testing.T) {
	s := testScheduler(t)
	s.observe("/repos/o/r", &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": []string{"9223372036854775807"}}})
	_, err := s.acquire(context.Background(), "/repos/o/r")
	var limit *ScheduleError
	if !errors.As(err, &limit) || limit.RetrySeconds() != 120 {
		t.Fatalf("overflowed retry hint: %v", err)
	}
}
func TestSchedulerRejectsInvalidBounds(t *testing.T) {
	for _, cfg := range []ScheduleLimits{{}, {MaxActive: 1, MaxPollActive: 1, MaxQueued: 64, MaxPollQueued: 32}, {MaxActive: 2, MaxPollActive: 2, MaxQueued: 64, MaxPollQueued: 32}} {
		if _, err := NewScheduler(cfg); err == nil {
			t.Fatal("invalid scheduler bounds accepted")
		}
	}
}

func TestSchedulerWeightedQueueDoesNotStarvePolls(t *testing.T) {
	s := testScheduler(t)
	a, _ := s.acquire(context.Background(), "/repos/o/r")
	b, _ := s.acquire(context.Background(), "/repos/o/r")
	foreground := make(chan *scheduleLease, 3)
	poll := make(chan *scheduleLease, 1)
	for range 3 {
		go func() {
			lease, err := s.acquire(context.Background(), "/search/repositories")
			if err != nil {
				t.Error(err)
				return
			}
			foreground <- lease
		}()
	}
	go func() {
		lease, err := s.acquire(PollContext(context.Background()), "/repos/o/r")
		if err != nil {
			t.Error(err)
			return
		}
		poll <- lease
	}()
	schedulerQueue(t, s, 3, 1)
	a.finish()
	first := <-foreground
	b.finish()
	select {
	case lease := <-poll:
		lease.finish()
	case <-time.After(time.Second):
		t.Fatal("foreground queue starved poll")
	}
	first.finish()
	for range 2 {
		(<-foreground).finish()
	}
}
func TestSchedulerRateSignalRejectsAlreadyQueuedWork(t *testing.T) {
	s := testScheduler(t)
	a, _ := s.acquire(context.Background(), "/repos/o/r")
	defer a.finish()
	b, _ := s.acquire(context.Background(), "/repos/o/r")
	defer b.finish()
	done := make(chan error, 1)
	go func() { _, err := s.acquire(context.Background(), "/repos/other/project"); done <- err }()
	schedulerQueue(t, s, 1, 0)
	s.observe("/repos/o/r", &http.Response{StatusCode: 403, Header: http.Header{"X-Ratelimit-Remaining": []string{"0"}, "X-Ratelimit-Reset": []string{strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)}}})
	select {
	case err := <-done:
		if !errors.Is(err, ErrRateLimited) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("cooldown retained queued waiter")
	}
}

func TestSchedulerMalformedResetCannotReplenishOrExtendLiveWindow(t *testing.T) {
	for _, initialReset := range []string{"inferred", "verified"} {
		for _, laterReset := range []string{"", "broken"} {
			t.Run(initialReset+"/"+laterReset, func(t *testing.T) {
				s := testScheduler(t)
				now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
				s.now = func() time.Time { return now }
				originalReset := now.Add(time.Minute)
				first := http.Header{"X-Ratelimit-Remaining": []string{"0"}}
				if initialReset == "verified" {
					first.Set("X-RateLimit-Reset", strconv.FormatInt(originalReset.Unix(), 10))
				}
				s.observe("/repos/o/r", &http.Response{StatusCode: 200, Header: first})
				now = now.Add(10 * time.Second)
				s.observe("/repos/o/r", &http.Response{StatusCode: 200, Header: http.Header{"X-Ratelimit-Remaining": []string{"50"}, "X-Ratelimit-Reset": []string{laterReset}}})
				if lease, err := s.acquire(context.Background(), "/repos/o/r"); !errors.Is(err, ErrRateLimited) {
					if lease != nil {
						lease.finish()
					}
					t.Fatalf("malformed reset replenished exhausted allowance: %v", err)
				}
				s.mu.Lock()
				reset := s.buckets[0].reset
				s.mu.Unlock()
				if !reset.Equal(originalReset) {
					t.Fatal("malformed reset moved the existing window")
				}
				now = originalReset
				lease, err := s.acquire(context.Background(), "/repos/o/r")
				if err != nil {
					t.Fatal("original reset did not release cooldown", err)
				}
				lease.finish()
			})
		}
	}
}
