package walkthrough

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestControlDeferredCleanupRunsAfterOuterUnlockOnce(t *testing.T) {
	var store controlStore
	var outer sync.Mutex
	var calls atomic.Int32
	var locksHeld atomic.Bool
	outer.Lock()
	store.mu.Lock()
	store.afterUnlock = append(store.afterUnlock, func() {
		calls.Add(1)
		if store.mu.TryLock() {
			store.mu.Unlock()
		} else {
			locksHeld.Store(true)
		}
		if outer.TryLock() {
			outer.Unlock()
		} else {
			locksHeld.Store(true)
		}
	})
	cleanup := store.unlockControlDeferred()
	if calls.Load() != 0 || cleanup == nil {
		t.Fatal("cleanup must be returned without running beneath the outer lock")
	}
	outer.Unlock()
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(cleanup)
	}
	wg.Wait()
	if calls.Load() != 1 || locksHeld.Load() {
		t.Fatalf("cleanup calls=%d, lock held=%v", calls.Load(), locksHeld.Load())
	}
}

func TestControlDeferredCleanupKeepsTransactionsSeparate(t *testing.T) {
	var store controlStore
	var first, second int
	store.mu.Lock()
	store.afterUnlock = append(store.afterUnlock, func() { first++ })
	cleanup := store.unlockControlDeferred()
	store.mu.Lock()
	store.afterUnlock = append(store.afterUnlock, func() { second++ })
	store.unlockControl()
	if first != 0 || second != 1 {
		t.Fatalf("ordinary unlock ran wrong transaction: first=%d second=%d", first, second)
	}
	cleanup()
	if first != 1 || second != 1 {
		t.Fatalf("deferred cleanup ran wrong transaction: first=%d second=%d", first, second)
	}
	store.mu.Lock()
	if store.unlockControlDeferred() != nil {
		t.Fatal("empty transaction should have no deferred cleanup")
	}
	if !store.mu.TryLock() {
		t.Fatal("empty deferred unlock retained control lock")
	}
	store.mu.Unlock()
}
