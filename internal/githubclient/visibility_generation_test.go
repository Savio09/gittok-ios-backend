package githubclient

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestVisibilityEpochOverflowNeverWrapsOrRenewsPermission(t *testing.T) {
	var calls atomic.Int32
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
		if calls.Add(1) == 2 {
			return Repo{}, ErrRateLimited
		}
		return publicVisibilityRepo(), nil
	}), DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	permit, err := g.Acquire(context.Background(), visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Close()
	g.mu.Lock()
	entry := g.entries[visibilityExpected().RepoID]
	entry.epoch = math.MaxUint64
	g.mu.Unlock()
	if _, err := g.Acquire(context.Background(), visibilityExpected()); err == nil {
		t.Fatalf("failed observation: %v", err)
	}
	g.mu.Lock()
	epoch, closed := entry.epoch, g.closed
	g.mu.Unlock()
	if epoch != math.MaxUint64 || !closed {
		t.Fatalf("overflow wrapped epoch or kept admission open: epoch=%d closed=%v", epoch, closed)
	}
	if err := permit.Publish(func() error { t.Fatal("overflow authorized old permit"); return nil }); err == nil {
		t.Fatal("old permit remained valid")
	}
	if fresh, err := g.Acquire(context.Background(), visibilityExpected()); err == nil {
		fresh.Close()
		t.Fatal("overflow authorized a fresh permit")
	}
	if calls.Load() != 2 {
		t.Fatal("overflow dispatched another request")
	}
}

func TestVisibilityCloseAtMaximumEpochDoesNotWrap(t *testing.T) {
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) { return publicVisibilityRepo(), nil }), DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	permit, err := g.Acquire(context.Background(), visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Close()
	g.mu.Lock()
	permit.lease.entry.epoch = math.MaxUint64
	g.mu.Unlock()
	g.Close()
	if permit.lease.entry.epoch != math.MaxUint64 {
		t.Fatal("shutdown wrapped repository epoch")
	}
	if err := permit.Publish(func() error { t.Fatal("closed gate published"); return nil }); err == nil {
		t.Fatal("shutdown left permission")
	}
}

func TestVisibilityEntryIncarnationSurvivesEviction(t *testing.T) {
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) { return publicVisibilityRepo(), nil }), DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	old, err := g.Acquire(context.Background(), visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	oldIncarnation, oldEpoch := old.lease.entryIncarnation, old.lease.epoch
	old.Close()
	if stats := g.Stats(); stats.Keys != 0 {
		t.Fatal("released entry was not evicted")
	}
	fresh, err := g.Acquire(context.Background(), visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if oldIncarnation == 0 || fresh.lease.entryIncarnation <= oldIncarnation || fresh.lease.epoch != oldEpoch {
		t.Fatal("recreated epoch did not receive a new incarnation")
	}
	// Even when the numeric ID, current entry pointer and epoch match, an old
	// incarnation cannot be rebound to the current entry to authorize publish.
	staleLease := *fresh.lease
	stale := VisibilityPermit{lease: &staleLease}
	stale.lease.entryIncarnation = oldIncarnation
	if err := stale.Publish(func() error { t.Fatal("old incarnation authorized recreated entry"); return nil }); err == nil {
		t.Fatal("old incarnation accepted")
	}
	if err := fresh.Publish(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestVisibilityGateGenerationCannotAuthorizeAnotherGate(t *testing.T) {
	reader := visibilityReaderFunc(func(context.Context, string, string) (Repo, error) { return publicVisibilityRepo(), nil })
	first, err := NewVisibilityGate(context.Background(), reader, DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := NewVisibilityGate(context.Background(), reader, DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if first.generation == [16]byte{} || first.generation == second.generation {
		t.Fatal("gate generation missing or reused")
	}
	permit, err := second.Acquire(context.Background(), visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Close()
	staleLease := *permit.lease
	stale := VisibilityPermit{lease: &staleLease}
	stale.lease.generation = first.generation
	if err := stale.Publish(func() error { t.Fatal("foreign generation authorized publish"); return nil }); err == nil {
		t.Fatal("foreign generation accepted")
	}
	if err := permit.Publish(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestVisibilityEntrySequenceExhaustionRetainsPhysicalWork(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
		calls.Add(1)
		close(started)
		<-release
		return publicVisibilityRepo(), nil
	}), DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	done := make(chan error, 1)
	go func() { _, err := g.Acquire(context.Background(), visibilityExpected()); done <- err }()
	<-started
	g.mu.Lock()
	g.entrySequence = math.MaxUint64
	g.mu.Unlock()
	other := visibilityExpected()
	other.RepoID++
	if p, err := g.Acquire(context.Background(), other); err == nil {
		p.Close()
		t.Fatal("exhausted incarnation allocated an entry")
	}
	if err := <-done; err == nil {
		t.Fatal("overflow retained active permission")
	}
	if stats := g.Stats(); stats.Active != 1 || stats.Leases != 0 || stats.Keys != 1 {
		t.Fatalf("overflow pretended to drain physical work: %+v", stats)
	}
	g.mu.Lock()
	sequence := g.entrySequence
	g.mu.Unlock()
	if sequence != math.MaxUint64 || calls.Load() != 1 {
		t.Fatal("sequence wrapped or overflow dispatched")
	}
	close(release)
	waitVisibilityCounts(t, g, 0, 0)
	if stats := g.Stats(); stats.Keys != 0 {
		t.Fatal("actual return retained exhausted entry")
	}
}

func TestVisibilityLastEntryIncarnationIsUsableOnce(t *testing.T) {
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) { return publicVisibilityRepo(), nil }), DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	g.entrySequence = math.MaxUint64 - 1
	last, err := g.Acquire(context.Background(), visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	if last.lease.entryIncarnation != math.MaxUint64 {
		t.Fatal("last incarnation was not allocated exactly")
	}
	if err := last.Publish(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	last.Close()
	if p, err := g.Acquire(context.Background(), visibilityExpected()); err == nil {
		p.Close()
		t.Fatal("eviction replenished exhausted incarnation sequence")
	}
}

func TestVisibilityFailureRevisionSurvivesEntryEviction(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
		if fail.Load() {
			return Repo{}, ErrRateLimited
		}
		return publicVisibilityRepo(), nil
	}), DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	for want := uint64(1); want <= 2; want++ {
		if p, err := g.Acquire(context.Background(), visibilityExpected()); err == nil {
			p.Close()
			t.Fatal("failed poll authorized permission")
		}
		g.mu.Lock()
		revision, keys := g.failureRevision, len(g.entries)
		g.mu.Unlock()
		if revision != want || keys != 0 {
			t.Fatalf("failure revision lost on eviction: %d, keys %d", revision, keys)
		}
	}
	fail.Store(false)
	p, err := g.Acquire(context.Background(), visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := p.Publish(func() error { return nil }); err != nil {
		t.Fatal("past failure poisoned fresh poll", err)
	}
	g.mu.Lock()
	revision := g.failureRevision
	g.mu.Unlock()
	if revision != 2 {
		t.Fatal("success reset or advanced failure revision")
	}
}

func TestVisibilityFailureRevisionOverflowIsAtomic(t *testing.T) {
	var calls, revoked atomic.Int32
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
		if calls.Add(1) == 2 {
			return Repo{}, ErrNotFound
		}
		return publicVisibilityRepo(), nil
	}), DefaultVisibilityLimits(), func(int64) error { revoked.Add(1); return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	older, err := g.Acquire(context.Background(), visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	defer older.Close()
	g.mu.Lock()
	g.failureRevision = math.MaxUint64
	epoch := older.lease.entry.epoch
	g.mu.Unlock()
	if p, err := g.Acquire(context.Background(), visibilityExpected()); err == nil {
		p.Close()
		t.Fatal("overflowing failure authorized permission")
	}
	g.mu.Lock()
	revision, currentEpoch, closed := g.failureRevision, older.lease.entry.epoch, g.closed
	g.mu.Unlock()
	if revision != math.MaxUint64 || currentEpoch != epoch || !closed {
		t.Fatal("overflow wrapped or partially applied fence")
	}
	if revoked.Load() != 1 {
		t.Fatal("overflow discarded the current concrete revocation")
	}
	if err := older.Publish(func() error { t.Fatal("overflow left older permit valid"); return nil }); err == nil {
		t.Fatal("old permit published after overflow")
	}
	if p, err := g.Acquire(context.Background(), visibilityExpected()); err == nil {
		p.Close()
		t.Fatal("failure revision exhaustion reopened admission")
	}
	if calls.Load() != 2 {
		t.Fatal("failed gate dispatched again")
	}
}

func TestVisibilityStaleFlightBindingCannotFenceOrRevoke(t *testing.T) {
	for _, field := range []string{"generation", "incarnation"} {
		t.Run(field, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var revoked atomic.Int32
			g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
				close(started)
				<-release
				return Repo{}, ErrCredentialPolicy
			}), DefaultVisibilityLimits(), func(int64) error { revoked.Add(1); return nil })
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			done := make(chan error, 1)
			go func() { _, err := g.Acquire(context.Background(), visibilityExpected()); done <- err }()
			<-started
			g.mu.Lock()
			entry := g.entries[visibilityExpected().RepoID]
			flight := entry.flights[visibilityExpected()]
			if field == "generation" {
				flight.generation[0] ^= 1
			} else {
				flight.entryIncarnation++
			}
			g.mu.Unlock()
			close(release)
			if err := <-done; err == nil {
				t.Fatal("stale observation authorized permission")
			}
			g.mu.Lock()
			revision, epoch := g.failureRevision, entry.epoch
			g.mu.Unlock()
			if revision != 0 || epoch != 1 || revoked.Load() != 0 {
				t.Fatal("stale binding fenced or revoked current identity")
			}
			if stats := g.Stats(); stats != (VisibilityStats{}) {
				t.Fatalf("stale result retained physical ownership: %+v", stats)
			}
		})
	}
}

func TestVisibilityDeadlineFenceAdvancesFailureRevisionOnce(t *testing.T) {
	limits := DefaultVisibilityLimits()
	limits.Deadline = 20 * time.Millisecond
	release := make(chan struct{})
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
		<-release
		return Repo{}, ErrCredentialPolicy
	}), limits, func(int64) error { t.Error("expired observation revoked repository"); return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if p, err := g.Acquire(context.Background(), visibilityExpected()); err == nil {
		p.Close()
		t.Fatal("expired observation authorized permission")
	}
	g.mu.Lock()
	revision := g.failureRevision
	g.mu.Unlock()
	if revision != 1 {
		t.Fatalf("deadline failure revision=%d, want 1", revision)
	}
	if stats := g.Stats(); stats.Active != 1 {
		t.Fatal("deadline released blocked physical request")
	}
	close(release)
	waitVisibilityCounts(t, g, 0, 0)
	g.mu.Lock()
	revision = g.failureRevision
	g.mu.Unlock()
	if revision != 1 {
		t.Fatal("late return fenced the retired observation again")
	}
}

// run classifies errors only after checking its original context. Pause that
// classification to put shutdown between the context check and the gate lock.
type pausedVisibilityError struct {
	err                 error
	classified, release chan struct{}
	once                sync.Once
}

func (e *pausedVisibilityError) Error() string { return "paused visibility failure" }
func (e *pausedVisibilityError) Is(target error) bool {
	e.once.Do(func() { close(e.classified); <-e.release })
	return errors.Is(e.err, target)
}

func TestVisibilityShutdownWinningResultLockCannotRevoke(t *testing.T) {
	for _, shutdown := range []string{"close", "parent cancellation"} {
		for _, failure := range []error{ErrNotFound, ErrCredentialPolicy} {
			t.Run(shutdown+"/"+failure.Error(), func(t *testing.T) {
				parent, cancel := context.WithCancel(context.Background())
				defer cancel()
				paused := &pausedVisibilityError{err: failure, classified: make(chan struct{}), release: make(chan struct{})}
				var revoked atomic.Int32
				g, err := NewVisibilityGate(parent, visibilityReaderFunc(func(context.Context, string, string) (Repo, error) { return Repo{}, paused }), DefaultVisibilityLimits(), func(int64) error { revoked.Add(1); return nil })
				if err != nil {
					t.Fatal(err)
				}
				defer g.Close()
				// Enroll a physical flight without an Acquire waiter: shutdown
				// cannot make a waiter retire its map entry before run gets the
				// lock, so this schedule isolates result eligibility deterministically.
				ctx, stop := context.WithCancel(g.ctx)
				entry := &visibilityEntry{incarnation: 1, epoch: 1, running: 1, flights: map[VisibilityIdentity]*visibilityFlight{}}
				flight := &visibilityFlight{generation: g.generation, entryIncarnation: 1, entry: entry, identity: visibilityExpected(), ctx: ctx, cancel: stop, done: make(chan struct{}), startEpoch: 1}
				entry.flights[flight.identity] = flight
				g.entries[flight.identity.RepoID] = entry
				g.active, g.entrySequence = 1, 1
				g.polls.Add(1)
				go g.run(flight)
				<-paused.classified
				g.mu.Lock()
				if shutdown == "close" {
					g.closeLocked()
				} else {
					cancel()
				}
				close(paused.release)
				g.mu.Unlock()
				<-flight.done
				if flight.err == nil {
					t.Fatal("retired result authorized permission")
				}
				waitVisibilityCounts(t, g, 0, 0)
				if revoked.Load() != 0 {
					t.Fatal("shutdown won the lock but late concrete result revoked")
				}
			})
		}
	}
}
