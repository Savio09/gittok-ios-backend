package walkthrough

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// Release the control mutex before cancellation/AfterFunc stop operations.
// No callback, gate operation, dependency lock or physical drain runs under mu.
func (s *controlStore) unlockControl() {
	if cleanup := s.unlockControlDeferred(); cleanup != nil {
		cleanup()
	}
}

// Callers that hold the visibility gate above control must release that outer
// lock before invoking cleanup, including error paths. Detach this transaction's
// callbacks before unlocking so a later transaction cannot consume them.
func (s *controlStore) unlockControlDeferred() func() {
	callbacks := s.afterUnlock
	s.afterUnlock = nil
	s.mu.Unlock()
	if len(callbacks) == 0 {
		return nil
	}
	return sync.OnceFunc(func() {
		for _, cleanup := range callbacks {
			cleanup()
		}
	})
}

// Storage reads and writes share retirement, including cleanup after poison.
// Bad foreign handles never call this unless storage itself is also checked
// and found inconsistent by a valid owner operation.
func (s *controlStore) poisonLocked() {
	s.failed = true
	if r := s.runtime; r != nil {
		r.stopping = true
		r.stopErr = errControlStoreUnavailable
		r.queueStopLocked()
		for _, q := range r.queues {
			r.requestQueueEndLocked(q, githubclient.QueueStopped)
		}
		for _, session := range r.sessions {
			r.retireLocked(session)
			r.releaseRetiredLocked(session)
		}
		r.signalDrainLocked()
	}
}
func (r *intentRuntime) queueStopLocked() {
	if r.cancel != nil {
		r.owner.store.afterUnlock = append(r.owner.store.afterUnlock, r.cancel)
		r.cancel = nil
	}
	if r.stopWatch != nil {
		stop := r.stopWatch
		r.owner.store.afterUnlock = append(r.owner.store.afterUnlock, func() { stop() })
		r.stopWatch = nil
	}
}
func (r *intentRuntime) matchesLocked(h probeHandle) bool {
	return r.owner.store.runtime == r && h.owner == r.owner && h.id != "" && h.session != nil && h.session.id == h.id && r.sessions[h.id] == h.session
}
func (r *intentRuntime) contextEnd(session *probeSession) (probeEnd, error) {
	if err := session.caller.Err(); err != nil {
		return probeCallerCancelled, err
	}
	if err := r.ctx.Err(); err != nil {
		return probeRuntimeStopped, err
	}
	if err := session.ctx.Err(); err != nil {
		return probeDeadlineElapsed, err
	}
	return 0, nil
}
func (r *intentRuntime) beginProbe(h probeHandle) (*probeRun, error) {
	s := r.owner.store
	s.mu.Lock()
	defer s.unlockControl()
	if !r.matchesLocked(h) {
		return nil, errProbeOwner
	}
	if err := r.checkLocked(); err != nil {
		return nil, err
	}
	session := h.session
	if !session.eligible || session.physical != probeUnstarted {
		return nil, errProbeOwner
	}
	if end, err := r.contextEnd(session); err != nil {
		_, finishErr := r.endProbeLocked(h, end)
		if finishErr != nil {
			return nil, finishErr
		}
		return nil, err
	}
	i := r.intentLocked(h.id)
	if i == nil || i.State != "probe" || i.Interest != "attached" {
		s.poisonLocked()
		return nil, errControlStoreUnavailable
	}
	run := &probeRun{runtime: r, session: session, ctx: session.ctx}
	session.run = run
	session.physical = probeInFlight
	return run, nil
}
func (r *intentRuntime) intentLocked(id string) *controlIntent {
	for index := range r.owner.store.snapshot.Intents {
		if r.owner.store.snapshot.Intents[index].ID == id {
			return &r.owner.store.snapshot.Intents[index]
		}
	}
	return nil
}
func validProbeEnd(end probeEnd) bool {
	return end >= probeCallerCancelled && end <= probeBudgetExhausted
}
func (r *intentRuntime) endProbe(h probeHandle, end probeEnd) (intentObservation, error) {
	s := r.owner.store
	s.mu.Lock()
	defer s.unlockControl()
	return r.endProbeLocked(h, end)
}
func (r *intentRuntime) endProbeLocked(h probeHandle, end probeEnd) (intentObservation, error) {
	s := r.owner.store
	if !validProbeEnd(end) || !r.matchesLocked(h) {
		return intentObservation{}, errProbeOwner
	}
	if err := s.checkOwnerHandleLocked(r.owner); err != nil {
		return intentObservation{}, err
	}
	current := r.intentLocked(h.id)
	if current == nil {
		s.poisonLocked()
		return intentObservation{}, errControlStoreUnavailable
	}
	if h.session.admitted != nil || !h.session.eligible {
		return observeIntent(*current), nil
	}
	if current.State != "probe" || current.Interest != "attached" {
		s.poisonLocked()
		return intentObservation{}, errControlStoreUnavailable
	}
	if actual, err := r.contextEnd(h.session); err != nil {
		end = actual
	}
	candidate := cloneControlSnapshot(s.snapshot)
	for index := range candidate.Intents {
		if candidate.Intents[index].ID == h.id {
			if err := r.terminalProbeLocked(&candidate.Intents[index], end); err != nil {
				s.poisonLocked()
				return intentObservation{}, err
			}
		}
	}
	r.retireLocked(h.session)
	if err := s.replaceIntentRuntimeLocked(s.snapshot.Revision, candidate); err != nil {
		// Even a preflight terminal-write failure cannot leave a retired durable
		// probe available to a later duplicate or permit a fresh physical owner.
		s.poisonLocked()
		return intentObservation{}, err
	}
	r.releaseRetiredLocked(h.session)
	return observeIntent(*r.intentLocked(h.id)), nil
}
func (r *intentRuntime) terminalProbeLocked(i *controlIntent, end probeEnd) error {
	return r.terminalProbeAtLocked(i, end, r.now().UTC())
}
func (r *intentRuntime) terminalProbeAtLocked(i *controlIntent, end probeEnd, now time.Time) error {
	now = laterControlTime(now, i.Updated)
	if now.IsZero() || !validControlTime(now) {
		return errIntentRequest
	}
	i.Updated, i.Terminal = now, now
	i.State, i.Reason = "failed", "source_unavailable"
	switch end {
	case probeCallerCancelled:
		i.State, i.Reason, i.Interest = "cancelled", "cancelled", "cancelled"
	case probeRuntimeStopped:
		i.State, i.Reason = "interrupted", "interrupted"
	case probeIdentityWithheld:
		i.Reason = "identity_withheld"
	case probeBudgetExhausted:
		i.Reason = "budget_exhausted"
	}
	if i.State == "failed" {
		i.CooldownUntil = now.Add(r.policy.limits.FailureCooldown)
		if !validControlTime(i.CooldownUntil) || i.CooldownUntil.Before(now) {
			return errIntentRequest
		}
	}
	return nil
}
func (r *intentRuntime) retireLocked(session *probeSession) {
	if !session.eligible {
		return
	}
	session.eligible = false
	r.queueAssociationReleaseLocked(session.run, true)
	s := r.owner.store
	s.afterUnlock = append(s.afterUnlock, session.cancel)
	if session.stopCaller != nil {
		stop := session.stopCaller
		s.afterUnlock = append(s.afterUnlock, func() { stop() })
		session.stopCaller = nil
	}
	if session.stopPhase != nil {
		stop := session.stopPhase
		s.afterUnlock = append(s.afterUnlock, func() { stop() })
		session.stopPhase = nil
	}
}
func (r *intentRuntime) releaseRetiredLocked(session *probeSession) {
	if session.eligible || session.physical == probeInFlight || r.sessions[session.id] != session {
		return
	}
	delete(r.sessions, session.id)
	keep := (session.admitted != nil && session.admitted.creator == session && !session.admitted.cleaned) || r.hasPreparationCleanupLocked(session)
	r.policy.release(session.principal, session.target, false, keep)
	if i := r.intentLocked(session.id); i != nil && i.State == "failed" && !r.owner.store.failed {
		if err := r.policy.restoreFailureUntil(session.target, i.CooldownUntil); err != nil {
			r.owner.store.poisonLocked()
		}
	}
	r.signalDrainLocked()
}
func (r *intentRuntime) signalDrainLocked() {
	if r.stopping && len(r.sessions) == 0 && len(r.queues) == 0 && len(r.queueCleanup) == 0 && len(r.preparationCleanup) == 0 && !r.drainClosed {
		close(r.drained)
		r.drainClosed = true
	}
}

// The adapter's synchronous outer defer is the only physical completion proof.
// Context cancellation, timeout and Investigation.Close cannot call this.
func (run *probeRun) returned() {
	if run == nil || run.runtime == nil || run.session == nil {
		return
	}
	r := run.runtime
	s := r.owner.store
	s.mu.Lock()
	defer s.unlockControl()
	session := run.session
	if r.sessions[session.id] != session || session.run != run || session.physical != probeInFlight {
		return
	}
	session.physical = probeReturned
	r.queueAssociationReleaseLocked(run, false)
	r.releaseRetiredLocked(session)
}

func (r *intentRuntime) stop() error {
	s := r.owner.store
	s.mu.Lock()
	defer s.unlockControl()
	if s.runtime != r {
		return errControlStoreUnavailable
	}
	if r.stopping {
		return r.stopErr
	}
	r.stopping = true
	r.queueStopLocked()
	for _, q := range r.queues {
		r.requestQueueEndLocked(q, githubclient.QueueStopped)
	}
	candidate := cloneControlSnapshot(s.snapshot)
	changed := false
	for index := range candidate.Intents {
		i := &candidate.Intents[index]
		if session := r.sessions[i.ID]; session != nil && session.eligible && session.admitted == nil {
			if err := r.terminalProbeLocked(i, probeRuntimeStopped); err != nil {
				s.poisonLocked()
				return err
			}
			changed = true
		}
	}
	for _, session := range r.sessions {
		r.retireLocked(session)
	}
	if changed {
		if err := s.replaceIntentRuntimeLocked(s.snapshot.Revision, candidate); err != nil {
			s.poisonLocked()
			return err
		}
	}
	for _, session := range r.sessions {
		r.releaseRetiredLocked(session)
	}
	r.signalDrainLocked()
	return nil
}
func (r *intentRuntime) Close(ctx context.Context) error {
	if ctx == nil {
		return errIntentRequest
	}
	// A rejected copy must not borrow the registered runtime's drain channel
	// or file ownership. Registration is immutable for this store's lifetime.
	s := r.owner.store
	s.mu.Lock()
	registered := s.runtime == r
	s.unlockControl()
	if !registered {
		return errControlStoreUnavailable
	}
	err := r.stop()
	select {
	case <-r.drained:
	default:
		select {
		case <-r.drained:
		case <-ctx.Done():
			s.mu.Lock()
			finalErr := r.stopErr
			s.unlockControl()
			return errors.Join(err, finalErr, ctx.Err())
		}
	}
	s.mu.Lock()
	finalErr := r.stopErr
	s.unlockControl()
	return errors.Join(err, finalErr, r.owner.store.Close())
}
