package walkthrough

import (
	"context"
	"errors"
	"strings"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type publicMetadataClient interface {
	Mode() string
	GetRepo(context.Context, string, string) (githubclient.Repo, error)
}

// Only this constructor creates the gate and its private owners from one client.
// The adapter is deliberately absent from Service/HTTP activation.
type probeMetadataAdapter struct {
	runtime *intentRuntime
	client  publicMetadataClient
	gate    *githubclient.VisibilityGate
	limits  analysis.Limits
}
type probeMetadataSeed struct {
	owner *probeObservationOwner
	repo  githubclient.Repo
}
type probeObservationOwner struct {
	adapter   *probeMetadataAdapter
	run       *probeRun
	ctx       context.Context
	requested githubclient.RepositorySlug
	claimed   bool
}
type probeAssociation struct {
	owner   *probeObservationOwner
	repo    githubclient.Repo
	release func(bool)
}
type probeObservationGuard struct {
	owner *probeObservationOwner
	gate  *githubclient.VisibilityGate
}

func newProbeMetadataAdapter(r *intentRuntime, client publicMetadataClient, limits analysis.Limits, visibility githubclient.VisibilityLimits) (*probeMetadataAdapter, error) {
	if r == nil || r.owner.store == nil || client == nil || (client.Mode() != "anonymous" && client.Mode() != "public-token") || limits.Validate() != nil {
		return nil, errIntentRequest
	}
	s := r.owner.store
	s.mu.Lock()
	defer s.unlockControl()
	if err := r.checkLocked(); err != nil {
		return nil, err
	}
	if r.observationAdapter != nil {
		return nil, errProbeOwner
	}
	a := &probeMetadataAdapter{runtime: r, client: client, limits: limits}
	gate, err := githubclient.NewOwnedVisibilityGate(r.ctx, client, visibility, func(ids []int64) (func(), error) {
		s.mu.Lock()
		err := r.revokeRepositoriesLocked(ids)
		return s.unlockControlDeferred(), err
	})
	if err != nil {
		return nil, err
	}
	a.gate = gate
	r.observationAdapter = a
	return a, nil
}

// Own the physical return even when enrollment, persistence or cleanup fails.
// Future ref acquisition must remain inside this same synchronous defer.
func (a *probeMetadataAdapter) lookup(h probeHandle) (*probeMetadataSeed, error) {
	if a == nil || a.runtime == nil || a.runtime.owner.store == nil {
		return nil, errProbeOwner
	}
	s := a.runtime.owner.store
	s.mu.Lock()
	registered := s.runtime == a.runtime && a.runtime.observationAdapter == a
	s.unlockControl()
	if !registered {
		return nil, errProbeOwner
	}
	run, err := a.runtime.beginProbe(h)
	if err != nil {
		return nil, err
	}
	defer run.returned()
	owner, err := a.ownerFor(run)
	if err == nil {
		var repo githubclient.Repo
		repo, err = a.gate.LookupOwned(owner, owner.requested)
		if err == nil {
			return &probeMetadataSeed{owner, copyArtifactRepo(repo)}, nil
		}
	}
	end := probeSourceUnavailable
	if errors.Is(err, githubclient.ErrCallBudget) {
		end = probeBudgetExhausted
	} else if errors.Is(err, githubclient.ErrCredentialPolicy) {
		end = probeIdentityWithheld
	}
	_, finishErr := a.runtime.endProbe(h, end)
	return nil, errors.Join(err, finishErr)
}
func (a *probeMetadataAdapter) ownerFor(run *probeRun) (*probeObservationOwner, error) {
	r := a.runtime
	s := r.owner.store
	s.mu.Lock()
	defer s.unlockControl()
	if run == nil || run.runtime != r || run.session == nil || run.session.run != run || r.sessions[run.session.id] != run.session || run.session.physical != probeInFlight || run.observation != nil || r.observationAdapter != a {
		return nil, errProbeOwner
	}
	if err := r.checkLocked(); err != nil {
		return nil, err
	}
	i := r.intentLocked(run.session.id)
	if i == nil || !run.session.eligible || i.State != "probe" || i.Interest != "attached" {
		return nil, errProbeOwner
	}
	owner := &probeObservationOwner{adapter: a, run: run, ctx: githubclient.NewRequestBudget(a.limits.MaxAPICalls, a.limits.MaxResponseBytes).Context(run.ctx), requested: githubclient.RepositorySlug{Owner: i.RequestedOwner, Name: i.RequestedName}}
	run.observation = owner
	return owner, nil
}
func (o *probeObservationOwner) Context() context.Context { return o.ctx }
func (o *probeObservationOwner) LockObservation(g *githubclient.VisibilityGate) githubclient.ObservationGuard {
	o.adapter.runtime.owner.store.mu.Lock()
	return &probeObservationGuard{o, g}
}
func (h *probeObservationGuard) Unlock() func() {
	return h.owner.adapter.runtime.owner.store.unlockControlDeferred()
}
func (h *probeObservationGuard) validate() error {
	o := h.owner
	r := o.adapter.runtime
	run := o.run
	if r.observationAdapter != o.adapter || h.gate != o.adapter.gate || run == nil || run.runtime != r || run.observation != o || run.session == nil || r.sessions[run.session.id] != run.session || run.session.run != run || run.session.physical != probeInFlight {
		return errProbeOwner
	}
	if err := r.checkLocked(); err != nil {
		return err
	}
	if !run.session.eligible {
		return errProbeOwner
	}
	if _, err := r.contextEnd(run.session); err != nil {
		return err
	}
	i := r.intentLocked(run.session.id)
	if i == nil || i.State != "probe" || i.Interest != "attached" {
		r.owner.store.poisonLocked()
		return errControlStoreUnavailable
	}
	return nil
}
func normalizedObservationSlug(owner, name string) githubclient.RepositorySlug {
	return githubclient.RepositorySlug{Owner: strings.ToLower(owner), Name: strings.ToLower(name)}
}
func (h *probeObservationGuard) ValidateLookup(slug githubclient.RepositorySlug) error {
	if err := h.validate(); err != nil {
		return err
	}
	i := h.owner.adapter.runtime.intentLocked(h.owner.run.session.id)
	if slug != h.owner.requested || slug != normalizedObservationSlug(i.RequestedOwner, i.RequestedName) {
		return errProbeOwner
	}
	return nil
}
func (h *probeObservationGuard) ClaimLookup(slug githubclient.RepositorySlug) error {
	if err := h.ValidateLookup(slug); err != nil {
		return err
	}
	if h.owner.claimed {
		return errProbeOwner
	}
	h.owner.claimed = true
	return nil
}

// Only current serving state contributes durable membership. Tombstones retain
// history without permanently preventing a new public identity for a reused slug.
func (h *probeObservationGuard) matching(slug githubclient.RepositorySlug) []githubclient.VisibilityIdentity {
	r := h.owner.adapter.runtime
	var found []githubclient.VisibilityIdentity
	add := func(id Identity) {
		if normalizedObservationSlug(id.Owner, id.Name) == slug {
			found = append(found, githubclient.VisibilityIdentity{RepoID: id.RepoID, Owner: id.Owner, Name: id.Name})
		}
	}
	for _, e := range r.owner.store.snapshot.Executions {
		if activeExecutionState(e.State) || e.State == executionReady {
			add(e.Identity)
		}
	}
	for _, i := range r.owner.store.snapshot.Intents {
		if i.Identity != nil && (activeExecutionState(executionState(i.State)) || i.State == "ready") {
			add(*i.Identity)
		}
	}
	for _, a := range r.associations {
		if a.owner.requested == slug || normalizedObservationSlug(a.repo.Owner, a.repo.Name) == slug {
			found = append(found, githubclient.VisibilityIdentity{RepoID: a.repo.ID, Owner: a.repo.Owner, Name: a.repo.Name})
		}
	}
	return found
}
func (h *probeObservationGuard) KnownIDs(slug githubclient.RepositorySlug) ([]int64, error) {
	if err := h.validate(); err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	var ids []int64
	for _, id := range h.matching(slug) {
		if !seen[id.RepoID] {
			seen[id.RepoID] = true
			ids = append(ids, id.RepoID)
		}
	}
	if len(ids) > maxControlRevocationRepositories {
		return nil, githubclient.ErrVisibilityBusy
	}
	return ids, nil
}
func (h *probeObservationGuard) ValidateResult(slug githubclient.RepositorySlug, repo githubclient.Repo) error {
	if err := h.ValidateLookup(slug); err != nil {
		return err
	}
	for _, id := range h.matching(slug) {
		if id.RepoID != repo.ID || normalizedObservationSlug(id.Owner, id.Name) != normalizedObservationSlug(repo.Owner, repo.Name) {
			return githubclient.ErrVisibilityChanged
		}
	}
	return nil
}
func (h *probeObservationGuard) AcceptLookup(slug githubclient.RepositorySlug, repo githubclient.Repo, release func(bool)) error {
	if err := h.ValidateResult(slug, repo); err != nil {
		return err
	}
	r := h.owner.adapter.runtime
	if release == nil || len(r.associations) >= 64 || r.associations[h.owner.run] != nil {
		return githubclient.ErrVisibilityBusy
	}
	if r.associations == nil {
		r.associations = map[*probeRun]*probeAssociation{}
	}
	r.associations[h.owner.run] = &probeAssociation{h.owner, copyArtifactRepo(repo), release}
	return nil
}

// Invoked only by the trusted gate after its two barriers and removal request.
// Session membership/health/eligibility are deliberately irrelevant to cleanup.
func (h *probeObservationGuard) ReleaseLookup() bool {
	o := h.owner
	r := o.adapter.runtime
	if h.gate != o.adapter.gate || r.observationAdapter != o.adapter || o.run == nil || o.run.observation != o {
		return false
	}
	a := r.associations[o.run]
	if a == nil {
		return true
	}
	if a.owner != o || o.run.session.run != o.run || o.run.session.physical != probeReturned {
		return false
	}
	delete(r.associations, o.run)
	return true
}
func (h *probeObservationGuard) RevokeRepositories(ids []int64) error {
	if err := h.validate(); err != nil {
		return err
	}
	return h.owner.adapter.runtime.revokeRepositoriesLocked(ids)
}
func (r *intentRuntime) queueAssociationReleaseLocked(run *probeRun, request bool) {
	if a := r.associations[run]; a != nil {
		r.owner.store.afterUnlock = append(r.owner.store.afterUnlock, func() { a.release(request) })
	}
}
