package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func cacheRecords(t *testing.T, logs *diagnosticSourceLog) []string {
	t.Helper()
	logs.Lock()
	text := logs.String()
	logs.Unlock()
	var events []string
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		if line == "" {
			continue
		}
		var r map[string]any
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		if r["msg"] != "preview_cache_lookup" {
			t.Fatalf("unexpected event: %v", r)
		}
		for k := range r {
			if k != "time" && k != "level" && k != "msg" && k != "phase" && k != "result" {
				t.Fatalf("unapproved field: %s", k)
			}
		}
		phase, ok := r["phase"].(string)
		if !ok || phase != "request" && phase != "work" {
			t.Fatalf("invalid phase: %v", r)
		}
		result, ok := r["result"].(string)
		if !ok || result != "hit" && result != "miss" {
			t.Fatalf("invalid result: %v", r)
		}
		events = append(events, phase+"/"+result)
	}
	return events
}

func TestCacheDiagnosticsCountActualLookupsWithoutChangingPreview(t *testing.T) {
	gh := &countingGitHub{repo: publicMeta()}
	s := cachedService(t, gh, &fakeClock{time.Now()})
	var logs diagnosticSourceLog
	s.UseCacheDiagnostics(slog.New(slog.NewJSONHandler(&logs, nil)))
	ctx := context.WithValue(context.Background(), struct{}{}, "PRIVATE_CALLER")
	first, err := s.Preview(ctx, "o", "r")
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Preview(ctx, "o", "r")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first, second) || gh.trees != 1 || gh.refs != 1 || gh.contentsN != 1 {
		t.Fatal("cache behavior changed")
	}
	if got, want := cacheRecords(t, &logs), []string{"request/miss", "work/miss", "request/hit"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events: %v, want %v", got, want)
	}
	gh.set(func(g *countingGitHub) { g.repo.Public = false })
	if _, err := s.Preview(ctx, "o", "r"); err == nil {
		t.Fatal("private source served")
	}
	if got := cacheRecords(t, &logs); len(got) != 3 {
		t.Fatalf("visibility failure read cache: %v", got)
	}
	s.UseCacheDiagnostics(nil) // no concurrent users in this test
	gh.set(func(g *countingGitHub) { g.repo.Public = true })
	if _, err := s.Preview(ctx, "o", "r"); err != nil {
		t.Fatal(err)
	}
	if got := cacheRecords(t, &logs); len(got) != 3 {
		t.Fatal("nil sink emitted")
	}
}

func TestCacheDiagnosticsDistinguishJoinedRequestsFromPhysicalWork(t *testing.T) {
	h := newHarness(t, wideLimits())
	var logs diagnosticSourceLog
	h.s.UseCacheDiagnostics(slog.New(slog.NewJSONHandler(&logs, nil)))
	outs := []chan outcome{}
	for range 5 {
		outs = append(outs, h.start(context.Background(), "r1"))
	}
	for range 5 {
		select {
		case <-h.joined:
		case <-time.After(3 * time.Second):
			t.Fatal("join stalled")
		}
	}
	close(h.gh.release)
	for _, out := range outs {
		if got := <-out; got.err != nil {
			t.Fatal(got.err)
		}
	}
	counts := map[string]int{}
	for _, event := range cacheRecords(t, &logs) {
		counts[event]++
	}
	if !reflect.DeepEqual(counts, map[string]int{"request/miss": 5, "work/miss": 1}) || h.gh.trees.Load() != 1 {
		t.Fatalf("wrong shared counts: %v", counts)
	}
}

// The callback receives only a fresh background context, never the caller's
// baggage. It blocks one chosen boundary so cancellation is deterministic.
type cacheGateHandler struct {
	slog.Handler
	phase            string
	entered, release chan struct{}
	once             sync.Once
	inherited        atomic.Bool
}

func (h *cacheGateHandler) Handle(ctx context.Context, r slog.Record) error {
	if ctx.Value(cacheContextKey{}) != nil {
		h.inherited.Store(true)
	}
	phase := ""
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "phase" {
			phase = a.Value.String()
		}
		return true
	})
	if phase == h.phase {
		h.once.Do(func() { close(h.entered); <-h.release })
	}
	return h.Handler.Handle(ctx, r)
}

type cacheContextKey struct{}

func TestCacheDiagnosticsCancellationRetainsOwnershipUntilSinkReturns(t *testing.T) {
	for _, phase := range []string{"request", "work"} {
		t.Run(phase, func(t *testing.T) {
			h := newHarness(t, AdmissionLimits{MaxActive: 1, MaxPerKey: 1, MaxWaiters: 1, Deadline: time.Minute})
			var logs diagnosticSourceLog
			gate := &cacheGateHandler{Handler: slog.NewJSONHandler(&logs, nil), phase: phase, entered: make(chan struct{}), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(gate.release) })
			defer release()
			h.s.UseCacheDiagnostics(slog.New(gate))
			finished := make(chan struct{}, 1)
			h.s.flights.onDone = func(CacheKey, uint64) { finished <- struct{}{} }
			ctx, cancel := context.WithCancel(context.WithValue(context.Background(), cacheContextKey{}, "PRIVATE_CALLER"))
			defer cancel()
			first := h.start(ctx, "r1")
			select {
			case <-gate.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("sink never reached")
			}
			// Cache Get can still take its own lock while the sink is blocked.
			unlocked := make(chan struct{})
			go func() { h.s.cache.Get(key(1, "r1")); close(unlocked) }()
			select {
			case <-unlocked:
			case <-time.After(3 * time.Second):
				t.Fatal("sink held cache mutex")
			}
			cancel()
			if phase == "work" {
				select {
				case got := <-first:
					if !errors.Is(got.err, context.Canceled) {
						t.Fatal(got.err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("cancelled waiter stuck behind sink")
				}
			}
			second := h.start(context.Background(), "r2")
			select {
			case got := <-second:
				if got.err != ErrOverloaded {
					t.Fatalf("ownership released early: %v", got.err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("sink held admission mutex")
			}
			release()
			if phase == "request" {
				select {
				case got := <-first:
					if !errors.Is(got.err, context.Canceled) {
						t.Fatal(got.err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("request did not finish")
				}
			} else {
				select {
				case <-finished:
				case <-time.After(3 * time.Second):
					t.Fatal("physical owner did not finish")
				}
			}
			if h.gh.trees.Load() != 0 {
				t.Fatal("cancelled owner acquired source")
			}
			if gate.inherited.Load() {
				t.Fatal("caller context reached diagnostic sink")
			}
			h.s.flights.mu.Lock()
			active, waiters, requests, generation := h.s.flights.active, h.s.flights.waiters, h.s.flights.requests, h.s.flights.gen
			h.s.flights.mu.Unlock()
			if phase == "request" {
				if generation != 0 {
					t.Fatalf("cancelled caller created generation %d", generation)
				}
				if events := cacheRecords(t, &logs); !reflect.DeepEqual(events, []string{"request/miss"}) {
					t.Fatalf("cancelled caller started work: %v", events)
				}
			}
			if active != 0 || waiters != 0 || requests != 0 {
				t.Fatalf("ownership leaked %d/%d/%d", active, waiters, requests)
			}
		})
	}
}

func TestCacheDiagnosticsSecondLookupHitKeepsOriginalCapture(t *testing.T) {
	h, s := gatedServer(t)
	s.UseAdmission(wideLimits())
	var logs diagnosticSourceLog
	s.UseCacheDiagnostics(slog.New(slog.NewJSONHandler(&logs, nil)))
	missed, proceed := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(proceed) })
	defer release()
	var misses atomic.Int32
	s.afterCacheMiss = func() {
		if misses.Add(1) == 2 {
			close(missed)
			<-proceed
		}
	}
	first := startPreview(s)
	<-h.treeStarted
	second := startPreview(s)
	<-missed
	close(h.treeRelease)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(s.cache.(*PreviewCache).dir, key(7, "r").file())
	storedBefore, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	before, ok := s.cache.Get(key(7, "r"))
	if !ok {
		t.Fatal("first capture missing")
	}
	release()
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	storedAfter, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(storedBefore) != string(storedAfter) {
		t.Fatal("second hit rewrote cache capture or expiry")
	}
	after, ok := s.cache.Get(key(7, "r"))
	if !ok || !reflect.DeepEqual(before, after) || h.trees.Load() != 1 || h.refs.Load() != 1 {
		t.Fatal("second hit changed original capture or reacquired")
	}
	counts := map[string]int{}
	for _, event := range cacheRecords(t, &logs) {
		counts[event]++
	}
	if !reflect.DeepEqual(counts, map[string]int{"request/miss": 2, "work/miss": 1, "work/hit": 1}) {
		t.Fatalf("wrong delayed hit counts %v", counts)
	}
}

func TestCacheDiagnosticsWithoutCacheHasNoLookupEvents(t *testing.T) {
	gh := &countingGitHub{repo: publicMeta()}
	s := NewService(gh)
	var logs diagnosticSourceLog
	s.UseCacheDiagnostics(slog.New(slog.NewJSONHandler(&logs, nil)))
	if _, err := s.Preview(context.Background(), "o", "r"); err != nil {
		t.Fatal(err)
	}
	if got := cacheRecords(t, &logs); len(got) != 0 {
		t.Fatalf("invented lookup %v", got)
	}
}
