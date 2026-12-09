package walkthrough

import (
	"errors"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type admitProbeResult struct {
	observation intentObservation
	kind        githubclient.AdmissionKind
}
type probeAdmission struct {
	accountingTurn *admissionAccountingTurn

	ready       *readyReuseProof
	seed        *probeAcquisitionSeed
	descriptor  contentIdentityDescriptor
	key         string
	inventory   generation.AccountingInventory
	prepared    *queuedExecution
	preparation *githubclient.AdmissionPreparation
	result      admitProbeResult
}
type probeAdmissionGuard struct {
	owner     *probeObservationOwner
	gate      *githubclient.VisibilityGate
	plan      *probeAdmission
	target    *queuedExecution
	promotion *targetPromotion
	candidate controlSnapshot
	committed bool
}

// This driver owns preparation, metadata/ref and admission through one physical
// return. The older metadata-only acquire result cannot be resumed here.
func (a *probeAcquisitionAdapter) acquireAndAdmit(h probeHandle) (admitProbeResult, error) {
	if a == nil || a.runtime == nil || a.runtime.owner.store == nil {
		return admitProbeResult{}, errProbeOwner
	}
	s := a.runtime.owner.store
	s.mu.Lock()
	configured := s.runtime == a.runtime && a.runtime.offline != nil && a.runtime.offline.adapter == a
	s.unlockControl()
	if !configured {
		return admitProbeResult{}, errProbeOwner
	}
	run, err := a.startAcquisition(h)
	if err != nil {
		return admitProbeResult{}, err
	}
	defer run.returned()
	seed, err := a.acquireSeed(run)
	var result admitProbeResult
	if err == nil {
		result, err = a.admitSeed(seed)
	}
	if err != nil {
		err = errors.Join(err, a.finishAcquisitionError(h, err))
	}
	return result, err
}
func (a *probeAcquisitionAdapter) admitSeed(seed *probeAcquisitionSeed) (answer admitProbeResult, returnErr error) {
	if a == nil || a.runtime == nil || a.runtime.owner.store == nil {
		return admitProbeResult{}, errProbeOwner
	}
	r := a.runtime
	s := r.owner.store
	o := r.offline
	if o == nil || seed == nil || seed.owner == nil || seed.owner.adapter != a {
		return admitProbeResult{}, errProbeOwner
	}
	s.mu.Lock()
	run := seed.owner.run
	exact := s.runtime == r && r.observationAdapter == a && o.adapter == a && run != nil && run.session != nil && run.runtime == r && run.observation == seed.owner && run.seed == seed && run.admission == nil && r.sessions[run.session.id] == run.session
	var preflightErr error
	if !exact {
		preflightErr = errProbeOwner
	} else {
		preflightErr = (&probeObservationGuard{seed.owner, a.gate}).validate()
	}
	s.unlockControl()
	if preflightErr != nil {
		return admitProbeResult{}, preflightErr
	}
	identity := Identity{RepoID: seed.repo.ID, Owner: seed.repo.Owner, Name: seed.repo.Name, Commit: seed.commit}
	// Source acquisition supports more commit encodings than durable control.
	// Refuse this target locally; never truncate or revoke a verified repository.
	if !validControlIdentity(identity) {
		return admitProbeResult{}, errJobIdentity
	}
	descriptor := o.descriptor
	descriptor.Identity = identity
	key, err := contentIdentityKey(descriptor)
	if err != nil {
		return admitProbeResult{}, err
	}
	s.mu.Lock()
	observation := probeObservationGuard{seed.owner, a.gate}
	if err = observation.validate(); err == nil && (seed.owner.run.seed != seed || seed.owner.run.admission != nil) {
		err = errProbeOwner
	}
	if err == nil {
		seed.owner.run.admission = &probeAdmission{seed: seed, descriptor: descriptor, key: key}
	}
	s.unlockControl()
	if err != nil {
		return admitProbeResult{}, err
	}
	if ready, err := a.prepareReadyReuse(seed); err != nil {
		return admitProbeResult{}, err
	} else if ready {
		permit, err := a.gate.CheckOwned(seed.owner, githubclient.VisibilityIdentity{RepoID: seed.repo.ID, Owner: seed.repo.Owner, Name: seed.repo.Name})
		if err != nil {
			return admitProbeResult{}, err
		}
		defer permit.Close()
		if err := a.admitReadyAccounted(seed, permit); err != nil {
			return admitProbeResult{}, err
		}
		s.mu.Lock()
		answer = seed.owner.run.admission.result
		s.unlockControl()
		return answer, nil
	}
	result, err := a.admitOwnedAccounted(seed, nil)
	if err != nil {
		return admitProbeResult{}, err
	}
	if result.Kind == githubclient.AdmissionNeedsPreparation {
		preparation := result.Preparation
		s.mu.Lock()
		seed.owner.run.admission.preparation = preparation
		s.unlockControl()
		prepared, prepareErr := a.prepareQueued(seed)
		if prepareErr != nil {
			preparation.Close()
			return admitProbeResult{}, prepareErr
		}
		// Resource cleanup precedes the driver's outer returned defer. Only an
		// acknowledged registry assignment transfers this lease to queue ownership.
		defer func() { returnErr = errors.Join(returnErr, a.releasePreparation(seed, prepared)) }()
		result, err = a.admitOwnedAccounted(seed, result.Preparation)
		if err != nil {
			return admitProbeResult{}, err
		}
	}
	s.mu.Lock()
	answer = seed.owner.run.admission.result
	answer.kind = result.Kind
	s.unlockControl()
	return answer, nil
}

// The physical driver owns this exact reservation until acknowledgement or
// actual release. A failed release survives its outer returned defer.
func (a *probeAcquisitionAdapter) releasePreparation(seed *probeAcquisitionSeed, q *queuedExecution) error {
	r := a.runtime
	s := r.owner.store
	s.mu.Lock()
	run := seed.owner.run
	if s.runtime != r || r.observationAdapter != a || seed.owner.adapter != a || run.seed != seed || run.observation != seed.owner || run.admission == nil || run.admission.prepared != q || q.creator != run.session || q.runtime != r || q.preparation == nil || run.admission.preparation != q.preparation {
		s.unlockControl()
		return errProbeOwner
	}
	if q.accepted || q.released {
		s.unlockControl()
		return nil
	}
	if q.releaseErr != nil {
		err := q.releaseErr
		s.unlockControl()
		return err
	}
	r.preparationCleanup[q] = struct{}{}
	s.unlockControl()
	q.timer.Stop()
	err := r.offline.artifacts.Release(q.reservation)
	if err != nil {
		s.mu.Lock()
		q.releaseErr = err
		s.poisonLocked()
		r.stopErr = errors.Join(r.stopErr, err)
		s.unlockControl()
		return err
	}
	q.preparation.Close() // gate before control; resource release already confirmed.
	s.mu.Lock()
	q.released = true
	delete(r.preparationCleanup, q)
	r.signalDrainLocked()
	s.unlockControl()
	return nil
}

func (a *probeAcquisitionAdapter) prepareQueued(seed *probeAcquisitionSeed) (*queuedExecution, error) {
	r := a.runtime
	s := r.owner.store
	s.mu.Lock()
	guard := probeAdmissionGuard{owner: seed.owner, gate: a.gate}
	if err := guard.validateStructure(); err != nil {
		s.unlockControl()
		return nil, err
	}
	now := r.now()
	deadline := now.Add(r.offline.queueTimeout)
	if !validControlTime(now.UTC()) || !validControlTime(deadline.UTC()) || !deadline.After(now) {
		s.unlockControl()
		return nil, errIntentRequest
	}
	id, err := newIntentID(s.snapshot)
	q := &queuedExecution{seed: seed, start: make(chan struct{}, 1), preparation: guard.plan.preparation, runtime: r, id: id, generation: 1, identity: guard.plan.descriptor.Identity, descriptor: guard.plan.descriptor, key: guard.plan.key, created: now.UTC(), deadline: deadline, creator: seed.owner.run.session, wake: make(chan struct{}, 1)}
	if err == nil {
		_, err = guard.admissionCandidate(q, true)
	}
	s.unlockControl()
	if err != nil {
		return nil, err
	}
	// Reserve can block, but cannot extend either original probe or fixed queue expiry.
	reservation, err := r.offline.artifacts.Reserve(artifactReservationRequest{ExecutionID: id, Generation: 1, ContentKey: guard.plan.key, MaximumBytes: maxArtifactEncodedBytes, Deadline: deadline.UTC()})
	if err != nil {
		return nil, err
	}
	q.reservation = reservation
	q.timer = time.NewTimer(time.Until(deadline))
	s.mu.Lock()
	seed.owner.run.admission.prepared = q
	s.unlockControl()
	return q, nil
}
func (o *probeObservationOwner) LockAdmission(g *githubclient.VisibilityGate) githubclient.AdmissionGuard {
	o.adapter.runtime.owner.store.mu.Lock()
	return &probeAdmissionGuard{owner: o, gate: g}
}
func (h *probeAdmissionGuard) Unlock() func() {
	return unlockAdmissionAccounting(h.owner.adapter.runtime.owner.store, h.owner.run.admission)
}
func (h *probeAdmissionGuard) validateStructure() error {
	o := h.owner
	r := o.adapter.runtime
	s := r.owner.store
	if err := (&probeObservationGuard{o, h.gate}).validate(); err != nil {
		return err
	}
	p := o.run.admission
	if r.offline == nil || r.offline.adapter != o.adapter || p == nil || p.seed == nil || o.run.seed != p.seed || p.seed.owner != o || p.seed.budget != o.budget || p.seed.metadataObservedAt != o.metadataObservedAt || p.seed.commit != o.run.resolvedCommit {
		return errProbeOwner
	}
	a := r.associations[o.run]
	if a == nil || a.owner != o || p.seed.repo.ID != a.repo.ID || p.seed.repo.Owner != a.repo.Owner || p.seed.repo.Name != a.repo.Name || p.descriptor.Identity != (Identity{RepoID: a.repo.ID, Owner: a.repo.Owner, Name: a.repo.Name, Commit: o.run.resolvedCommit}) {
		return errProbeOwner
	}
	source, err := sourceIdentityFor(p.descriptor.Identity)
	if err != nil || s.accountingBarriers.Blocks(source) {
		return errControlAccountingUnreconciled
	}
	if p.seed.apiAttempts < 0 || p.seed.apiAttempts > o.adapter.limits.MaxAPICalls {
		return errProbeOwner
	}
	h.plan = p
	return nil
}
func (h *probeAdmissionGuard) ValidateAdmission() error {
	if err := h.validateStructure(); err != nil {
		return err
	}
	r := h.owner.adapter.runtime
	turn := h.plan.accountingTurn
	if turn == nil || turn.owner != r.offline || turn.plan != h.plan {
		return errProbeOwner
	}
	if !controlCheckpointMatchesInventory(r.owner.store.snapshot.Accounting, h.plan.inventory) {
		r.owner.store.poisonLocked()
		return errControlAccountingUnreconciled
	}
	return r.validateSuccessorAdmissionLocked(r.intentLocked(h.owner.run.session.id), h.plan.inventory, h.plan.descriptor.Identity.RepoID)
}
func (h *probeAdmissionGuard) ExistingQueue() (*githubclient.QueuedAdmission, error) {
	r := h.owner.adapter.runtime
	promotion, err := r.policy.preparePromotion(h.owner.run.session.target, canonicalAdmissionTarget(h.plan.seed.repo.ID))
	if err != nil {
		return nil, err
	}
	h.promotion = promotion
	for _, e := range r.owner.store.snapshot.Executions {
		if e.ContentKey != h.plan.key {
			continue
		}
		if e.State == executionReady {
			return nil, ErrSourceUnavailable
		}
		if !activeExecutionState(e.State) {
			continue
		}
		q := r.queues[e.ID]
		if q == nil || !q.eligible || q.handle == nil || !q.admissionCurrentLocked() || e.Generation != q.generation {
			return nil, ErrSourceUnavailable
		}
		h.target = q
		candidate, err := h.admissionCandidate(q, false)
		if err != nil {
			return nil, err
		}
		h.candidate = candidate
		return q.handle, nil
	}
	return nil, nil
}
func (h *probeAdmissionGuard) PlanQueued() (githubclient.QueueBinding, error) {
	q := h.plan.prepared
	r := h.owner.adapter.runtime
	if q == nil || q.runtime != r || q.creator != h.owner.run.session || q.generation != 1 || q.accepted || q.reservation.store != r.offline.artifacts || q.identity != h.plan.descriptor.Identity || q.key != h.plan.key || !r.now().Before(q.deadline) || len(r.queues) >= 64 {
		return githubclient.QueueBinding{}, errProbeOwner
	}
	if r.queues[q.id] != nil {
		return githubclient.QueueBinding{}, errProbeOwner
	}
	candidate, err := h.admissionCandidate(q, true)
	if err != nil {
		return githubclient.QueueBinding{}, err
	}
	h.target = q
	h.candidate = candidate
	return githubclient.QueueBinding{Owner: q, ExecutionID: q.id, Generation: q.generation}, nil
}
func (h *probeAdmissionGuard) admissionCandidate(q *queuedExecution, create bool) (controlSnapshot, error) {
	r := h.owner.adapter.runtime
	s := r.owner.store
	now := r.now().UTC()
	candidate := cloneControlSnapshot(s.snapshot)
	if create {
		candidate.Executions = append(candidate.Executions, controlExecution{ID: q.id, Identity: q.identity, Descriptor: q.descriptor, ContentKey: q.key, State: executionQueued, Eligible: true, Generation: 1, Created: q.created, Updated: laterControlTime(now, q.created), QueueDeadline: q.deadline.UTC(), AcquisitionLimits: h.owner.adapter.limits, APIAttempts: h.plan.seed.apiAttempts, MaxCalls: r.offline.maxCalls, MaxGenerationMicros: r.offline.maxGenerationMicros, GrowthCeiling: maxControlExecutionBytes})
	}
	found := false
	for n := range candidate.Intents {
		i := &candidate.Intents[n]
		if i.ID != h.owner.run.session.id {
			continue
		}
		found = true
		if i.State != "probe" || i.Interest != "attached" {
			return controlSnapshot{}, errProbeOwner
		}
		identity, descriptor := q.identity, q.descriptor
		i.Identity, i.Descriptor = &identity, &descriptor
		i.ContentKey, i.ExecutionID = q.key, q.id
		i.State = string(executionIn(&candidate, q.id).State)
		i.Admitted = laterControlTime(laterControlTime(now, i.Updated), h.plan.seed.metadataObservedAt)
		i.Updated = i.Admitted
		i.AdmissionAudit = &controlAdmissionAudit{Version: 1, VerifiedRequestedAlias: true, MetadataObservedAt: h.plan.seed.metadataObservedAt}
	}
	if !found {
		return controlSnapshot{}, errProbeOwner
	}
	if _, err := encodeControlSnapshot(candidate); err != nil {
		return controlSnapshot{}, err
	}
	return candidate, nil
}
func (h *probeAdmissionGuard) CommitAdmission(handle *githubclient.QueuedAdmission) (githubclient.CommitOutcome, error) {
	r := h.owner.adapter.runtime
	s := r.owner.store
	if err := h.ValidateAdmission(); err != nil {
		return githubclient.CommitNotCommitted, err
	}
	if h.target == nil || (handle != nil && h.target.handle != handle) || (handle == nil && h.target != h.plan.prepared) || !h.target.admissionCurrentLocked() {
		return githubclient.CommitNotCommitted, errProbeOwner
	}
	if err := s.commitRuntimeSnapshotLocked(s.snapshot.Revision, h.candidate); err != nil {
		if s.failed {
			return githubclient.CommitUncertain, err
		}
		return githubclient.CommitNotCommitted, err
	}
	h.committed = true
	return githubclient.CommitAcknowledged, nil
}
func (h *probeAdmissionGuard) AcceptQueue(handle *githubclient.QueuedAdmission) bool {
	r := h.owner.adapter.runtime
	s := r.owner.store
	q := h.target
	if !h.committed || q == nil {
		panic("walkthrough: unacknowledged queue handoff")
	}
	fresh := q.handle == nil
	if fresh {
		if r.offline.workers != nil && r.offline.workers.logger != nil {
			q.diagnostics = &workerDiagnostics{logger: r.offline.workers.logger, id: q.id, admitted: time.Now()}
		}
		q.handle = handle
		q.accepted = true
		q.admittedRevision = s.snapshot.Revision
		q.eligible = true
		r.queues[q.id] = q
		s.afterUnlock = append(s.afterUnlock, func() { go q.run() })
	}
	h.promotion.apply(r.policy)
	session := h.owner.run.session
	session.target = canonicalAdmissionTarget(q.identity.RepoID)
	session.admitted = q
	r.retireLocked(session)
	h.plan.result = admitProbeResult{observation: observeIntent(*r.intentLocked(session.id)), kind: githubclient.AdmissionQueued}
	if r.stopping || r.ctx.Err() != nil {
		r.requestQueueEndLocked(q, githubclient.QueueStopped)
	} else if !q.admissionCurrentLocked() {
		r.requestQueueEndLocked(q, githubclient.QueueExpired)
	}
	return q.eligible
}
func (h *probeAdmissionGuard) PoisonUncertain() { h.owner.adapter.runtime.owner.store.poisonLocked() }
