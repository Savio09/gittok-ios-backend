package githubclient

import (
	"context"
	"errors"
)

const AdmissionReady AdmissionKind = AdmissionRetiring + 1

type ReadyAdmissionOwner interface {
	ObservationOwner
	LockReadyAdmission(*VisibilityGate) ReadyAdmissionGuard
}
type ReadyAdmissionGuard interface {
	ValidateReady() error
	CommitReady() (CommitOutcome, error)
	AcceptReady()
	PoisonUncertain()
	Unlock() func()
}

// OwnedVisibilityPermit owns the pin from one exact, current acquisition check.
// Copies share consumption; this permission is only consumed by typed admission.
type OwnedVisibilityPermit struct{ state *ownedVisibilityPermitState }
type ownedVisibilityPermitState struct {
	self       *ownedVisibilityPermitState
	gate       *VisibilityGate
	generation [16]byte
	owner      ObservationOwner
	seed       *lookupSeed
	ctx        context.Context
	identity   VisibilityIdentity
	pin        ownedPin
	closed     bool // gate.mu
}

func (p *OwnedVisibilityPermit) Close() {
	if p == nil || p.state == nil || p.state.self != p.state || p.state.gate == nil {
		return
	}
	s := p.state
	g := s.gate
	g.mu.Lock()
	defer g.unlockVisibility()
	g.closeOwnedPermitLocked(s)
}
func (g *VisibilityGate) closeOwnedPermitLocked(s *ownedVisibilityPermitState) {
	if s.closed {
		return
	}
	s.closed = true
	g.dropOwnedPinLocked(s.pin)
}

// CheckOwned performs a fresh metadata request on the original client/context/
// budget. Source enrollment supplies physical capacity; metadata classification
// is deliberately stronger than the ref/tree/content Finish contract.
func (g *VisibilityGate) CheckOwned(owner ObservationOwner, identity VisibilityIdentity) (*OwnedVisibilityPermit, error) {
	if g == nil {
		return nil, ErrVisibilitySuperseded
	}
	op, err := g.BeginSourceRequest(owner, identity)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	consumed := op.state.seed.admissionStarted
	g.unlockVisibility()
	if consumed {
		return g.finishOwnedCheck(op.state, Repo{}, ErrVisibilitySuperseded)
	}
	repo, resultErr := g.reader.GetRepo(op.state.ctx, identity.Owner, identity.Name)
	return g.finishOwnedCheck(op.state, repo, resultErr)
}
func (g *VisibilityGate) finishOwnedCheck(s *sourceObservationState, repo Repo, resultErr error) (*OwnedVisibilityPermit, error) {
	g.mu.Lock()
	if s.finished || s.generation != g.generation || s.id == 0 || g.sourceOperations[s.id] != s {
		g.unlockVisibility()
		return nil, ErrVisibilitySuperseded
	}
	s.finished = true
	delete(g.sourceOperations, s.id)
	transfer := false
	var guard ObservationGuard
	defer func() {
		if !transfer {
			g.dropOwnedPinLocked(s.pin)
		}
		g.active--
		g.waiters--
		if guard != nil {
			g.unlockObservation(guard)
		} else {
			g.unlockVisibility()
		}
	}()
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	if s.retired || g.closed || g.ctx.Err() != nil || s.seed.remove || s.seed.admissionStarted || !g.currentOwnedPinLocked(s.pin) || !g.currentOwnedPinLocked(s.seed.pin) {
		return nil, ErrVisibilitySuperseded
	}
	if _, ok := g.lookupSeeds[s.seed]; !ok {
		return nil, ErrVisibilitySuperseded
	}
	guard = s.owner.LockObservation(g)
	if err := guard.ValidateSource(s.identity); err != nil {
		return nil, err
	}
	concrete := errors.Is(resultErr, ErrCredentialPolicy) || errors.Is(resultErr, ErrNotFound)
	canonical := RepositorySlug{repo.Owner, repo.Name}
	if resultErr == nil {
		if repo.ID <= 0 || !validOwnedSlug(canonical) || repo.DefaultBranch == "" {
			resultErr = ErrVisibilityChanged
		} else if !repo.Public {
			resultErr = ErrVisibilityChanged
			concrete = true
		} else if repo.ID != s.identity.RepoID || normalizedSlug(canonical) != normalizedSlug(RepositorySlug{s.identity.Owner, s.identity.Name}) {
			resultErr = ErrVisibilityChanged
			concrete = true
		}
	}
	if resultErr != nil {
		g.fenceOwnedPinsLocked([]ownedPin{s.pin})
		if concrete {
			if err := guard.RevokeRepositories([]int64{s.identity.RepoID}); err != nil {
				g.closeLocked()
				resultErr = errors.Join(resultErr, err)
			}
		}
		return nil, resultErr
	}
	state := &ownedVisibilityPermitState{gate: g, generation: g.generation, owner: s.owner, seed: s.seed, ctx: s.ctx, identity: s.identity, pin: s.pin}
	state.self = state
	transfer = true
	return &OwnedVisibilityPermit{state}, nil
}

// AdmitReady consumes one owner-bound check and performs only the owner's typed
// receipt transaction. Foreign/forged handles cannot consume a legitimate pin.
func (g *VisibilityGate) AdmitReady(owner ReadyAdmissionOwner, p *OwnedVisibilityPermit) error {
	if g == nil || !comparableAdmissionAuthority(owner) || p == nil || p.state == nil {
		return ErrVisibilitySuperseded
	}
	s := p.state
	if s.self != s || s.gate != g || !comparableObservationOwner(s.owner) || s.owner != owner {
		return ErrVisibilitySuperseded
	}
	g.mu.Lock()
	if s.closed || s.generation != g.generation {
		g.unlockVisibility()
		return ErrVisibilitySuperseded
	}
	var guard ReadyAdmissionGuard
	defer func() {
		g.closeOwnedPermitLocked(s)
		if guard != nil {
			if cleanup := guard.Unlock(); cleanup != nil {
				g.afterUnlock = append(g.afterUnlock, cleanup)
			}
		}
		g.unlockVisibility()
	}()
	if s.seed.admissionStarted {
		return ErrVisibilitySuperseded
	}
	s.seed.admissionStarted = true
	if g.closed || g.ctx.Err() != nil || s.seed.remove || !g.currentOwnedPinLocked(s.pin) || !g.currentOwnedPinLocked(s.seed.pin) {
		return ErrVisibilitySuperseded
	}
	if _, ok := g.lookupSeeds[s.seed]; !ok {
		return ErrVisibilitySuperseded
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	for _, op := range g.sourceOperations {
		if op.owner == owner && !op.finished {
			return ErrVisibilityBusy
		}
	}
	guard = owner.LockReadyAdmission(g)
	if err := guard.ValidateReady(); err != nil {
		return err
	}
	outcome, err := guard.CommitReady()
	outcome, err = admissionOutcome(outcome, err)
	if outcome == CommitUncertain {
		g.closeLocked()
		guard.PoisonUncertain()
	}
	if outcome != CommitAcknowledged {
		return err
	}
	guard.AcceptReady()
	return nil
}
