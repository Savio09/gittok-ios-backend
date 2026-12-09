package githubclient

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

type visibilityReaderFunc func(context.Context, string, string) (Repo, error)

func (f visibilityReaderFunc) GetRepo(ctx context.Context, owner, name string) (Repo, error) {
	return f(ctx, owner, name)
}
func publicVisibilityRepo() Repo { return Repo{ID: 12, Owner: "owner", Name: "project", Public: true} }
func visibilityExpected() VisibilityIdentity {
	return VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "project"}
}
func waitVisibilityCounts(t *testing.T, g *VisibilityGate, active, waiters int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		g.mu.Lock()
		a, w := g.active, g.waiters
		g.mu.Unlock()
		if a == active && w == waiters {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("active/waiters %d/%d wanted %d/%d", a, w, active, waiters)
		}
		runtime.Gosched()
	}
}
func TestVisibilityTwentyOverlappingChecksShareOnlyCurrentProbe(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(ctx context.Context, _, _ string) (Repo, error) {
		calls.Add(1)
		if scheduleClass(ctx) != 1 {
			t.Error("visibility probe lost polling priority")
		}
		budget := requestBudget(ctx)
		if budget == nil || budget.remaining != 4 || budget.responseBytes != 1<<20 {
			t.Error("probe did not own fixed budget")
		}
		<-release
		return publicVisibilityRepo(), nil
	}), DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 20)
	for range 20 {
		go func() { results <- g.checkForTest(context.Background(), visibilityExpected()) }()
	}
	waitVisibilityCounts(t, g, 1, 20)
	close(release)
	for range 20 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatal("overlap amplified provider probes")
	}
	if err := g.checkForTest(context.Background(), visibilityExpected()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatal("sequential request reused a positive visibility result")
	}
	waitVisibilityCounts(t, g, 0, 0)
}
func TestVisibilityCancelOneWaiterKeepsOtherProbe(t *testing.T) {
	release := make(chan struct{})
	canceled := make(chan struct{})
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(ctx context.Context, _, _ string) (Repo, error) {
		select {
		case <-ctx.Done():
			close(canceled)
			return Repo{}, ctx.Err()
		case <-release:
			return publicVisibilityRepo(), nil
		}
	}), DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- g.checkForTest(ctx, visibilityExpected()) }()
	go func() { second <- g.checkForTest(context.Background(), visibilityExpected()) }()
	waitVisibilityCounts(t, g, 1, 2)
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	select {
	case <-canceled:
		t.Fatal("one waiter canceled shared probe")
	default:
	}
	close(release)
	if err := <-second; err != nil {
		t.Fatal(err)
	}
}
func TestVisibilityCanceledGenerationCannotRetireNewerProbe(t *testing.T) {
	var calls atomic.Int32
	oldRelease, newRelease := make(chan struct{}), make(chan struct{})
	oldStarted := make(chan struct{})
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(ctx context.Context, _, _ string) (Repo, error) {
		if calls.Add(1) == 1 {
			close(oldStarted)
			<-oldRelease
			return publicVisibilityRepo(), nil
		}
		<-newRelease
		repo := publicVisibilityRepo()
		repo.Public = false
		return repo, nil
	}), DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	old := make(chan error, 1)
	go func() { old <- g.checkForTest(ctx, visibilityExpected()) }()
	waitVisibilityCounts(t, g, 1, 1)
	<-oldStarted
	cancel()
	if err := <-old; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	fresh := make(chan error, 2)
	go func() { fresh <- g.checkForTest(context.Background(), visibilityExpected()) }()
	waitVisibilityCounts(t, g, 2, 1)
	close(oldRelease)
	waitVisibilityCounts(t, g, 1, 1)
	go func() { fresh <- g.checkForTest(context.Background(), visibilityExpected()) }()
	waitVisibilityCounts(t, g, 1, 2)
	close(newRelease)
	for range 2 {
		if err := <-fresh; !errors.Is(err, ErrVisibilityChanged) {
			t.Fatalf("stale public generation escaped: %v", err)
		}
	}
	if calls.Load() != 2 {
		t.Fatal("retired completion removed or duplicated newer flight")
	}
}
func TestVisibilityAllWaitersCancelSharedContextAndBoundRetiredWork(t *testing.T) {
	canceled, release := make(chan struct{}), make(chan struct{})
	limits := DefaultVisibilityLimits()
	limits.MaxActive = 1
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(ctx context.Context, _, _ string) (Repo, error) {
		<-ctx.Done()
		close(canceled)
		<-release
		return publicVisibilityRepo(), nil
	}), limits, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- g.checkForTest(ctx, visibilityExpected()) }()
	waitVisibilityCounts(t, g, 1, 1)
	cancel()
	<-done
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("last waiter did not cancel probe")
	}
	if err := g.checkForTest(context.Background(), VisibilityIdentity{RepoID: 13, Owner: "owner", Name: "other"}); !errors.Is(err, ErrVisibilityBusy) {
		t.Fatal("retired work bypassed active bound", err)
	}
	close(release)
	waitVisibilityCounts(t, g, 0, 0)
}
func TestVisibilityIdentityFailuresAndProviderErrorsNeverAuthorize(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(*Repo)
		failure error
	}{
		{"private", func(r *Repo) { r.Public = false }, nil},
		{"reused slug", func(r *Repo) { r.ID++ }, nil},
		{"renamed", func(r *Repo) { r.Name = "renamed" }, nil},
		{"transferred", func(r *Repo) { r.Owner = "other" }, nil},
		{"provider failure", nil, ErrRateLimited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := publicVisibilityRepo()
			if tc.mutate != nil {
				tc.mutate(&repo)
			}
			g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) { return repo, tc.failure }), DefaultVisibilityLimits(), nil)
			if err != nil {
				t.Fatal(err)
			}
			err = g.checkForTest(context.Background(), visibilityExpected())
			if tc.failure != nil {
				if !errors.Is(err, tc.failure) {
					t.Fatal(err)
				}
			} else if !errors.Is(err, ErrVisibilityChanged) {
				t.Fatal(err)
			}
		})
	}
}
func TestVisibilityBoundsDistinctKeysAndWaiters(t *testing.T) {
	release := make(chan struct{})
	limits := DefaultVisibilityLimits()
	limits.MaxActive = 1
	limits.MaxWaiters = 2
	limits.MaxPerKey = 2
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) { <-release; return publicVisibilityRepo(), nil }), limits, nil)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- g.checkForTest(context.Background(), visibilityExpected()) }()
	}
	waitVisibilityCounts(t, g, 1, 2)
	for i := range 1000 {
		if err := g.checkForTest(context.Background(), VisibilityIdentity{RepoID: int64(i + 1), Owner: "owner", Name: "other"}); !errors.Is(err, ErrVisibilityBusy) {
			t.Fatal("unique key storm exceeded bounds", err)
		}
	}
	if err := g.checkForTest(context.Background(), visibilityExpected()); !errors.Is(err, ErrVisibilityBusy) {
		t.Fatal("per-key waiter cap bypassed", err)
	}
	close(release)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	waitVisibilityCounts(t, g, 0, 0)
}
func TestVisibilityServiceCancellationAndDeadlineEndWaiters(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		t.Run(map[bool]string{false: "shutdown", true: "deadline"}[deadline], func(t *testing.T) {
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			limits := DefaultVisibilityLimits()
			if deadline {
				limits.Deadline = 20 * time.Millisecond
			}
			release := make(chan struct{})
			defer close(release)
			g, err := NewVisibilityGate(parent, visibilityReaderFunc(func(context.Context, string, string) (Repo, error) { <-release; return publicVisibilityRepo(), nil }), limits, nil)
			if err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			go func() { result <- g.checkForTest(context.Background(), visibilityExpected()) }()
			waitVisibilityCounts(t, g, 1, 1)
			if !deadline {
				cancel()
			}
			select {
			case err := <-result:
				expected := context.Canceled
				if deadline {
					expected = context.DeadlineExceeded
				}
				if !errors.Is(err, expected) {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("service-owned deadline/cancellation did not end waiter")
			}
		})
	}
}

func (g *VisibilityGate) checkForTest(ctx context.Context, identity VisibilityIdentity) error {
	permit, err := g.Acquire(ctx, identity)
	if err != nil {
		return err
	}
	defer permit.Close()
	return permit.Publish(func() error { return nil })
}

func TestVisibilityPermitFencesFailedCheckAcrossReceipts(t *testing.T) {
	var calls atomic.Int32
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
		repo := publicVisibilityRepo()
		if calls.Add(1) == 2 {
			repo.Public = false
		}
		return repo, nil
	}), DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	older, err := g.Acquire(context.Background(), visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	defer older.Close()
	if _, err := g.Acquire(context.Background(), visibilityExpected()); !errors.Is(err, ErrVisibilityChanged) {
		t.Fatal(err)
	}
	called := false
	if err := older.Publish(func() error { called = true; return nil }); !errors.Is(err, ErrVisibilitySuperseded) || called {
		t.Fatal("older successful observation published after newer failure")
	}
	if err := g.checkForTest(context.Background(), visibilityExpected()); err != nil {
		t.Fatal("fresh public recovery failed", err)
	}
	if calls.Load() != 3 {
		t.Fatal("publication state became a positive or negative TTL cache")
	}
}
func TestVisibilityFailureFencesOlderFlightAcrossCanonicalRename(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(_ context.Context, _ string, name string) (Repo, error) {
		repo := publicVisibilityRepo()
		repo.Name = name
		if name == "project" {
			close(started)
			<-release
		} else {
			repo.Public = false
		}
		return repo, nil
	}), DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	older := make(chan error, 1)
	go func() { older <- g.checkForTest(context.Background(), visibilityExpected()) }()
	<-started
	renamed := visibilityExpected()
	renamed.Name = "new-project"
	if _, err := g.Acquire(context.Background(), renamed); !errors.Is(err, ErrVisibilityChanged) {
		t.Fatal(err)
	}
	close(release)
	if err := <-older; !errors.Is(err, ErrVisibilitySuperseded) {
		t.Fatalf("older slug gained a fresh epoch after failure: %v", err)
	}
}
func TestVisibilityPermitKeepsBoundedEpochStateUntilReleased(t *testing.T) {
	limits := DefaultVisibilityLimits()
	limits.MaxActive = 1
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) { return publicVisibilityRepo(), nil }), limits, nil)
	if err != nil {
		t.Fatal(err)
	}
	older, err := g.Acquire(context.Background(), visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 1000 {
		if _, err := g.Acquire(context.Background(), VisibilityIdentity{RepoID: int64(i + 100), Owner: "owner", Name: "other"}); !errors.Is(err, ErrVisibilityBusy) {
			t.Fatal("permit epoch evicted by key storm", err)
		}
	}
	older.Close()
	fresh, err := g.Acquire(context.Background(), visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if err := older.Publish(func() error { t.Fatal("released permit republished after entry recreation"); return nil }); !errors.Is(err, ErrVisibilitySuperseded) {
		t.Fatal(err)
	}
	if err := fresh.Publish(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Publish(func() error { t.Fatal("permit reused without fresh visibility"); return nil }); !errors.Is(err, ErrVisibilitySuperseded) {
		t.Fatal(err)
	}
}

func TestVisibilitySharedDeadlineFencesEarlierPermit(t *testing.T) {
	limits := DefaultVisibilityLimits()
	limits.Deadline = 20 * time.Millisecond
	release := make(chan struct{})
	defer close(release)
	var calls atomic.Int32
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
		if calls.Add(1) > 1 {
			<-release
		}
		return publicVisibilityRepo(), nil
	}), limits, nil)
	if err != nil {
		t.Fatal(err)
	}
	older, err := g.Acquire(context.Background(), visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	defer older.Close()
	if _, err := g.Acquire(context.Background(), visibilityExpected()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("shared deadline did not withhold newer check", err)
	}
	if err := older.Publish(func() error { t.Fatal("older permit survived newer probe deadline"); return nil }); !errors.Is(err, ErrVisibilitySuperseded) {
		t.Fatal(err)
	}
}
func TestVisibilityClosedOrCanceledPermitCannotPublish(t *testing.T) {
	for _, closeGate := range []bool{false, true} {
		t.Run(map[bool]string{false: "caller cancellation", true: "gate close"}[closeGate], func(t *testing.T) {
			g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) { return publicVisibilityRepo(), nil }), DefaultVisibilityLimits(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			permit, err := g.Acquire(ctx, visibilityExpected())
			if err != nil {
				t.Fatal(err)
			}
			if closeGate {
				g.Close()
			} else {
				cancel()
			}
			if err := permit.Publish(func() error { t.Fatal("canceled publication executed"); return nil }); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			permit.Close()
			if stats := g.Stats(); stats.Leases != 0 || stats.Keys != 0 {
				t.Fatal("released permit retained state", stats)
			}
		})
	}
}
func TestVisibilityInvalidConfigurationAndIdentityDoNotDispatch(t *testing.T) {
	reader := visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
		t.Fatal("invalid input reached provider")
		return Repo{}, nil
	})
	for _, limits := range []VisibilityLimits{{}, {MaxActive: 1, MaxWaiters: 1, MaxPerKey: 2, Deadline: time.Second}} {
		if _, err := NewVisibilityGate(context.Background(), reader, limits, nil); err == nil {
			t.Fatal("invalid limits accepted")
		}
	}
	g, err := NewVisibilityGate(context.Background(), reader, DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []VisibilityIdentity{{RepoID: 0, Owner: "owner", Name: "project"}, {RepoID: 12, Owner: "", Name: "project"}, {RepoID: 12, Owner: "owner", Name: "project/other"}} {
		if _, err := g.Acquire(context.Background(), id); !errors.Is(err, ErrVisibilityChanged) {
			t.Fatal(err)
		}
	}
}

func TestVisibilityPermanentFailureCommitsRevocationBeforeFreshPublication(t *testing.T) {
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	var committed atomic.Bool
	var g *VisibilityGate
	var err error
	g, err = NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
		repo := publicVisibilityRepo()
		if calls.Add(1) == 1 {
			repo.Public = false
		} else if !committed.Load() {
			t.Error("fresh visibility dispatched before revocation committed")
		}
		return repo, nil
	}), DefaultVisibilityLimits(), func(id int64) error {
		if id != 12 {
			t.Error("wrong revocation identity")
		}
		if g.mu.TryLock() {
			g.mu.Unlock()
			t.Error("revocation callback did not exclude fresh publication")
		}
		close(entered)
		<-release
		committed.Store(true)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	first := make(chan error, 1)
	go func() { first <- g.checkForTest(context.Background(), visibilityExpected()) }()
	<-entered
	fresh := make(chan error, 1)
	started := make(chan struct{})
	go func() { close(started); fresh <- g.checkForTest(context.Background(), visibilityExpected()) }()
	<-started
	close(release)
	if err := <-first; !errors.Is(err, ErrVisibilityChanged) {
		t.Fatal(err)
	}
	if err := <-fresh; err != nil {
		t.Fatal(err)
	}
}
func TestVisibilityRetiredFailureCannotInvalidateNewGeneration(t *testing.T) {
	var calls, revocations atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
		repo := publicVisibilityRepo()
		if calls.Add(1) == 1 {
			close(entered)
			<-release
			repo.Public = false
		}
		return repo, nil
	}), DefaultVisibilityLimits(), func(int64) error { revocations.Add(1); return nil })
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	older := make(chan error, 1)
	go func() { older <- g.checkForTest(ctx, visibilityExpected()) }()
	<-entered
	cancel()
	<-older
	fresh, err := g.Acquire(context.Background(), visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	close(release)
	waitVisibilityCounts(t, g, 0, 1)
	if revocations.Load() != 0 {
		t.Fatal("retired private response revoked a newer generation")
	}
	if err := fresh.Publish(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestVisibilityPublicationGenerationStartsPositive(t *testing.T) {
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) { return publicVisibilityRepo(), nil }), DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	permit, err := g.Acquire(context.Background(), visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Close()
	if permit.lease.epoch != 1 {
		t.Fatalf("initial visibility generation=%d, wanted1", permit.lease.epoch)
	}
	if err := permit.Publish(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}
