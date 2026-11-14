package githubclient

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
)

// RepositorySlug is a normalized requested or verified canonical repository.
type RepositorySlug struct{ Owner, Name string }

// ObservationOwner binds one physical probe, its gate and original budget.
type ObservationOwner interface {
	Context() context.Context
	LockObservation(*VisibilityGate) ObservationGuard
}

// The gate is held before this guard acquires control. Unlock's cleanup must
// run after both locks are released, including rejection and poison paths.
type ObservationGuard interface {
	ValidateLookup(RepositorySlug) error
	ValidateSource(VisibilityIdentity) error
	// ClaimLookup consumes this owner once, including capacity/failure outcomes.
	ClaimLookup(RepositorySlug) error
	// Compare verified canonical identities, including requested aliases.
	ValidateResult(RepositorySlug, Repo) error
	KnownIDs(RepositorySlug) ([]int64, error)
	// Store only this gate-created callback; queue it after control unlock.
	AcceptLookup(RepositorySlug, Repo, func(bool)) error
	// Identity-only removal after actual return, even following session deletion.
	ReleaseLookup() bool
	RevokeRepositories([]int64) error
	Unlock() func()
}

func (g *VisibilityGate) LookupOwned(owner ObservationOwner, slug RepositorySlug) (Repo, error) {
	if !validOwnedSlug(slug) {
		return Repo{}, ErrVisibilityChanged
	}
	slug = normalizedSlug(slug)
	op, err := g.enrollLookup(owner, slug)
	if err != nil {
		return Repo{}, err
	}
	repo, resultErr := g.reader.GetRepo(op.ctx, slug.Owner, slug.Name)
	return g.finishLookup(op, repo, resultErr)
}

// A seed retains one pin independently of physical observation occupancy.
// Only its exact callback can request removal; the registry stays until both
// slug barriers and the control owner's actual-return proof permit removal.
type lookupSeed struct {
	execution            *queuedAdmissionState // A worker borrows its execution's retained pin.
	owner                ObservationOwner
	requested, canonical RepositorySlug
	pin                  ownedPin
	identity             VisibilityIdentity
	admissionStarted     bool
	preparation          *admissionPreparationState
	remove               bool
}
type ownedPin struct {
	id                 int64
	entry              *visibilityEntry
	incarnation, epoch uint64
}
type ownedLookup struct {
	id              uint64
	generation      [16]byte
	owner           ObservationOwner
	ctx             context.Context
	slug            RepositorySlug
	ids             []int64
	pins            []ownedPin
	failureRevision uint64
}

func validOwnedSlug(slug RepositorySlug) bool {
	if len(slug.Owner) < 1 || len(slug.Owner) > 39 || len(slug.Name) < 1 || len(slug.Name) > 100 {
		return false
	}
	for n, c := range slug.Owner {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' && n > 0) {
			return false
		}
	}
	for _, c := range slug.Name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return slug.Name != "." && slug.Name != ".."
}
func normalizedSlug(slug RepositorySlug) RepositorySlug {
	return RepositorySlug{strings.ToLower(slug.Owner), strings.ToLower(slug.Name)}
}
func boundedLookupIDs(ids []int64, limit int) ([]int64, error) {
	if len(ids) > limit {
		return nil, ErrVisibilityBusy
	}
	seen := map[int64]bool{}
	copyIDs := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 || seen[id] {
			return nil, ErrVisibilitySuperseded
		}
		seen[id] = true
		copyIDs = append(copyIDs, id)
	}
	slices.Sort(copyIDs)
	return copyIDs, nil
}
func (g *VisibilityGate) unlockObservation(h ObservationGuard) {
	if cleanup := h.Unlock(); cleanup != nil {
		g.afterUnlock = append(g.afterUnlock, cleanup)
	}
	g.unlockVisibility()
}
func (g *VisibilityGate) unlockVisibility() {
	g.sweepLookupSeedsLocked()
	cleanup := g.afterUnlock
	g.afterUnlock = nil
	g.mu.Unlock()
	for _, f := range cleanup {
		f()
	}
}
func (g *VisibilityGate) sweepLookupSeedsLocked() {
	for seed := range g.lookupSeeds {
		if g.closed {
			seed.remove = true
		}
		if !seed.remove || g.pendingLookups[seed.requested] != nil || g.pendingLookups[seed.canonical] != nil {
			continue
		}
		guard := seed.owner.LockObservation(g)
		released := guard.ReleaseLookup()
		if cleanup := guard.Unlock(); cleanup != nil {
			g.afterUnlock = append(g.afterUnlock, cleanup)
		}
		if released {
			delete(g.lookupSeeds, seed)
			if seed.execution == nil {
				g.dropOwnedPinLocked(seed.pin)
			} else {
				g.completeQueuedLocked(seed.execution)
			}
		}
	}
}
func (g *VisibilityGate) releaseLookupSeed(seed *lookupSeed, request bool) {
	g.mu.Lock()
	defer g.unlockVisibility()
	if _, ok := g.lookupSeeds[seed]; !ok {
		return
	}
	seed.remove = seed.remove || request
}
func (g *VisibilityGate) dropOwnedPinLocked(pin ownedPin) {
	pin.entry.leases--
	g.waiters--
	g.cleanupLocked(pin.id, pin.entry)
}
func (g *VisibilityGate) pinOwnedLocked(id int64) ownedPin {
	entry := g.entries[id]
	if entry == nil {
		g.entrySequence++
		entry = &visibilityEntry{incarnation: g.entrySequence, epoch: 1, flights: map[VisibilityIdentity]*visibilityFlight{}}
		g.entries[id] = entry
	}
	entry.leases++
	g.waiters++
	return ownedPin{id, entry, entry.incarnation, entry.epoch}
}
func (g *VisibilityGate) canPinOwnedLocked(ids []int64, operation bool) error {
	additional, newEntries := len(ids), 0
	if operation {
		additional++
	}
	if g.waiters+additional > g.limits.MaxWaiters {
		return ErrVisibilityBusy
	}
	for _, id := range ids {
		entry := g.entries[id]
		if entry == nil {
			newEntries++
		} else if entry.leases >= g.limits.MaxPerKey {
			return ErrVisibilityBusy
		}
	}
	if len(g.entries)+newEntries > g.limits.MaxActive {
		return ErrVisibilityBusy
	}
	if uint64(newEntries) > math.MaxUint64-g.entrySequence {
		g.closeLocked()
		return ErrVisibilitySuperseded
	}
	return nil
}
func (g *VisibilityGate) enrollLookup(owner ObservationOwner, slug RepositorySlug) (*ownedLookup, error) {
	if owner == nil || owner.Context() == nil {
		return nil, ErrVisibilitySuperseded
	}
	g.mu.Lock()
	guard := owner.LockObservation(g)
	defer g.unlockObservation(guard)
	if err := guard.ClaimLookup(slug); err != nil {
		return nil, err
	}
	if g.closed || g.ctx.Err() != nil || owner.Context().Err() != nil {
		return nil, ErrVisibilitySuperseded
	}
	if !validOwnedSlug(slug) || requestBudget(owner.Context()) == nil {
		return nil, ErrVisibilitySuperseded
	}
	if g.active >= g.limits.MaxActive || len(g.pendingLookups) >= 64 || g.pendingLookups[slug] != nil {
		return nil, ErrVisibilityBusy
	}
	ids, err := guard.KnownIDs(slug)
	if err != nil {
		return nil, err
	}
	ids, err = boundedLookupIDs(ids, g.limits.MaxActive)
	if err != nil {
		return nil, err
	}
	if g.operationSequence == math.MaxUint64 {
		g.closeLocked()
		return nil, ErrVisibilitySuperseded
	}
	if err := g.canPinOwnedLocked(ids, true); err != nil {
		return nil, err
	}
	g.operationSequence++
	op := &ownedLookup{id: g.operationSequence, generation: g.generation, owner: owner, ctx: owner.Context(), slug: slug, ids: ids, failureRevision: g.failureRevision}
	for _, id := range ids {
		op.pins = append(op.pins, g.pinOwnedLocked(id))
	}
	if g.pendingLookups == nil {
		g.pendingLookups = map[RepositorySlug]*ownedLookup{}
	}
	g.pendingLookups[slug] = op
	g.active++
	g.waiters++
	return op, nil
}
func (g *VisibilityGate) finishLookup(op *ownedLookup, repo Repo, resultErr error) (Repo, error) {
	g.mu.Lock()
	guard := op.owner.LockObservation(g)
	defer func() {
		for _, pin := range op.pins {
			g.dropOwnedPinLocked(pin)
		}
		delete(g.pendingLookups, op.slug)
		g.active--
		g.waiters--
		g.unlockObservation(guard)
	}()
	if g.closed || g.ctx.Err() != nil || op.ctx.Err() != nil {
		if err := op.ctx.Err(); err != nil {
			return Repo{}, err
		}
		return Repo{}, ErrVisibilitySuperseded
	}
	if g.pendingLookups[op.slug] != op || op.generation != g.generation || op.id == 0 || op.id > g.operationSequence {
		return Repo{}, ErrVisibilitySuperseded
	}
	if err := guard.ValidateLookup(op.slug); err != nil {
		return Repo{}, err
	}
	if len(op.ids) == 0 && op.failureRevision != g.failureRevision {
		return Repo{}, ErrVisibilitySuperseded
	}
	for _, pin := range op.pins {
		if g.entries[pin.id] != pin.entry || pin.entry.incarnation != pin.incarnation || pin.entry.epoch != pin.epoch {
			return Repo{}, ErrVisibilitySuperseded
		}
	}
	ids, err := guard.KnownIDs(op.slug)
	if err != nil {
		return Repo{}, err
	}
	ids, err = boundedLookupIDs(ids, g.limits.MaxActive)
	if err != nil || !slices.Equal(ids, op.ids) {
		g.closeLocked()
		return Repo{}, ErrVisibilitySuperseded
	}
	concrete := errors.Is(resultErr, ErrCredentialPolicy) || len(ids) > 0 && errors.Is(resultErr, ErrNotFound)
	canonical := RepositorySlug{repo.Owner, repo.Name}
	if resultErr == nil {
		if repo.ID <= 0 || !validOwnedSlug(canonical) || repo.DefaultBranch == "" {
			resultErr = ErrVisibilityChanged
		} else if !repo.Public {
			resultErr = ErrVisibilityChanged
			concrete = true
		} else if validationErr := guard.ValidateResult(op.slug, repo); validationErr != nil {
			resultErr = validationErr
			concrete = errors.Is(validationErr, ErrVisibilityChanged)
		}
	}
	if resultErr != nil {
		g.fenceOwnedPinsLocked(op.pins)
		if concrete && len(ids) > 0 {
			if err := guard.RevokeRepositories(ids); err != nil {
				g.closeLocked()
				resultErr = errors.Join(resultErr, err)
			}
		}
		return Repo{}, resultErr
	}
	canonical = normalizedSlug(canonical)
	// This lookup owns its requested barrier. Any other canonical lookup forbids
	// inserting a new distinct identity beneath that observation's captured set.
	if pending := g.pendingLookups[canonical]; pending != nil && pending != op {
		known, err := guard.KnownIDs(canonical)
		if err != nil {
			return Repo{}, err
		}
		if !slices.Contains(known, repo.ID) {
			return Repo{}, ErrVisibilityBusy
		}
	}
	if len(g.lookupSeeds) >= 64 {
		return Repo{}, ErrVisibilityBusy
	}
	index := -1
	for n, pin := range op.pins {
		if pin.id == repo.ID {
			index = n
			break
		}
	}
	if index < 0 {
		if err := g.canPinOwnedLocked([]int64{repo.ID}, false); err != nil {
			return Repo{}, err
		}
		op.pins = append(op.pins, g.pinOwnedLocked(repo.ID))
		index = len(op.pins) - 1
	}
	seed := &lookupSeed{owner: op.owner, requested: op.slug, canonical: canonical, pin: op.pins[index], identity: VisibilityIdentity{RepoID: repo.ID, Owner: repo.Owner, Name: repo.Name}}
	if err := guard.AcceptLookup(op.slug, repo, func(request bool) { g.releaseLookupSeed(seed, request) }); err != nil {
		return Repo{}, err
	}
	if g.lookupSeeds == nil {
		g.lookupSeeds = map[*lookupSeed]struct{}{}
	}
	g.lookupSeeds[seed] = struct{}{}
	op.pins = append(op.pins[:index], op.pins[index+1:]...)
	return repo, nil
}
func (g *VisibilityGate) fenceOwnedPinsLocked(pins []ownedPin) {
	if g.failureRevision == math.MaxUint64 {
		g.closeLocked()
		return
	}
	for _, pin := range pins {
		if pin.entry.epoch == math.MaxUint64 {
			g.closeLocked()
			return
		}
	}
	g.failureRevision++
	for _, pin := range pins {
		pin.entry.epoch++
	}
}
