package walkthrough

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

type publicProbeClient interface {
	Mode() string
	GetRepo(context.Context, string, string) (githubclient.Repo, error)
	ResolveRef(context.Context, string, string, string) (string, error)
}

// Only this constructor creates the gate and its private owners from one client.
// The adapter is deliberately absent from Service/HTTP activation.
type probeAcquisitionAdapter struct {
	runtime *intentRuntime
	client  publicProbeClient
	gate    *githubclient.VisibilityGate
	limits  analysis.Limits
}
type probeAcquisitionSeed struct {
	budget             *githubclient.RequestBudget
	apiAttempts        int // Post-ref snapshot; the shared budget remains authoritative.
	owner              *probeObservationOwner
	repo               githubclient.Repo
	commit             string
	metadataObservedAt time.Time
}
type probeObservationOwner struct {
	budget             *githubclient.RequestBudget
	adapter            *probeAcquisitionAdapter
	run                *probeRun
	ctx                context.Context
	requested          githubclient.RepositorySlug
	claimed            bool
	metadataObservedAt time.Time // Set once at metadata acceptance, never at ref completion.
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

func newProbeAcquisitionAdapter(r *intentRuntime, client publicProbeClient, limits analysis.Limits, visibility githubclient.VisibilityLimits) (*probeAcquisitionAdapter, error) {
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
	a := &probeAcquisitionAdapter{runtime: r, client: client, limits: limits}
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
// Metadata, ref response cleanup and observation Finish precede this defer.
func (a *probeAcquisitionAdapter) startAcquisition(h probeHandle) (*probeRun, error) {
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
	return a.runtime.beginProbe(h)
}
func (a *probeAcquisitionAdapter) acquire(h probeHandle) (*probeAcquisitionSeed, error) {
	run, err := a.startAcquisition(h)
	if err != nil {
		return nil, err
	}
	defer run.returned()
	seed, err := a.acquireSeed(run)
	if err != nil {
		err = errors.Join(err, a.finishAcquisitionError(h, err))
	}
	return seed, err
}
func (a *probeAcquisitionAdapter) acquireSeed(run *probeRun) (*probeAcquisitionSeed, error) {
	owner, err := a.ownerFor(run)
	if err != nil {
		return nil, err
	}
	repo, err := a.gate.LookupOwned(owner, owner.requested)
	if err != nil {
		return nil, err
	}
	repo = copyArtifactRepo(repo)
	commit, err := a.resolve(owner, repo)
	if err != nil {
		return nil, err
	}
	seed := &probeAcquisitionSeed{budget: owner.budget, apiAttempts: owner.budget.AttemptsUsed(), owner: owner, repo: repo, commit: commit, metadataObservedAt: owner.metadataObservedAt}
	s := a.runtime.owner.store
	s.mu.Lock()
	defer s.unlockControl()
	if err := (&probeObservationGuard{owner, a.gate}).validate(); err != nil {
		return nil, err
	}
	if run.seed != nil {
		return nil, errProbeOwner
	}
	run.seed = seed
	run.resolvedCommit = commit
	return seed, nil
}
func (a *probeAcquisitionAdapter) finishAcquisitionError(h probeHandle, err error) error {
	end := probeSourceUnavailable
	if errors.Is(err, githubclient.ErrCallBudget) {
		end = probeBudgetExhausted
	} else if errors.Is(err, errTargetIdentityChanged) {
		end = probeTargetIdentityChanged
	} else if errors.Is(err, githubclient.ErrCredentialPolicy) {
		end = probeIdentityWithheld
	}
	_, finishErr := a.runtime.endProbe(h, end)
	return finishErr
}
func (a *probeAcquisitionAdapter) ownerFor(run *probeRun) (*probeObservationOwner, error) {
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
	budget := githubclient.NewRequestBudget(a.limits.MaxAPICalls, a.limits.MaxResponseBytes)
	owner := &probeObservationOwner{budget: budget, adapter: a, run: run, ctx: budget.Context(run.ctx), requested: githubclient.RepositorySlug{Owner: i.RequestedOwner, Name: i.RequestedName}}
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
	// Only explicitly verified requested aliases carry durable membership.
	// Cancelled interest can still carry active/ready source-serving authority.
	for _, i := range r.owner.store.snapshot.Intents {
		if i.AdmissionAudit != nil && i.AdmissionAudit.VerifiedRequestedAlias && i.Identity != nil && (activeExecutionState(executionState(i.State)) || i.State == "ready") && normalizedObservationSlug(i.RequestedOwner, i.RequestedName) == slug {
			found = append(found, githubclient.VisibilityIdentity{RepoID: i.Identity.RepoID, Owner: i.Identity.Owner, Name: i.Identity.Name})
		}
	}
	// Retained worker associations survive durable revocation until actual
	// return and gate barrier cleanup. Historical tombstones alone do not.
	for _, q := range r.queues {
		if q.worker != nil && !q.cleaned {
			if normalizedObservationSlug(q.identity.Owner, q.identity.Name) == slug || q.seed.owner.requested == slug {
				found = append(found, githubclient.VisibilityIdentity{RepoID: q.identity.RepoID, Owner: q.identity.Owner, Name: q.identity.Name})
			}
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
	if !preview.ValidIdentity(repo.Owner, repo.Name) {
		return errProbeOwner
	}
	if err := h.ValidateLookup(slug); err != nil {
		return err
	}

	var assertion error
	if i := h.owner.adapter.runtime.intentLocked(h.owner.run.session.id); i == nil {
		return errProbeOwner
	} else if i.RequestHashVersion == 2 && i.ExpectedGitHubID != repo.ID {
		assertion = errTargetIdentityChanged
	}
	for _, id := range h.matching(slug) {
		if id.RepoID != repo.ID || normalizedObservationSlug(id.Owner, id.Name) != normalizedObservationSlug(repo.Owner, repo.Name) {
			return errors.Join(githubclient.ErrVisibilityChanged, assertion)
		}
	}
	return assertion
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
	observedAt := r.now().UTC()
	if observedAt.IsZero() || !validControlTime(observedAt) {
		return errIntentRequest
	}
	h.owner.metadataObservedAt = observedAt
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

func (h *probeObservationGuard) ValidateSource(identity githubclient.VisibilityIdentity) error {
	if identity.RepoID <= 0 || !preview.ValidIdentity(identity.Owner, identity.Name) {
		return errProbeOwner
	}
	if err := h.validate(); err != nil {
		return err
	}
	a := h.owner.adapter.runtime.associations[h.owner.run]
	if a == nil || a.owner != h.owner || a.repo.ID != identity.RepoID || normalizedObservationSlug(a.repo.Owner, a.repo.Name) != normalizedObservationSlug(identity.Owner, identity.Name) {
		return errProbeOwner
	}
	return nil
}

// The defer is installed before dispatch, but runs only after ResolveRef has
// returned (including body cleanup). It never supplies another context/budget.
func (a *probeAcquisitionAdapter) resolve(owner *probeObservationOwner, repo githubclient.Repo) (commit string, err error) {
	if a == nil || owner == nil || owner.adapter != a {
		return "", errProbeOwner
	}
	source, err := a.gate.BeginSourceRequest(owner, githubclient.VisibilityIdentity{RepoID: repo.ID, Owner: repo.Owner, Name: repo.Name})
	if err != nil {
		return "", err
	}
	defer func() {
		err = source.Finish(err)
		if err != nil {
			commit = ""
		}
	}()
	commit, err = a.client.ResolveRef(owner.ctx, repo.Owner, repo.Name, repo.DefaultBranch)
	if err == nil && !githubclient.ValidCommitID(commit) {
		err = ErrSourceUnavailable
	}
	return commit, err
}
