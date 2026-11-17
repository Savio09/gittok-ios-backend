package walkthrough

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"
)

func readinessFixture(t *testing.T, parent context.Context) (*DurableService, DurableConfig) {
	t.Helper()
	cfg, client, source := durableServiceFixture(t)
	svc, err := OpenDurableService(parent, cfg, client, source, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
		t.Error("readiness invoked provider")
		return nil, ErrProviderUnavailable
	})}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := svc.Close(ctx); err != nil && !errors.Is(err, errControlStoreUnavailable) {
			t.Error(err)
		}
	})
	return svc, cfg
}

// Readiness must finish even when the caller holds locks needed by storage or
// admission. A buffered result lets a failing implementation return on cleanup.
func assertPromptReadiness(t *testing.T, svc *DurableService, want bool) {
	t.Helper()
	done := make(chan bool, 1)
	go func() { done <- svc.IsReady() }()
	select {
	case got := <-done:
		if got != want {
			t.Fatalf("IsReady=%v, want %v", got, want)
		}
	case <-time.After(time.Second):
		t.Fatal("readiness waited for an owner lock")
	}
}

func TestDurableReadinessRegistrationAndPassiveReads(t *testing.T) {
	for _, svc := range []*DurableService{nil, {}} {
		if svc.IsReady() {
			t.Fatal("missing owner is ready")
		}
	}
	svc, cfg := readinessFixture(t, context.Background())
	wrapper := *svc
	ownerCopy, runtimeCopy := *svc.owner, *svc.owner.runtime
	copiedRuntimeOwner := *svc.owner
	copiedRuntimeOwner.runtime = &runtimeCopy
	for _, invalid := range []*DurableService{{owner: &ownerCopy}, {owner: &copiedRuntimeOwner}} {
		if invalid.IsReady() {
			t.Fatal("copied private owner is ready")
		}
	}
	before := map[string]string{}
	for _, path := range []string{cfg.LedgerPath, cfg.ControlPath} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		before[path] = string(b)
	}
	r := svc.owner.runtime
	s := r.owner.store
	s.mu.Lock()
	unlockControl := sync.OnceFunc(s.mu.Unlock)
	defer unlockControl()
	r.lifecycle.admissionMu.Lock()
	unlockAdmission := sync.OnceFunc(r.lifecycle.admissionMu.Unlock)
	defer unlockAdmission()
	// Artificial saturation of in-memory admission does not retire the owner.
	r.lifecycle.requestCount = 16
	r.lifecycle.requestStarts = []time.Time{time.Now()}
	for range 20 {
		assertPromptReadiness(t, &wrapper, true)
	}
	if r.lifecycle.requestCount != 16 || len(r.lifecycle.requestStarts) != 1 || len(r.lifecycle.principalStarts) != 0 || len(r.sessions) != 0 || len(r.queues) != 0 || len(s.afterUnlock) != 0 {
		t.Fatal("readiness changed admission/control state")
	}
	r.lifecycle.requestCount = 0
	r.lifecycle.requestStarts = nil
	unlockAdmission()
	unlockControl()
	for path, want := range before {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatal("readiness changed persisted control/accounting")
		}
	}
}

func TestDurableReadinessPoisonBeforeCleanup(t *testing.T) {
	svc, _ := readinessFixture(t, context.Background())
	s := svc.owner.runtime.owner.store
	s.mu.Lock()
	unlock := sync.OnceFunc(s.unlockControl)
	defer unlock()
	s.poisonLocked()
	pending := len(s.afterUnlock)
	if pending == 0 {
		t.Fatal("fixture did not defer cancellation")
	}
	assertPromptReadiness(t, svc, false)
	if len(s.afterUnlock) != pending || svc.owner.runtime.ctx.Err() != nil {
		t.Fatal("readiness ran deferred cleanup")
	}
}

func TestDurableReadinessParentCancellationBeforeStop(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc, _ := readinessFixture(t, parent)
	s := svc.owner.runtime.owner.store
	s.mu.Lock()
	defer s.mu.Unlock()
	cancel()
	assertPromptReadiness(t, svc, false)
}

func TestDurableReadinessCloseBeforePhysicalDrain(t *testing.T) {
	svc, _ := readinessFixture(t, context.Background())
	o := svc.owner
	o.artifacts.mu.Lock()
	unblock := sync.OnceFunc(o.artifacts.mu.Unlock)
	defer unblock()
	boundedLifecycleClose(t, svc.Close, unblock)
	assertPromptReadiness(t, svc, false)
	select {
	case <-o.runtime.lifecycle.done:
		t.Fatal("physical close completed while dependency is blocked")
	default:
	}
	unblock()
	if err := svc.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertPromptReadiness(t, svc, false)
}

func TestDurableReadinessConcurrentTerminalReads(t *testing.T) {
	for _, poison := range []bool{false, true} {
		t.Run(map[bool]string{false: "close", true: "poison"}[poison], func(t *testing.T) {
			svc, _ := readinessFixture(t, context.Background())
			start, terminal := make(chan struct{}), make(chan struct{})
			var readers sync.WaitGroup
			for range 8 {
				readers.Go(func() {
					<-start
					for range 100 {
						_ = svc.IsReady() // A successful observation is not an admission lease.
					}
					<-terminal
					for range 100 {
						if svc.IsReady() {
							t.Error("terminal owner became ready")
							return
						}
					}
				})
			}
			close(start)
			if poison {
				s := svc.owner.runtime.owner.store
				s.mu.Lock()
				s.poisonLocked()
				s.unlockControl()
			} else if err := svc.Close(context.Background()); err != nil {
				t.Error(err)
			}
			close(terminal)
			readers.Wait()
		})
	}
}
