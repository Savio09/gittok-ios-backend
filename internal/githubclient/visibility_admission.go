package githubclient

import (
	"errors"
	"math"
	"reflect"
)

// CommitOutcome distinguishes refusal before storage mutation from uncertainty
// after persistence begins. Acknowledged is valid only with a nil error.
type CommitOutcome uint8

const (
	CommitNotCommitted CommitOutcome = iota
	CommitAcknowledged
	CommitUncertain
)

type AdmissionKind uint8

const (
	AdmissionNeedsPreparation AdmissionKind = iota + 1
	AdmissionAttached
	AdmissionQueued
	AdmissionRetiring
)

type AdmissionResult struct {
	Kind        AdmissionKind
	Preparation *AdmissionPreparation
}
type AdmissionOwner interface {
	ObservationOwner
	LockAdmission(*VisibilityGate) AdmissionGuard
}

// AdmissionGuard builds only its owner's typed candidate. AcceptQueue performs
// preallocated assignments and records deferred work, never invokes cleanup or
// the gate. Its bool reports whether acknowledged ownership remains usable.
type AdmissionGuard interface {
	ValidateAdmission() error
	ExistingQueue() (*QueuedAdmission, error)
	PlanQueued() (QueueBinding, error)
	CommitAdmission(*QueuedAdmission) (CommitOutcome, error)
	AcceptQueue(*QueuedAdmission) bool
	PoisonUncertain()
	Unlock() func()
}
type QueueBinding struct {
	Owner       QueueOwner
	ExecutionID string
	Generation  uint64
}
type QueueOwner interface {
	LockQueue(*VisibilityGate) QueueGuard
}
type QueueIdentity struct {
	ExecutionID string
	Generation  uint64
	Identity    VisibilityIdentity
}
type QueueStatus uint8

const (
	// NeedsTerminalCommit includes locally stopped/expired/ineligible queues.
	QueueNeedsTerminalCommit QueueStatus = iota + 1
	// Retired requires acknowledged terminal execution AND attached receipts.
	QueueRetired
	// Poisoned permits cleanup without claiming durable terminal persistence.
	QueuePoisoned
)

type QueueEnd uint8

const (
	QueueExpired QueueEnd = iota + 1
	QueueStopped
	QueueCancelled
)

type QueueGuard interface {
	ValidateQueue(QueueIdentity) (QueueStatus, error)
	TerminateQueue(QueueEnd) (CommitOutcome, error)
	PoisonUncertain()
	// The callback executes outside both locks. When cleanup was requested,
	// nil error acknowledges actual physical release, not merely callback return.
	Unlock() func() error
}
type TerminationStatus uint8

const (
	TerminationPending TerminationStatus = iota + 1
	TerminationComplete
	TerminationNotCommitted
	TerminationRefused
	TerminationCleanupFailed
)

// QueueCompletion is shared by every copied handle and every Pending response.
// Done closes only after deferred cleanup AND registration/pin removal.
type QueueCompletion struct {
	owner *queuedAdmissionState // exact minted state, including after registry removal
	done  chan struct{}
	err   error // Immutable before closing done; readers synchronize through done.
}

func (c *QueueCompletion) Done() <-chan struct{} {
	if c == nil {
		return nil
	}
	return c.done
}
func (c *QueueCompletion) Result() (TerminationStatus, error) {
	if c == nil || c.done == nil || c.owner == nil || c.owner.completion == nil || c.owner.completion.done != c.done || c.owner.completion.owner != c.owner {
		return TerminationRefused, ErrVisibilitySuperseded
	}
	select {
	case <-c.done:
		return TerminationComplete, c.owner.completion.err
	default:
		return TerminationPending, nil
	}
}

// QueueTerminationAttempt records one resolution, distinct from final cleanup.
// Copies share immutable state; only the current/latest attempt is retained.
type QueueTerminationAttempt struct{ state *queueTerminationAttemptState }
type queueTerminationAttemptState struct {
	done   chan struct{}
	status TerminationStatus
	err    error
}

func (a *QueueTerminationAttempt) Done() <-chan struct{} {
	if a == nil || a.state == nil {
		return nil
	}
	return a.state.done
}
func (a *QueueTerminationAttempt) Result() (TerminationStatus, error) {
	if a == nil || a.state == nil {
		return TerminationRefused, ErrVisibilitySuperseded
	}
	select {
	case <-a.state.done:
		return a.state.status, a.state.err
	default:
		return TerminationPending, nil
	}
}

// Attempt snapshots current progress under the gate. A Pending observer cannot
// miss an already-resolved NotCommitted attempt by waiting on final Done.
func (c *QueueCompletion) Attempt() *QueueTerminationAttempt {
	if c == nil || c.owner == nil || c.owner.gate == nil {
		return nil
	}
	s := c.owner
	g := s.gate
	g.mu.Lock()
	defer g.unlockVisibility()
	if s.completion == nil || s.completion.owner != s || s.completion.done != c.done {
		return nil
	}
	return s.attempt
}

// AdmissionPreparation is an opaque, copy-safe gate lease. Close abandons the
// attempt; the physical driver remains responsible for artifact release/return.
type AdmissionPreparation struct{ state *admissionPreparationState }
type admissionPreparationState struct {
	gate       *VisibilityGate
	generation [16]byte
	id         uint64
	seed       *lookupSeed
	pin        ownedPin
	closed     bool
	consumed   bool
}
type QueuedAdmission struct{ state *queuedAdmissionState }
type queuedAdmissionState struct {
	requested         RepositorySlug
	finalizing        bool
	worker            *workerLeaseState
	workerPending     bool
	gate              *VisibilityGate
	generation        [16]byte
	id                uint64
	owner             QueueOwner
	identity          QueueIdentity
	pin               ownedPin
	completion        *QueueCompletion
	attempt           *QueueTerminationAttempt
	running, finished bool // gate.mu
}

func comparableAdmissionAuthority(owner any) bool {
	value := reflect.ValueOf(owner)
	return value.IsValid() && value.Comparable() && !((value.Kind() == reflect.Pointer || value.Kind() == reflect.Chan) && value.IsNil())
}
func (g *VisibilityGate) closePreparationLocked(p *admissionPreparationState, transfer bool) {
	if p.closed {
		return
	}
	p.closed = true
	delete(g.admissionPreparations, p.id)
	if !transfer {
		g.dropOwnedPinLocked(p.pin)
	}
}
func (p *AdmissionPreparation) Close() {
	if p == nil || p.state == nil || p.state.gate == nil {
		return
	}
	s := p.state
	g := s.gate
	g.mu.Lock()
	defer g.unlockVisibility()
	if s.generation == g.generation && g.admissionPreparations[s.id] == s {
		g.closePreparationLocked(s, false)
	}
}
func (g *VisibilityGate) unlockAdmission(h AdmissionGuard) {
	if cleanup := h.Unlock(); cleanup != nil {
		g.afterUnlock = append(g.afterUnlock, cleanup)
	}
	g.unlockVisibility()
}
func admissionOutcome(outcome CommitOutcome, err error) (CommitOutcome, error) {
	if outcome == CommitAcknowledged && err == nil {
		return outcome, nil
	}
	if err == nil {
		err = ErrVisibilitySuperseded
	}
	if outcome == CommitNotCommitted {
		return outcome, err
	}
	return CommitUncertain, err
}
func (g *VisibilityGate) registeredQueueLocked(q *QueuedAdmission) bool {
	if q == nil || q.state == nil {
		return false
	}
	s := q.state
	return s.gate == g && s.generation == g.generation && s.id != 0 && g.queuedAdmissions[s.id] == s &&
		s.pin.entry != nil && g.entries[s.pin.id] == s.pin.entry && s.pin.entry.incarnation == s.pin.incarnation
}

// AdmitOwned performs attachment before requesting any new capacity. A seed
// gets one attempt, resumed only by the exact shared preparation token.
func (g *VisibilityGate) AdmitOwned(owner AdmissionOwner, preparation *AdmissionPreparation) (AdmissionResult, error) {
	if g == nil || !comparableAdmissionAuthority(owner) || owner.Context() == nil {
		return AdmissionResult{}, ErrVisibilitySuperseded
	}
	g.mu.Lock()
	var seed *lookupSeed
	for candidate := range g.lookupSeeds {
		if comparableObservationOwner(candidate.owner) && candidate.owner == owner {
			seed = candidate
			break
		}
	}
	var p *admissionPreparationState
	if seed == nil {
		g.unlockVisibility()
		return AdmissionResult{}, ErrVisibilitySuperseded
	}
	if preparation != nil {
		p = preparation.state
		if p == nil || p.gate != g || p.generation != g.generation || p.seed != seed || seed.preparation != p || p.closed || p.consumed || g.admissionPreparations[p.id] != p {
			g.unlockVisibility()
			return AdmissionResult{}, ErrVisibilitySuperseded
		}
	} else if seed.admissionStarted {
		g.unlockVisibility()
		return AdmissionResult{}, ErrVisibilitySuperseded
	}
	seed.admissionStarted = true
	// Consume permission independently of resource ownership. The driver closes
	// a refused/attached preparation only after its speculative resource release.
	if p != nil {
		p.consumed = true
	}
	var guard AdmissionGuard
	defer func() {
		if guard != nil {
			g.unlockAdmission(guard)
		} else {
			g.unlockVisibility()
		}
	}()
	if g.closed || g.ctx.Err() != nil || seed.remove || !g.currentOwnedPinLocked(seed.pin) || requestBudget(owner.Context()) == nil {
		return AdmissionResult{}, ErrVisibilitySuperseded
	}
	if err := owner.Context().Err(); err != nil {
		return AdmissionResult{}, err
	}
	for _, op := range g.sourceOperations {
		if op.owner == owner && !op.finished {
			return AdmissionResult{}, ErrVisibilityBusy
		}
	}
	guard = owner.LockAdmission(g)
	if err := guard.ValidateAdmission(); err != nil {
		return AdmissionResult{}, err
	}
	existing, err := guard.ExistingQueue()
	if err != nil {
		return AdmissionResult{}, err
	}
	if existing != nil {
		if !g.registeredQueueLocked(existing) || existing.state.running || existing.state.finished || existing.state.identity.Identity != seed.identity {
			return AdmissionResult{}, ErrVisibilitySuperseded
		}
		outcome, err := guard.CommitAdmission(existing)
		outcome, err = admissionOutcome(outcome, err)
		if outcome == CommitUncertain {
			g.closeLocked()
			guard.PoisonUncertain()
		}
		if outcome != CommitAcknowledged {
			return AdmissionResult{}, err
		}
		kind := AdmissionAttached
		if !guard.AcceptQueue(existing) {
			kind = AdmissionRetiring
		}
		return AdmissionResult{Kind: kind}, nil
	}
	if p == nil {
		if len(g.admissionPreparations)+len(g.queuedAdmissions) >= 64 {
			return AdmissionResult{}, ErrVisibilityBusy
		}
		if g.operationSequence == math.MaxUint64 {
			g.closeLocked()
			return AdmissionResult{}, ErrVisibilitySuperseded
		}
		if err := g.canPinOwnedLocked([]int64{seed.pin.id}, false); err != nil {
			return AdmissionResult{}, err
		}
		g.operationSequence++
		next := &admissionPreparationState{gate: g, generation: g.generation, id: g.operationSequence, seed: seed, pin: g.pinOwnedLocked(seed.pin.id)}
		if g.admissionPreparations == nil {
			g.admissionPreparations = make(map[uint64]*admissionPreparationState, 64)
		}
		g.admissionPreparations[next.id] = next
		seed.preparation = next
		return AdmissionResult{Kind: AdmissionNeedsPreparation, Preparation: &AdmissionPreparation{state: next}}, nil
	}
	binding, err := guard.PlanQueued()
	if err != nil {
		return AdmissionResult{}, err
	}
	if !comparableAdmissionAuthority(binding.Owner) || binding.Generation != 1 || !validQueueExecutionID(binding.ExecutionID) {
		return AdmissionResult{}, ErrVisibilitySuperseded
	}
	for _, q := range g.queuedAdmissions {
		if q.owner == binding.Owner || q.identity.ExecutionID == binding.ExecutionID {
			return AdmissionResult{}, ErrVisibilitySuperseded
		}
	}
	state := &queuedAdmissionState{gate: g, generation: g.generation, id: p.id, owner: binding.Owner, requested: seed.requested, identity: QueueIdentity{ExecutionID: binding.ExecutionID, Generation: binding.Generation, Identity: seed.identity}, pin: p.pin, completion: &QueueCompletion{done: make(chan struct{})}}
	state.completion.owner = state
	queue := &QueuedAdmission{state: state}
	if g.queuedAdmissions == nil {
		g.queuedAdmissions = make(map[uint64]*queuedAdmissionState, 64)
	}
	outcome, err := guard.CommitAdmission(nil)
	outcome, err = admissionOutcome(outcome, err)
	if outcome == CommitUncertain {
		g.closeLocked()
		guard.PoisonUncertain()
	}
	if outcome != CommitAcknowledged {
		return AdmissionResult{}, err
	}
	g.closePreparationLocked(p, true)
	g.queuedAdmissions[state.id] = state
	kind := AdmissionQueued
	if !guard.AcceptQueue(queue) {
		kind = AdmissionRetiring
	}
	return AdmissionResult{Kind: kind}, nil
}
func validQueueExecutionID(id string) bool {
	if len(id) < 1 || len(id) > 128 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// Terminate retains ownership on a definitely-uncommitted write. Exact retry
// remains valid after fencing or Close: epochs grant permission, not cleanup
// ownership. Reentrant calls return Pending and never wait in callback chains.
func (q *QueuedAdmission) Terminate(reason QueueEnd) (TerminationStatus, *QueueCompletion, error) {
	if q == nil || q.state == nil || q.state.gate == nil || reason < QueueExpired || reason > QueueCancelled {
		return TerminationRefused, nil, ErrVisibilitySuperseded
	}
	s := q.state
	g := s.gate
	g.mu.Lock()
	if s.completion == nil || s.completion.owner != s {
		g.unlockVisibility()
		return TerminationRefused, nil, ErrVisibilitySuperseded
	}
	if s.finished {
		result, err := s.completion.Result()
		g.unlockVisibility()
		return result, s.completion, err
	}
	if !g.registeredQueueLocked(q) {
		g.unlockVisibility()
		return TerminationRefused, nil, ErrVisibilitySuperseded
	}
	if s.worker != nil && !s.worker.returned {
		if !s.running {
			guard := s.worker.owner.LockWorker(g)
			if err := guard.ValidateWorker(s.identity, true); err != nil {
				if cleanup := guard.Unlock(); cleanup != nil {
					g.afterUnlock = append(g.afterUnlock, cleanup)
				}
				g.unlockVisibility()
				return TerminationRefused, s.completion, err
			}
			s.attempt = &QueueTerminationAttempt{state: &queueTerminationAttemptState{done: make(chan struct{})}}
			s.running = true
			s.workerPending = true
			g.fenceOwnedPinsLocked([]ownedPin{s.pin})
			guard.RetireWorker(reason)
			if cleanup := guard.Unlock(); cleanup != nil {
				g.afterUnlock = append(g.afterUnlock, cleanup)
			}
		}
		g.unlockVisibility()
		return TerminationPending, s.completion, nil
	}
	if s.running && !s.workerPending {
		g.unlockVisibility()
		return TerminationPending, s.completion, nil
	}
	guard := s.owner.LockQueue(g)
	status, err := guard.ValidateQueue(s.identity)
	if err != nil || status < QueueNeedsTerminalCommit || status > QueuePoisoned {
		if s.workerPending {
			s.workerPending = false
			s.running = false
			s.attempt.state.status = TerminationRefused
			if err == nil {
				err = ErrVisibilitySuperseded
			}
			s.attempt.state.err = err
			close(s.attempt.state.done)
		}
		if cleanup := guard.Unlock(); cleanup != nil {
			g.afterUnlock = append(g.afterUnlock, func() { _ = cleanup() })
		}
		g.unlockVisibility()
		if err == nil {
			err = ErrVisibilitySuperseded
		}
		return TerminationRefused, s.completion, err
	}
	if !s.workerPending {
		s.attempt = &QueueTerminationAttempt{state: &queueTerminationAttemptState{done: make(chan struct{})}}
	}
	s.workerPending = false
	attempt := s.attempt.state
	s.running = true
	g.fenceOwnedPinsLocked([]ownedPin{s.pin})
	outcome := CommitAcknowledged
	if status == QueueNeedsTerminalCommit {
		outcome, err = guard.TerminateQueue(reason)
		outcome, err = admissionOutcome(outcome, err)
		if outcome == CommitUncertain {
			g.closeLocked()
			guard.PoisonUncertain()
		}
	}
	var cleanupErr error
	if cleanup := guard.Unlock(); cleanup != nil {
		g.afterUnlock = append(g.afterUnlock, func() { cleanupErr = cleanup() })
	} else if outcome != CommitNotCommitted {
		cleanupErr = ErrVisibilitySuperseded
	}
	// Keep running and the pin/registration charged while all callbacks execute.
	g.unlockVisibility()
	g.mu.Lock()
	s.running = false
	result := TerminationComplete
	if cleanupErr != nil {
		result = TerminationCleanupFailed
		err = errors.Join(err, cleanupErr)
	} else if outcome == CommitNotCommitted {
		result = TerminationNotCommitted
	}
	if result != TerminationComplete {
		attempt.status, attempt.err = result, err
		close(attempt.done)
		g.unlockVisibility()
		return result, s.completion, err
	}
	s.finalizing = true
	s.running = true
	s.completion.err = err
	g.completeQueuedLocked(s)
	g.unlockVisibility()
	result, finalErr := s.completion.Result()
	return result, s.completion, finalErr
}

// Physical cleanup alone is insufficient while an owned lookup still retains
// either alias barrier. The barrier-drop sweep completes this same attempt.
func (g *VisibilityGate) completeQueuedLocked(s *queuedAdmissionState) {
	if !s.finalizing || s.finished {
		return
	}
	if s.worker != nil {
		if _, retained := g.lookupSeeds[s.worker.seed]; retained {
			return
		}
	}
	delete(g.queuedAdmissions, s.id)
	g.dropOwnedPinLocked(s.pin)
	s.finished = true
	s.running = false
	close(s.completion.done)
	s.attempt.state.status, s.attempt.state.err = TerminationComplete, s.completion.err
	close(s.attempt.state.done)
}
