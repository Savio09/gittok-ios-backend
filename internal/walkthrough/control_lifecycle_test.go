package walkthrough

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func boundedLifecycleClose(t *testing.T, closeOwner func(context.Context) error, unblock func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- closeOwner(ctx) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("blocked Close = %v, want deadline", err)
		}
	case <-time.After(300 * time.Millisecond):
		unblock()
		<-done
		t.Fatal("Close waited for physical teardown past caller deadline")
	}
}

func TestLifecycleCloseBoundsBlockedControlSync(t *testing.T) {
	o, f := offlineAdmissionFixture(t)
	s := o.runtime.owner.store
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var once sync.Once
	s.testHook = func(at controlStorePhase, _ *os.File) error {
		if at == controlBeforeFileSync {
			once.Do(func() { close(entered); <-release })
		}
		return nil
	}
	begun := make(chan struct{})
	go func() {
		_, _ = o.runtime.BeginIntent(intentCaller("operator:test"), "lifecycle-blocked-fsync", "owner", "repo")
		close(begun)
	}()
	<-entered
	boundedLifecycleClose(t, o.Close, unblock)
	if o.runtime.ctx.Err() == nil {
		t.Error("Close did not immediately cancel runtime")
	}
	if next, err := generation.OpenLedger(f.ledgerPath, generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, time.Now); !errors.Is(err, generation.ErrLedgerLocked) {
		if next != nil {
			next.Close()
		}
		t.Fatalf("blocked shutdown released ledger: %v", err)
	}
	unblock()
	<-begun
	if err := o.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestLifecycleCloseBoundsDependencyCloseAndRuntimeJoins(t *testing.T) {
	o, f := offlineAdmissionFixture(t)
	o.artifacts.mu.Lock()
	unblock := sync.OnceFunc(o.artifacts.mu.Unlock)
	defer unblock()
	boundedLifecycleClose(t, o.Close, unblock)
	boundedLifecycleClose(t, o.runtime.Close, unblock)
	if next, err := generation.OpenLedger(f.ledgerPath, generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, time.Now); !errors.Is(err, generation.ErrLedgerLocked) {
		if next != nil {
			next.Close()
		}
		t.Fatalf("ledger closed before artifact dependency returned: %v", err)
	}
	unblock()
	var group sync.WaitGroup
	for range 10 {
		group.Go(func() {
			if err := o.Close(context.Background()); err != nil {
				t.Error(err)
			}
		})
		group.Go(func() {
			if err := o.runtime.Close(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	if !o.artifacts.closed || !o.runtime.owner.store.closed {
		t.Fatal("joined close omitted dependencies")
	}
}

func TestLifecycleCopiedOwnersRejectWithoutControlLock(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	ownerCopy, runtimeCopy := *o, *o.runtime
	s := o.runtime.owner.store
	s.mu.Lock()
	unblock := sync.OnceFunc(s.mu.Unlock)
	defer unblock()
	for _, closeCopy := range []func(context.Context) error{ownerCopy.Close, runtimeCopy.Close} {
		done := make(chan error, 1)
		go func() { done <- closeCopy(context.Background()) }()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("copied owner accepted")
			}
		case <-time.After(300 * time.Millisecond):
			unblock()
			<-done
			t.Fatal("copy validation acquired control lock")
		}
	}
	if o.runtime.ctx.Err() != nil {
		t.Fatal("copy cancelled real owner")
	}
}

func TestLifecycleCloseBoundsGateHeldRevocation(t *testing.T) {
	client := probeMetadataReader(func(context.Context, string, string) (githubclient.Repo, error) {
		repo := metadataRepo()
		repo.Public = false
		return repo, nil
	})
	o, _ := offlineAdmissionCustom(t, nil, nil, client)
	storedReadyFixture(t, o, true)
	s := o.runtime.owner.store
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var once sync.Once
	s.testHook = func(at controlStorePhase, _ *os.File) error {
		if at == controlBeforeFileSync {
			once.Do(func() { close(entered); <-release })
		}
		return nil
	}
	pollDone := make(chan struct{})
	go func() {
		permit, _ := o.adapter.gate.Acquire(context.Background(), githubclient.VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "repo"})
		if permit != nil {
			permit.Close()
		}
		close(pollDone)
	}()
	<-entered // poll owns gate and control while the actual revocation fsync stalls
	boundedLifecycleClose(t, o.Close, unblock)
	o.artifacts.mu.Lock()
	closed := o.artifacts.closed
	o.artifacts.mu.Unlock()
	if closed {
		t.Fatal("gate-held revocation released artifacts")
	}
	unblock()
	<-pollDone
	if err := o.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestLifecycleCloseWaitsForAbandonedOrdinaryPoll(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	client := probeMetadataReader(func(context.Context, string, string) (githubclient.Repo, error) {
		close(entered)
		<-release
		return metadataRepo(), nil
	})
	o, _ := offlineAdmissionCustom(t, nil, nil, client)
	caller, cancel := context.WithCancel(context.Background())
	pollDone := make(chan struct{})
	go func() {
		permit, _ := o.adapter.gate.Acquire(caller, githubclient.VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "repo"})
		if permit != nil {
			permit.Close()
		}
		close(pollDone)
	}()
	<-entered
	cancel()
	<-pollDone
	boundedLifecycleClose(t, o.Close, unblock)
	s := o.runtime.owner.store
	s.mu.Lock()
	closed := s.closed
	s.unlockControl()
	if closed {
		t.Fatal("last waiter abandonment pretended physical poll return")
	}
	unblock()
	if err := o.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestLifecycleCloseWaitsForDetachedControlCleanup(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	s := o.runtime.owner.store
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	s.mu.Lock()
	s.afterUnlock = append(s.afterUnlock, func() { close(entered); <-release })
	cleanup := s.unlockControlDeferred()
	go cleanup()
	<-entered
	boundedLifecycleClose(t, o.Close, unblock)
	if err := s.Close(); !errors.Is(err, errControlRuntimeBusy) {
		t.Fatalf("raw close overtook detached cleanup: %v", err)
	}
	unblock()
	if err := o.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}
