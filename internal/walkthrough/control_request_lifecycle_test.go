package walkthrough

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestRequestLifecycleOccupancySurvivesCancellationAndControlBlocking(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	r := o.runtime
	ctx, cancel := context.WithCancel(intentCaller("operator:test"))
	var requests []*runtimeRequest
	for range 16 {
		request, retry, err := r.admitRequest(ctx, "operator:test")
		if err != nil || retry != 0 {
			t.Fatalf("reserve: %v %v", retry, err)
		}
		requests = append(requests, request)
	}
	defer func() {
		for _, request := range requests {
			request.returned()
		}
	}()
	cancel()
	if _, retry, err := r.admitRequest(intentCaller("operator:other"), "operator:other"); !errors.Is(err, errRequestCapacity) || retry != 0 {
		t.Fatalf("cancel released physical slots: %v %v", retry, err)
	}
	s := r.owner.store
	s.mu.Lock()
	done := make(chan struct{})
	go func() { requests[0].returned(); requests[0].returned(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		s.mu.Unlock()
		t.Fatal("parse-error release waited for control")
	}
	request, retry, err := r.admitRequest(intentCaller("operator:other"), "operator:other")
	s.mu.Unlock()
	if err != nil || retry != 0 {
		t.Fatalf("independent admission: %v %v", retry, err)
	}
	requests = append(requests, request)
	boundedLifecycleClose(t, o.Close, func() {
		for _, request := range requests {
			request.returned()
		}
	})
	if request.ctx.Err() == nil {
		t.Fatal("service stop did not cancel request")
	}
	if err := s.Close(); !errors.Is(err, errControlRuntimeBusy) {
		t.Fatalf("raw close lost request ownership: %v", err)
	}
	if _, retry, err := r.admitRequest(intentCaller("operator:new"), "operator:new"); !errors.Is(err, errControlStoreUnavailable) || retry != 0 {
		t.Fatalf("stopped admission: %v %v", retry, err)
	}
	for _, request := range requests {
		request.returned()
	}
	if err := o.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRequestLifecycleTryLockRefusesImmediately(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 1)
	r.lifecycle.admissionMu.Lock()
	done := make(chan error, 1)
	go func() { _, _, err := r.admitRequest(intentCaller("operator:test"), "operator:test"); done <- err }()
	select {
	case err := <-done:
		r.lifecycle.admissionMu.Unlock()
		if !errors.Is(err, errRequestCapacity) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		r.lifecycle.admissionMu.Unlock()
		<-done
		t.Fatal("request admission waited on occupancy lock")
	}
}

func TestRequestLifecycleSlidingWindowsAndTracking(t *testing.T) {
	for _, limit := range []string{"principal", "global", "tracking"} {
		t.Run(limit, func(t *testing.T) {
			r, _ := intentRuntimeFixture(t, 1)
			now := time.Now()
			r.lifecycle.requestNow = func() time.Time { return now }
			count := 180
			if limit == "global" {
				count = 1200
			}
			if limit == "tracking" {
				count = 1024
			}
			principal := func(n int) string {
				if limit == "principal" {
					return "operator:test"
				}
				if limit == "global" {
					return fmt.Sprintf("operator:%d", n%8)
				}
				return fmt.Sprintf("operator:%d", n)
			}
			for n := range count {
				request, _, err := r.admitRequest(intentCaller(principal(n)), principal(n))
				if err != nil {
					t.Fatalf("request %d: %v", n, err)
				}
				request.returned()
			}
			_, retry, err := r.admitRequest(intentCaller(principal(count)), principal(count))
			if limit == "tracking" {
				if !errors.Is(err, errRequestCapacity) || retry != 0 {
					t.Fatalf("tracking fabricated retry: %v %v", retry, err)
				}
			} else if !errors.Is(err, errRequestPaced) || retry != time.Minute {
				t.Fatalf("window: %v %v", retry, err)
			}
			now = now.Add(time.Minute)
			request, retry, err := r.admitRequest(intentCaller(principal(count)), principal(count))
			if err != nil || retry != 0 {
				t.Fatalf("expired window retained authority: %v %v", retry, err)
			}
			request.returned()
		})
	}
}

func TestRequestLifecycleStopSynchronizesWithSlotInstallation(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	r := o.runtime
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	r.lifecycle.requestNow = func() time.Time {
		close(entered)
		<-release // pause after stop check, before installing physical occupancy
		return time.Now()
	}
	installed := make(chan *runtimeRequest, 1)
	go func() {
		request, _, err := r.admitRequest(intentCaller("operator:test"), "operator:test")
		if err != nil {
			t.Error(err)
		}
		installed <- request
	}()
	<-entered
	boundedLifecycleClose(t, o.Close, unblock)
	unblock()
	request := <-installed
	if request == nil {
		t.Fatal("admission lost installed slot")
	}
	defer request.returned()
	select {
	case <-request.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("installed request missed stop cancellation")
	}
	boundedLifecycleClose(t, o.Close, request.returned)
	s := r.owner.store
	s.mu.Lock()
	closed := s.closed
	s.unlockControl()
	if closed {
		t.Fatal("shutdown accepted zero before slot installer completed")
	}
	request.returned()
	if err := o.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}
