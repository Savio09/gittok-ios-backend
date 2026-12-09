package githubclient

// WorkerAction identifies a concrete durable execution transaction. The owner
// builds the candidate; no callback or caller-supplied snapshot grants authority.
type WorkerAction uint8

const (
	WorkerPlan WorkerAction = iota + 1
	WorkerAccounting
	WorkerDispatch
	WorkerSource
	WorkerSourceReturned
	WorkerPreparePublication
	WorkerPublication
	WorkerReady
)

// ExecutionAdmission is the same copy-safe registration across queue, worker,
// publication and cleanup; queue-only consumers retain their existing spelling.
type ExecutionAdmission = QueuedAdmission

type WorkerOwner interface {
	QueueOwner
	LockWorker(*VisibilityGate) WorkerGuard
}
type WorkerGuard interface {
	ValidateWorker(QueueIdentity, bool) error
	ClaimWorker() (ObservationOwner, uint64, CommitOutcome, error)
	CommitWorker(WorkerAction, uint64) (CommitOutcome, error)
	RetireWorker(QueueEnd)
	PoisonUncertain()
	Unlock() func()
	UnlockWorker(WorkerAction) func()
}
type WorkerLease struct{ state *workerLeaseState }
type workerLeaseState struct {
	queue       *queuedAdmissionState
	owner       WorkerOwner
	observation ObservationOwner
	seed        *lookupSeed
	returned    bool // gate.mu; physical worker return, never cancellation
}

// ClaimWorker transfers the retained queue pin to a request-only worker seed.
// The new seed authorizes a fresh Check, never a prior positive observation.
func (q *QueuedAdmission) ClaimWorker() (*WorkerLease, error) {
	if q == nil || q.state == nil {
		return nil, ErrVisibilitySuperseded
	}
	s := q.state
	g := s.gate
	g.mu.Lock()
	if !g.registeredQueueLocked(q) || g.closed || g.ctx.Err() != nil || s.running || s.worker != nil || len(g.lookupSeeds) >= 64 {
		g.unlockVisibility()
		return nil, ErrVisibilitySuperseded
	}
	owner, ok := s.owner.(WorkerOwner)
	if !ok || !comparableAdmissionAuthority(owner) {
		g.unlockVisibility()
		return nil, ErrVisibilitySuperseded
	}
	guard := owner.LockWorker(g)
	defer func() {
		if cleanup := guard.Unlock(); cleanup != nil {
			g.afterUnlock = append(g.afterUnlock, cleanup)
		}
		g.unlockVisibility()
	}()
	if err := guard.ValidateWorker(s.identity, false); err != nil {
		return nil, err
	}
	observation, generation, outcome, err := guard.ClaimWorker()
	outcome, err = admissionOutcome(outcome, err)
	if outcome != CommitAcknowledged {
		if outcome == CommitUncertain {
			g.closeLocked()
			guard.PoisonUncertain()
		}
		return nil, err
	}
	if !comparableObservationOwner(observation) || observation.Context() == nil || requestBudget(observation.Context()) == nil || generation <= s.identity.Generation {
		g.closeLocked()
		guard.PoisonUncertain()
		return nil, ErrVisibilitySuperseded
	}
	s.identity.Generation = generation
	// Keep the same charged lease, but require all worker checks to observe the
	// current epoch after claim. This is enrollment, not public visibility proof.
	pin := s.pin
	pin.epoch = pin.entry.epoch
	seed := &lookupSeed{owner: observation, requested: s.requested, canonical: normalizedSlug(RepositorySlug{s.identity.Identity.Owner, s.identity.Identity.Name}), identity: s.identity.Identity, pin: pin, execution: s}
	state := &workerLeaseState{queue: s, owner: owner, observation: observation, seed: seed}
	s.worker = state
	g.lookupSeeds[seed] = struct{}{}
	return &WorkerLease{state}, nil
}
func (w *WorkerLease) Commit(action WorkerAction, permit *OwnedVisibilityPermit) error {
	if w == nil || w.state == nil || action < WorkerPlan || action > WorkerReady {
		return ErrVisibilitySuperseded
	}
	state := w.state
	s := state.queue
	g := s.gate
	g.mu.Lock()
	if s.worker != state || !g.registeredQueueLocked(&QueuedAdmission{s}) || state.returned {
		g.unlockVisibility()
		return ErrVisibilitySuperseded
	}
	cleanupOnly := action == WorkerAccounting || action == WorkerSourceReturned
	if !cleanupOnly && (g.closed || g.ctx.Err() != nil || s.running || (action != WorkerPublication && action != WorkerReady && state.observation.Context().Err() != nil) || state.seed.remove || !g.currentOwnedPinLocked(state.seed.pin)) {
		g.unlockVisibility()
		return ErrVisibilitySuperseded
	}
	if permit != nil {
		p := permit.state
		if p == nil || p.self != p || p.closed || p.gate != g || p.generation != g.generation || p.owner != state.observation || p.seed != state.seed || !g.currentOwnedPinLocked(p.pin) {
			g.unlockVisibility()
			return ErrVisibilitySuperseded
		}
		g.closeOwnedPermitLocked(p)
	} else if action == WorkerPreparePublication {
		g.unlockVisibility()
		return ErrVisibilitySuperseded
	}
	guard := state.owner.LockWorker(g)
	defer func() {
		if cleanup := guard.UnlockWorker(action); cleanup != nil {
			g.afterUnlock = append(g.afterUnlock, cleanup)
		}
		g.unlockVisibility()
	}()
	if err := guard.ValidateWorker(s.identity, cleanupOnly); err != nil {
		return err
	}
	outcome, err := guard.CommitWorker(action, state.seed.pin.epoch)
	outcome, err = admissionOutcome(outcome, err)
	if outcome == CommitUncertain {
		g.closeLocked()
		guard.PoisonUncertain()
	}
	return err
}

// Returned is the sole proof that source/provider/publication work has physically
// returned. Pending termination resumes its existing shared attempt afterward.
func (w *WorkerLease) Returned() {
	if w == nil || w.state == nil {
		return
	}
	state := w.state
	s := state.queue
	g := s.gate
	g.mu.Lock()
	defer g.unlockVisibility()
	if s.worker != state || state.returned {
		return
	}
	state.returned = true
	state.seed.remove = true
}
