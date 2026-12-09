package walkthrough

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Savio09/gittok-ios-backend/internal/auth"
)

var (
	errRequestCapacity = errors.New("walkthrough: request capacity unavailable")
	errRequestPaced    = errors.New("walkthrough: request pacing limit")
)

// A request slot owns physical work from body reading through actual task and
// detached cleanup return. Caller cancellation never releases this ownership.
// The private token cannot be copied to manufacture a second physical return.
type runtimeRequest struct {
	self        *runtimeRequest
	lifecycle   *runtimeLifecycle
	ctx         context.Context
	cancel      context.CancelFunc
	stopRuntime func() bool
	released    atomic.Bool
}

// admitRequest performs only bounded memory work. Retry is positive solely for
// a full sliding window; lock, occupancy and tracking saturation have no known
// retry horizon. The trusted principal must match the caller context.
func (r *intentRuntime) admitRequest(caller context.Context, principal string) (*runtimeRequest, time.Duration, error) {
	if !r.registeredLifecycle() {
		return nil, 0, errControlStoreUnavailable
	}
	if caller == nil {
		return nil, 0, errIntentRequest
	}
	trusted, ok := auth.FromContext(caller)
	if !ok || trusted.ID != principal || !utf8.ValidString(principal) {
		return nil, 0, errIntentRequest
	}
	if err := caller.Err(); err != nil {
		return nil, 0, err
	}
	l := r.lifecycle
	if !l.admissionMu.TryLock() {
		return nil, 0, errRequestCapacity
	}
	defer l.admissionMu.Unlock()
	if l.stopped.Load() || r.ctx.Err() != nil {
		return nil, 0, errControlStoreUnavailable
	}
	if l.requestCount >= 16 {
		return nil, 0, errRequestCapacity
	}
	now := l.requestNow()
	prune := func(starts []time.Time) []time.Time {
		n := 0
		for n < len(starts) && !now.Before(starts[n].Add(time.Minute)) {
			n++
		}
		return starts[n:]
	}
	l.requestStarts = prune(l.requestStarts)
	for id, starts := range l.principalStarts {
		starts = prune(starts)
		if len(starts) == 0 {
			delete(l.principalStarts, id)
		} else {
			l.principalStarts[id] = starts
		}
	}
	starts := l.principalStarts[principal]
	var retry time.Duration
	if len(starts) >= 180 {
		retry = starts[0].Add(time.Minute).Sub(now)
	}
	if len(l.requestStarts) >= 1200 {
		if global := l.requestStarts[0].Add(time.Minute).Sub(now); global > retry {
			retry = global
		}
	}
	if retry > 0 {
		return nil, retry, errRequestPaced
	}
	if len(starts) == 0 && len(l.principalStarts) >= 1024 {
		return nil, 0, errRequestCapacity
	}
	l.requestStarts = append(l.requestStarts, now)
	l.principalStarts[principal] = append(starts, now)
	ctx, cancel := context.WithCancel(caller)
	request := &runtimeRequest{lifecycle: l, ctx: ctx, cancel: cancel, stopRuntime: context.AfterFunc(r.ctx, cancel)}
	request.self = request
	l.requestCount++
	l.requests.Add(1)
	return request, 0, nil
}

func (request *runtimeRequest) returned() {
	if request == nil || request.self != request || !request.released.CompareAndSwap(false, true) {
		return
	}
	request.stopRuntime()
	request.cancel()
	l := request.lifecycle
	l.admissionMu.Lock()
	l.requestCount--
	l.admissionMu.Unlock()
	l.requests.Done()
}
