package walkthrough

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// Registration and cancellation authority are immutable after construction.
// Neither a copied handle nor a blocked control transaction can borrow or delay
// this owner's stop signal. Only the physical runner may release dependencies.
type runtimeLifecycle struct {
	runtime         *intentRuntime
	offline         *offlineAdmissionOwner
	cancel          context.CancelFunc
	stopped         atomic.Bool
	started         atomic.Bool
	physicalDrained atomic.Bool
	done            chan struct{}
	err             error // published by closing done
	// This lock protects only bounded in-memory request counters. Never acquire
	// control/gate/dependency locks or invoke cleanup while holding it.
	admissionMu     sync.Mutex
	requestNow      func() time.Time
	requestStarts   []time.Time
	principalStarts map[string][]time.Time
	requestCount    int
	requests        sync.WaitGroup
}

func (r *intentRuntime) registeredLifecycle() bool {
	return r != nil && r.lifecycle != nil && r.lifecycle.runtime == r
}

func (o *offlineAdmissionOwner) registeredLifecycle() bool {
	return o != nil && o.runtime.registeredLifecycle() && o.runtime.lifecycle.offline == o
}

func (l *runtimeLifecycle) close(ctx context.Context) error {
	l.stopped.Store(true)
	l.cancel()
	if l.started.CompareAndSwap(false, true) {
		go l.shutdown()
	}
	select {
	case <-l.done:
		return l.err
	default:
	}
	select {
	case <-l.done:
		return l.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *runtimeLifecycle) shutdown() {
	defer close(l.done)
	r := l.runtime
	s := r.owner.store
	// Standalone runtimes can also bind a visibility adapter. Binding checks the
	// stop latch under control, so this snapshot cannot miss a later adapter.
	s.mu.Lock()
	adapter := r.observationAdapter
	s.unlockControl()
	if adapter != nil {
		adapter.gate.Close()
	}
	err := r.stop()
	// A slot installer may have passed its stop check just before the latch.
	// Synchronize with it before Wait so zero occupancy is definitive.
	l.admissionMu.Lock()
	l.admissionMu.Unlock()
	l.requests.Wait()
	<-r.drained
	if adapter != nil {
		adapter.gate.WaitPolls()
	}
	if l.offline != nil && l.offline.workers != nil {
		<-l.offline.workers.done
	}
	// Synchronize with the transaction that signaled drained: its detached
	// cleanup registration precedes unlock, and cleanup may still be running.
	s.mu.Lock()
	s.unlockControl()
	s.cleanup.Wait()
	s.mu.Lock()
	finalErr := r.stopErr
	s.unlockControl()
	l.physicalDrained.Store(true)
	closeErr := s.Close()
	l.err = errors.Join(err, finalErr, closeErr)
	if errors.Is(closeErr, errControlRuntimeBusy) {
		return // retain dependencies when physical ownership was not discharged
	}
	if l.offline != nil {
		l.err = errors.Join(l.err, l.offline.artifacts.Close(), l.offline.ledger.Close())
	}
}
