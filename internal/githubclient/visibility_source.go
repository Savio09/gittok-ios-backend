package githubclient

import (
	"context"
	"errors"
	"math"
	"reflect"
)

// SourceObservation owns one bounded physical source request. Value copies
// share retirement/completion. Always call Finish after actual synchronous
// return, including errors and after Close; Close cannot prove physical return.
type SourceObservation struct{ state *sourceObservationState }
type sourceObservationState struct {
	gate              *VisibilityGate
	id                uint64
	generation        [16]byte
	owner             ObservationOwner
	identity          VisibilityIdentity
	ctx               context.Context
	seed              *lookupSeed
	pin               ownedPin
	retired, finished bool // gate.mu
}

func comparableObservationOwner(owner ObservationOwner) bool {
	value := reflect.ValueOf(owner)
	return value.IsValid() && value.Comparable() && !(value.Kind() == reflect.Pointer && value.IsNil())
}
func (g *VisibilityGate) currentOwnedPinLocked(pin ownedPin) bool {
	return pin.entry != nil && g.entries[pin.id] == pin.entry && pin.entry.incarnation == pin.incarnation && pin.entry.epoch == pin.epoch
}

// BeginSourceRequest validates the exact accepted seed before reserving work.
// It borrows the immutable original acquisition context/budget, never a new one.
func (g *VisibilityGate) BeginSourceRequest(owner ObservationOwner, identity VisibilityIdentity) (*SourceObservation, error) {
	if !comparableObservationOwner(owner) || owner.Context() == nil || identity.RepoID <= 0 || !validOwnedSlug(RepositorySlug{identity.Owner, identity.Name}) {
		return nil, ErrVisibilitySuperseded
	}
	ctx := owner.Context()
	g.mu.Lock()
	guard := owner.LockObservation(g)
	defer g.unlockObservation(guard)
	if err := guard.ValidateSource(identity); err != nil {
		return nil, err
	}
	if g.closed || g.ctx.Err() != nil {
		return nil, ErrVisibilitySuperseded
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if requestBudget(ctx) == nil {
		return nil, ErrVisibilitySuperseded
	}
	var seed *lookupSeed
	for candidate := range g.lookupSeeds {
		if comparableObservationOwner(candidate.owner) && candidate.owner == owner {
			seed = candidate
			break
		}
	}
	if seed == nil || seed.remove || seed.pin.id != identity.RepoID || seed.canonical != normalizedSlug(RepositorySlug{identity.Owner, identity.Name}) || !g.currentOwnedPinLocked(seed.pin) {
		return nil, ErrVisibilitySuperseded
	}
	if g.active >= g.limits.MaxActive {
		return nil, ErrVisibilityBusy
	}
	if g.operationSequence == math.MaxUint64 {
		g.closeLocked()
		return nil, ErrVisibilitySuperseded
	}
	if err := g.canPinOwnedLocked([]int64{identity.RepoID}, true); err != nil {
		return nil, err
	}
	g.operationSequence++
	state := &sourceObservationState{gate: g, id: g.operationSequence, generation: g.generation, owner: owner, identity: identity, ctx: ctx, seed: seed, pin: g.pinOwnedLocked(identity.RepoID)}
	if g.sourceOperations == nil {
		g.sourceOperations = map[uint64]*sourceObservationState{}
	}
	g.sourceOperations[state.id] = state
	g.active++
	g.waiters++
	return &SourceObservation{state: state}, nil
}

// Finish is the caller's actual-return proof. Repeated/stale/copied calls cannot
// release another operation or replay a repository revocation.
func (o *SourceObservation) Finish(resultErr error) error {
	if o == nil || o.state == nil {
		return ErrVisibilitySuperseded
	}
	state := o.state
	g := state.gate
	g.mu.Lock()
	if state.finished || state.id == 0 || state.generation != g.generation || g.sourceOperations[state.id] != state {
		g.unlockVisibility()
		return ErrVisibilitySuperseded
	}
	state.finished = true
	delete(g.sourceOperations, state.id)
	var guard ObservationGuard
	defer func() {
		g.dropOwnedPinLocked(state.pin)
		g.active--
		g.waiters--
		if guard != nil {
			g.unlockObservation(guard)
		} else {
			g.unlockVisibility()
		}
	}()
	if err := state.ctx.Err(); err != nil {
		return err
	}
	if state.retired || g.closed || g.ctx.Err() != nil {
		return ErrVisibilitySuperseded
	}
	if _, ok := g.lookupSeeds[state.seed]; !ok || state.seed.remove || !g.currentOwnedPinLocked(state.seed.pin) || !g.currentOwnedPinLocked(state.pin) {
		return ErrVisibilitySuperseded
	}
	guard = state.owner.LockObservation(g)
	if err := guard.ValidateSource(state.identity); err != nil {
		return err
	}
	if resultErr != nil {
		g.fenceOwnedPinsLocked([]ownedPin{state.pin})
		if errors.Is(resultErr, ErrCredentialPolicy) {
			if err := guard.RevokeRepositories([]int64{state.identity.RepoID}); err != nil {
				g.closeLocked()
				resultErr = errors.Join(resultErr, err)
			}
		}
	}
	return resultErr
}

// Close retires permission without releasing physical capacity or the seed.
func (o *SourceObservation) Close() {
	if o == nil || o.state == nil {
		return
	}
	state := o.state
	g := state.gate
	g.mu.Lock()
	defer g.unlockVisibility()
	if state.finished || state.generation != g.generation || g.sourceOperations[state.id] != state {
		return
	}
	state.retired = true
}
