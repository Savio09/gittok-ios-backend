package githubclient

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

var ErrScheduledBusy = errors.New("githubclient: shared request capacity unavailable")

// ScheduleError contains only local policy information, never request URLs,
// tokens, provider messages or caller identifiers.
type ScheduleError struct {
	RateLimited bool
	RetryAfter  time.Duration
}

func (e *ScheduleError) Error() string {
	return "githubclient: shared upstream temporarily unavailable"
}
func (e *ScheduleError) Unwrap() error {
	if e.RateLimited {
		return ErrRateLimited
	}
	return ErrScheduledBusy
}
func (e *ScheduleError) RetrySeconds() int {
	seconds := int(e.RetryAfter / time.Second)
	if e.RetryAfter%time.Second > 0 {
		seconds++
	}
	if seconds < 1 {
		return 1
	}
	if seconds > 120 {
		return 120
	}
	return seconds
}

type ScheduleLimits struct {
	MaxActive     int
	MaxPollActive int
	MaxQueued     int
	MaxPollQueued int
	MinInterval   time.Duration
}

func DefaultScheduleLimits() ScheduleLimits {
	return ScheduleLimits{MaxActive: 2, MaxPollActive: 1, MaxQueued: 64, MaxPollQueued: 32, MinInterval: 100 * time.Millisecond}
}
func (l ScheduleLimits) valid() bool {
	return l.MaxActive >= 2 && l.MaxActive <= 16 && l.MaxPollActive >= 1 && l.MaxPollActive < l.MaxActive && l.MaxQueued >= 2 && l.MaxQueued <= 256 && l.MaxPollQueued >= 1 && l.MaxPollQueued < l.MaxQueued && l.MinInterval >= 0 && l.MinInterval <= 10*time.Second
}

type pollContextKey struct{}

// PollContext marks background receipt visibility checks. Ordinary discovery,
// acquisition and explicit start requests retain reserved foreground capacity.
func PollContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, pollContextKey{}, true)
}
func scheduleClass(ctx context.Context) int {
	if poll, _ := ctx.Value(pollContextKey{}).(bool); poll {
		return 1
	}
	return 0
}
func scheduleResource(path string) int {
	if strings.HasPrefix(path, "/search/") {
		return 1
	}
	return 0
}

type scheduleBucket struct {
	remaining int64
	reset     time.Time
	known     bool
}
type scheduleWaiter struct {
	ctx             context.Context
	class, resource int
	ready           chan struct{}
	lease           *scheduleLease
	err             error
}

// Scheduler is shared by clients using the same public GitHub access policy.
// Fixed core/search buckets and bounded queues avoid user-keyed limiter state.
type Scheduler struct {
	mu                        sync.Mutex
	limits                    ScheduleLimits
	now                       func() time.Time
	queues                    [2][]*scheduleWaiter
	active, pollActive        int
	resourceActive            [2]int
	foregroundStreak          int
	buckets                   [2]scheduleBucket
	secondaryUntil, nextStart time.Time
	timer                     *time.Timer
	closed                    bool
}

func NewScheduler(limits ScheduleLimits) (*Scheduler, error) {
	if !limits.valid() {
		return nil, errors.New("githubclient: invalid scheduling limits")
	}
	return &Scheduler{limits: limits, now: time.Now}, nil
}
func WithScheduler(s *Scheduler) Option { return func(c *Client) { c.scheduler = s } }
func (s *Scheduler) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	for i, queue := range s.queues {
		for _, w := range queue {
			w.err = &ScheduleError{RetryAfter: 2 * time.Second}
			close(w.ready)
		}
		s.queues[i] = nil
	}
}
func (s *Scheduler) acquire(ctx context.Context, path string) (*scheduleLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w := &scheduleWaiter{ctx: ctx, class: scheduleClass(ctx), resource: scheduleResource(path), ready: make(chan struct{})}
	s.mu.Lock()
	if err := s.blockedLocked(w.resource); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if len(s.queues[0])+len(s.queues[1]) >= s.limits.MaxQueued || w.class == 1 && len(s.queues[1]) >= s.limits.MaxPollQueued {
		s.mu.Unlock()
		return nil, &ScheduleError{RetryAfter: 2 * time.Second}
	}
	s.queues[w.class] = append(s.queues[w.class], w)
	s.dispatchLocked()
	s.mu.Unlock()
	select {
	case <-w.ready:
		if err := ctx.Err(); err != nil {
			if w.lease != nil {
				w.lease.finish()
			}
			return nil, err
		}
		return w.lease, w.err
	case <-ctx.Done():
		s.mu.Lock()
		if w.lease != nil {
			s.mu.Unlock()
			w.lease.finish()
			return nil, ctx.Err()
		}
		for i, queued := range s.queues[w.class] {
			if queued == w {
				queue := s.queues[w.class]
				copy(queue[i:], queue[i+1:])
				queue[len(queue)-1] = nil
				s.queues[w.class] = queue[:len(queue)-1]
				break
			}
		}
		s.dispatchLocked()
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}
func (s *Scheduler) blockedLocked(resource int) error {
	if s.closed {
		return &ScheduleError{RetryAfter: 2 * time.Second}
	}
	now := s.now()
	until := s.secondaryUntil
	bucket := &s.buckets[resource]
	if bucket.known && !now.Before(bucket.reset) {
		bucket.known = false
	}
	if bucket.known && bucket.remaining <= 0 && bucket.reset.After(until) {
		until = bucket.reset
	}
	if now.Before(until) {
		return &ScheduleError{RateLimited: true, RetryAfter: until.Sub(now)}
	}
	return nil
}
func (s *Scheduler) dispatchLocked() {
	// Rate signals reject queued work immediately instead of holding a goroutine
	// through an arbitrarily long provider cooldown. Individual callers retry.
	for class, queue := range s.queues {
		kept := queue[:0]
		for _, w := range queue {
			err := w.ctx.Err()
			if err == nil {
				err = s.blockedLocked(w.resource)
			}
			if err != nil {
				w.err = err
				close(w.ready)
			} else {
				kept = append(kept, w)
			}
		}
		for i := len(kept); i < len(queue); i++ {
			queue[i] = nil
		}
		s.queues[class] = kept
	}
	for s.active < s.limits.MaxActive {
		foreground := len(s.queues[0]) > 0
		poll := len(s.queues[1]) > 0 && s.pollActive < s.limits.MaxPollActive
		if !foreground && !poll {
			return
		}
		if wait := s.nextStart.Sub(s.now()); wait > 0 {
			if s.timer == nil {
				s.timer = time.AfterFunc(wait, func() {
					s.mu.Lock()
					defer s.mu.Unlock()
					s.timer = nil
					if !s.closed {
						s.dispatchLocked()
					}
				})
			}
			return
		}
		class := 0
		if poll && (!foreground || s.foregroundStreak >= 3) {
			class = 1
			s.foregroundStreak = 0
		} else {
			s.foregroundStreak++
			if s.foregroundStreak > 3 {
				s.foregroundStreak = 3
			}
		}
		w := s.queues[class][0]
		s.queues[class][0] = nil
		s.queues[class] = s.queues[class][1:]
		s.active++
		s.resourceActive[w.resource]++
		if class == 1 {
			s.pollActive++
		}
		if bucket := &s.buckets[w.resource]; bucket.known && bucket.remaining > 0 {
			bucket.remaining--
		}
		s.nextStart = s.now().Add(s.limits.MinInterval)
		w.lease = &scheduleLease{scheduler: s, class: class, resource: w.resource}
		close(w.ready)
		// A reservation can exhaust the remaining allowance before headers arrive.
		// Re-evaluate queued resource bounds before another dispatch.
		for c, q := range s.queues {
			kept := q[:0]
			for _, next := range q {
				if err := s.blockedLocked(next.resource); err != nil {
					next.err = err
					close(next.ready)
				} else {
					kept = append(kept, next)
				}
			}
			for i := len(kept); i < len(q); i++ {
				q[i] = nil
			}
			s.queues[c] = kept
		}
	}
}

type scheduleLease struct {
	scheduler       *Scheduler
	class, resource int
	once            sync.Once
}

func (l *scheduleLease) finish() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		s := l.scheduler
		s.mu.Lock()
		defer s.mu.Unlock()
		s.active--
		s.resourceActive[l.resource]--
		if l.class == 1 {
			s.pollActive--
		}
		if !s.closed {
			s.dispatchLocked()
		}
	})
}

// observe follows GitHub's rate-limit guidance. Primary limits are resource
// specific; secondary throttles apply across this shared credential boundary.
// https://docs.github.com/en/rest/using-the-rest-api/best-practices-for-using-the-rest-api#handle-rate-limit-errors-appropriately
func (s *Scheduler) observe(path string, response *http.Response) {
	if response == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	resource := scheduleResource(path)
	remaining, remainingErr := strconv.ParseInt(response.Header.Get("X-RateLimit-Remaining"), 10, 64)
	resetSeconds, resetErr := strconv.ParseInt(response.Header.Get("X-RateLimit-Reset"), 10, 64)
	reset := time.Unix(resetSeconds, 0)
	if remainingErr == nil && remaining >= 0 {
		bucket := &s.buckets[resource]
		if resetErr != nil {
			// Missing metadata cannot prove a new provider window. Keep a live
			// verified or inferred reset so later responses only lower its allowance.
			if bucket.known && now.Before(bucket.reset) {
				reset = bucket.reset
			} else {
				reset = now.Add(time.Minute)
			}
		}
		if reset.After(now) && (!bucket.known || !reset.Before(bucket.reset)) {
			// In-flight requests may not yet be represented in this response. Keeping
			// the lower allowance for one reset prevents older headers replenishing it.
			conservative := remaining - int64(max(0, s.resourceActive[resource]-1))
			if conservative < 0 {
				conservative = 0
			}
			if !bucket.known || reset.After(bucket.reset) {
				bucket.known = true
				bucket.reset = reset
				bucket.remaining = conservative
			} else if conservative < bucket.remaining {
				bucket.remaining = conservative
			}
		}
	}
	limited := response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusTooManyRequests
	if limited {
		primary := remainingErr == nil && remaining == 0 && resetErr == nil && reset.After(now)
		if !primary || response.Header.Get("Retry-After") != "" {
			until := retryAt(response.Header.Get("Retry-After"), now)
			if until.After(s.secondaryUntil) {
				s.secondaryUntil = until
			}
		}
	}
	if !s.closed {
		s.dispatchLocked()
	}
}
func retryAt(raw string, now time.Time) time.Time {
	if seconds, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil && seconds >= 0 {
		// Saturate duration conversion rather than overflowing an untrusted header.
		if seconds > int64((1<<63-1)/time.Second) {
			return now.Add(time.Duration(1<<63 - 1))
		}
		return now.Add(time.Duration(seconds) * time.Second)
	}
	if at, err := http.ParseTime(raw); err == nil && !at.Before(now) {
		return at
	}
	return now.Add(time.Minute)
}
