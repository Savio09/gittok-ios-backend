package walkthrough

import (
	"errors"
	"math"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type queuedExecution struct {
	diagnostics                 *workerDiagnostics
	admittedRevision            uint64
	seed                        *probeAcquisitionSeed
	start                       chan struct{}
	selected                    bool
	worker                      *executionWorker
	workerErr                   error
	runtime                     *intentRuntime
	id                          string
	generation                  uint64
	identity                    Identity
	descriptor                  contentIdentityDescriptor
	key                         string
	created, deadline           time.Time
	reservation                 artifactReservation
	creator                     *probeSession
	handle                      *githubclient.ExecutionAdmission
	timer                       *time.Timer
	wake                        chan struct{}
	accepted, eligible, cleaned bool // control.mu
	end                         githubclient.QueueEnd
	releaseQueued, released     bool
	releaseErr                  error
	preparation                 *githubclient.AdmissionPreparation
}
type queuedExecutionGuard struct {
	queue   *queuedExecution
	gate    *githubclient.VisibilityGate
	cleanup bool
}

func (r *intentRuntime) requestQueueEndLocked(q *queuedExecution, end githubclient.QueueEnd) {
	if r.queues[q.id] != q || q.cleaned {
		return
	}
	q.eligible = false
	if q.worker != nil {
		r.owner.store.afterUnlock = append(r.owner.store.afterUnlock, q.worker.cancel)
	}
	if q.end == 0 {
		q.end = end
	}
	if _, exists := r.queueCleanup[q]; exists {
		return
	}
	r.queueCleanup[q] = struct{}{}
	// A single runner is created at acknowledgement. Poison callbacks notify it;
	// they never recursively Terminate or wait for their own cleanup chain.
	r.owner.store.afterUnlock = append(r.owner.store.afterUnlock, func() {
		select {
		case q.wake <- struct{}{}:
		default:
		}
	})
}
func (q *queuedExecution) run() {
	q.diagnostics.queued()
	select {
	case <-q.timer.C:
	case <-q.wake:
	case <-q.start:
		q.executeWorker()
	}
	r := q.runtime
	s := r.owner.store
	s.mu.Lock()
	if r.queues[q.id] != q {
		s.unlockControl()
		return
	}
	if q.end == 0 {
		r.requestQueueEndLocked(q, githubclient.QueueExpired)
	}
	end := q.end
	s.unlockControl()
	var completion *githubclient.QueueCompletion
	var terminalErr error
	completed := false
	// One original attempt, plus at most one competing attempt already validated
	// before poison, plus the no-write poisoned cleanup. No durable write retry.
	for attempt := 0; attempt < 3; attempt++ {
		status, c, err := q.handle.Terminate(end)
		completion = c
		if status == githubclient.TerminationPending && c != nil {
			observed := c.Attempt()
			if observed == nil {
				status = githubclient.TerminationRefused
			} else {
				<-observed.Done()
				status, err = observed.Result()
			}
		}
		if status == githubclient.TerminationNotCommitted {
			s.mu.Lock()
			if r.queues[q.id] == q {
				s.poisonLocked()
			}
			s.unlockControl()
			continue
		}
		if status == githubclient.TerminationComplete && c != nil {
			completed = true
			break
		}
		terminalErr = errors.Join(errControlStoreUnavailable, err)
		break
	}
	if !completed {
		s.mu.Lock()
		r.stopErr = errors.Join(r.stopErr, errControlStoreUnavailable, terminalErr)
		s.unlockControl()
		q.observeExecution(false)
		return
	}
	<-completion.Done() // Only here, outside both locks and every callback chain.
	_, completionErr := completion.Result()
	q.observeExecution(true)
	s.mu.Lock()
	defer s.unlockControl()
	if r.queues[q.id] != q {
		return
	}
	if !q.released || q.releaseErr != nil {
		r.stopErr = errors.Join(r.stopErr, errControlStoreUnavailable, q.releaseErr)
		return
	}
	q.cleaned = true
	delete(r.queues, q.id)
	delete(r.queueCleanup, q)
	if r.sessions[q.creator.id] != q.creator {
		r.policy.finish(canonicalAdmissionTarget(q.identity.RepoID), false)
	}
	if completionErr != nil {
		r.stopErr = errors.Join(r.stopErr, completionErr)
	}
	r.signalDrainLocked()
}
func (q *queuedExecution) releaseResources() {
	q.timer.Stop()
	s := q.runtime.owner.store
	s.mu.Lock()
	released, failed := q.released, q.releaseErr != nil
	s.unlockControl()
	if released || failed {
		return
	}
	err := q.runtime.offline.artifacts.Release(q.reservation)
	s = q.runtime.owner.store
	s.mu.Lock()
	q.releaseErr = err
	q.released = err == nil
	if err != nil {
		s.poisonLocked()
	}
	s.unlockControl()
}
func (q *queuedExecution) LockQueue(g *githubclient.VisibilityGate) githubclient.QueueGuard {
	q.runtime.owner.store.mu.Lock()
	return &queuedExecutionGuard{queue: q, gate: g}
}
func (h *queuedExecutionGuard) ValidateQueue(id githubclient.QueueIdentity) (githubclient.QueueStatus, error) {
	q := h.queue
	r := q.runtime
	s := r.owner.store
	if s.runtime != r || r.offline == nil || r.offline.runtime != r || r.queues[q.id] != q || h.gate != r.observationAdapter.gate || id.ExecutionID != q.id || id.Generation != q.generation || id.Identity != (githubclient.VisibilityIdentity{RepoID: q.identity.RepoID, Owner: q.identity.Owner, Name: q.identity.Name}) {
		return 0, errProbeOwner
	}
	if s.failed {
		r.requestQueueEndLocked(q, githubclient.QueueStopped)
		h.cleanup = true
		return githubclient.QueuePoisoned, nil
	}
	if err := s.checkOwnerHandleLocked(r.owner); err != nil {
		if s.failed {
			r.requestQueueEndLocked(q, githubclient.QueueStopped)
			h.cleanup = true
			return githubclient.QueuePoisoned, nil
		}
		return 0, err
	}
	for _, e := range s.snapshot.Executions {
		if e.ID != q.id {
			continue
		}
		if e.Identity != q.identity || e.ContentKey != q.key {
			return 0, errProbeOwner
		}
		if activeExecutionState(e.State) && e.Generation == q.generation {
			// Local stop/expiry retirement is NOT a durable terminal acknowledgement.
			return githubclient.QueueNeedsTerminalCommit, nil
		}
		if e.State == executionReady && e.Generation == q.generation && q.worker != nil && q.worker.returned && q.released {
			h.cleanup = true
			return githubclient.QueueRetired, nil
		}
		if activeExecutionState(e.State) || e.State == executionReady || e.Generation != q.generation+1 {
			return 0, errProbeOwner
		}
		for _, i := range s.snapshot.Intents {
			if i.ExecutionID == q.id && (activeExecutionState(executionState(i.State)) || i.State == "ready") {
				return 0, errControlSnapshot
			}
		}
		r.requestQueueEndLocked(q, githubclient.QueueStopped)
		h.cleanup = true
		return githubclient.QueueRetired, nil
	}
	return 0, errProbeOwner
}
func (h *queuedExecutionGuard) TerminateQueue(end githubclient.QueueEnd) (githubclient.CommitOutcome, error) {
	q := h.queue
	r := q.runtime
	s := r.owner.store
	if end < githubclient.QueueExpired || end > githubclient.QueueCancelled || r.queues[q.id] != q {
		return githubclient.CommitNotCommitted, errProbeOwner
	}
	r.requestQueueEndLocked(q, end)
	candidate := cloneControlSnapshot(s.snapshot)
	now := r.now().UTC()
	if now.IsZero() || !validControlTime(now) {
		return githubclient.CommitNotCommitted, errControlSnapshot
	}
	for _, i := range candidate.Intents {
		if i.ExecutionID == q.id {
			now = laterControlTime(now, i.Updated)
		}
	}
	state, reason := executionInterrupted, "interrupted"
	if end == githubclient.QueueExpired {
		state, reason = executionExpired, "queue_expired"
	} else if end == githubclient.QueueCancelled {
		state, reason = executionCancelled, "cancelled"
	}
	found := false
	for n := range candidate.Executions {
		e := &candidate.Executions[n]
		if e.ID != q.id {
			continue
		}
		found = true
		if !activeExecutionState(e.State) || e.Generation != q.generation || e.Generation == math.MaxUint64 {
			return githubclient.CommitNotCommitted, errProbeOwner
		}
		now = laterControlTime(now, e.Updated)
		if q.worker != nil && q.workerErr != nil && end == githubclient.QueueStopped && !r.stopping {
			state, reason = executionFailed, "generation_failed"
		}
		if q.worker != nil {
			e.APIAttempts = q.seed.budget.AttemptsUsed()
		}
		e.Publication = nil
		e.Generation++
		e.State = state
		e.Reason = reason
		e.Eligible = false
		e.Reusable = false
		e.Terminal = now
		e.Updated = now
	}
	if !found {
		return githubclient.CommitNotCommitted, errProbeOwner
	}
	for n := range candidate.Intents {
		i := &candidate.Intents[n]
		if i.ExecutionID == q.id && (activeExecutionState(executionState(i.State)) || i.State == "ready") {
			i.State = string(state)
			i.Reason = reason
			i.Updated = now
			i.Terminal = now
			i.ArtifactID = ""
		}
	}
	cooldown := time.Time{}
	if state == executionFailed {
		cooldown = q.failureCooldownCandidate(&candidate, now)
	}
	if err := s.commitRuntimeSnapshotLocked(s.snapshot.Revision, candidate); err != nil {
		if s.failed {
			r.requestQueueEndLocked(q, githubclient.QueueStopped)
			h.cleanup = true
			return githubclient.CommitUncertain, err
		}
		return githubclient.CommitNotCommitted, err
	}
	if !cooldown.IsZero() {
		if err := r.policy.restoreFailureUntil(canonicalAdmissionTarget(q.identity.RepoID), cooldown); err != nil {
			s.poisonLocked()
			h.cleanup = true
			return githubclient.CommitUncertain, err
		}
	}
	h.cleanup = true
	return githubclient.CommitAcknowledged, nil
}
func (h *queuedExecutionGuard) PoisonUncertain() {
	h.queue.runtime.owner.store.poisonLocked()
	h.cleanup = true
}
func (h *queuedExecutionGuard) Unlock() func() error {
	q := h.queue
	s := q.runtime.owner.store
	if h.cleanup && !q.releaseQueued {
		q.releaseQueued = true
		s.afterUnlock = append(s.afterUnlock, q.releaseResources)
	}
	deferred := s.unlockControlDeferred()
	return func() error {
		if deferred != nil {
			deferred()
		}
		if !h.cleanup {
			return nil
		} // A NotCommitted attempt requested no release.
		s.mu.Lock()
		released, err := q.released, q.releaseErr
		s.unlockControl()
		if !released {
			return errors.Join(errControlStoreUnavailable, err)
		}
		return err
	}
}

func (q *queuedExecution) admissionCurrentLocked() bool {
	if q.worker != nil {
		if q.worker.publication != nil && q.worker.publication.prepared {
			return !q.worker.returned && q.worker.publication.ctx.Err() == nil && q.runtime.now().Before(q.worker.publication.options.Publication.Deadline)
		}
		return !q.worker.returned && q.worker.ctx.Err() == nil
	}
	return q.runtime.now().Before(q.deadline)
}

func (q *queuedExecution) failureCooldownCandidate(candidate *controlSnapshot, terminal time.Time) time.Time {
	until := terminal.Add(q.runtime.policy.limits.FailureCooldown)
	for n := range candidate.Intents {
		i := &candidate.Intents[n]
		if i.ExecutionID == q.id && i.State == "failed" {
			i.CooldownUntil = until
		}
	}
	return until
}
