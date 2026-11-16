package walkthrough

import (
	"context"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// Advice contains observations only. No field is a reservation or successor
// capability, and receipt expiry never replaces the committed outcome.
type successorAdvice struct {
	Version          int                  `json:"version"`
	Owner            string               `json:"owner"`
	Name             string               `json:"name"`
	ExpectedGitHubID int64                `json:"expected_github_id"`
	Decision         string               `json:"decision"`
	Reason           string               `json:"reason"`
	Predecessor      successorPredecessor `json:"predecessor"`
}
type successorPredecessor struct {
	ID            string                `json:"id"`
	DurableState  string                `json:"durable_state"`
	DurableReason string                `json:"durable_reason"`
	GitHubID      int64                 `json:"github_id,omitempty"`
	RetryUntil    string                `json:"retry_until,omitempty"`
	Availability  successorAvailability `json:"availability"`
}
type successorAvailability struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
}

func projectSuccessorAdvice(i controlIntent, target int64, now time.Time, reason string) successorAdvice {
	job := receiptProjection(i, now)
	// No artifact bytes or source-serving permit are acquired by this projection.
	if job.State == "ready" {
		job.State, job.ReasonCode = "unverified", "artifact_not_checked"
	}
	state := i.State
	switch state {
	case "probe":
		state = "queued"
	case "publishing":
		state = "reviewing"
	}
	a := successorAdvice{
		Version: 1, Owner: i.RequestedOwner, Name: i.RequestedName,
		ExpectedGitHubID: target, Decision: "refused", Reason: reason,
		Predecessor: successorPredecessor{
			ID: i.ID, DurableState: state, DurableReason: i.Reason,
			GitHubID: job.GitHubID, RetryUntil: job.RetryUntil,
			Availability: successorAvailability{State: job.State, Reason: job.ReasonCode},
		},
	}
	if reason == "eligible" {
		a.Decision = "eligible"
	}
	return a
}

func (o *offlineAdmissionOwner) readSuccessorAdvice(ctx context.Context, id string, target int64) (successorAdvice, error) {
	a, identity, err := o.observeSuccessorDisposition(ctx, id, target)
	if err != nil || identity == nil {
		return a, err
	}
	// Different-ID ready membership must be retired by the existing visibility
	// owner. The ordinary gate is called outside accounting/control locks.
	if admissionTarget(identity.Owner, identity.Name) != admissionTarget(a.Owner, a.Name) {
		a.Decision, a.Reason = "refused", "source_unverified"
		return a, nil
	}
	permit, pollErr := o.adapter.gate.Acquire(ctx, githubclient.VisibilityIdentity{RepoID: identity.RepoID, Owner: identity.Owner, Name: identity.Name})
	if permit != nil {
		permit.Close()
	}
	current, _, err := o.observeSuccessorDisposition(ctx, id, target)
	if err != nil {
		return successorAdvice{}, err
	}
	if current.Reason == "eligible" && (current.Predecessor.DurableState != "unavailable" || current.Predecessor.DurableReason != "source_unavailable" || current.Predecessor.GitHubID != identity.RepoID) {
		current.Decision, current.Reason = "refused", "source_unverified"
		if pollErr == nil {
			current.Reason = "target_unverified"
		}
	}
	return current, nil
}

func (o *offlineAdmissionOwner) observeSuccessorDisposition(ctx context.Context, id string, target int64) (successorAdvice, *Identity, error) {
	if !o.registeredLifecycle() {
		return successorAdvice{}, nil, errProbeOwner
	}
	if ctx == nil || target <= 0 {
		return successorAdvice{}, nil, errIntentRequest
	}
	principal, ok := auth.FromContext(ctx)
	if !ok || principal.ID == "" || !validArtifactID(id) {
		return successorAdvice{}, nil, ErrJobUnavailable
	}
	// Deny foreign identities before acquiring the accounting/dependency owner.
	s := o.runtime.owner.store
	s.mu.Lock()
	i := o.runtime.intentLocked(id)
	found := i != nil && i.Principal == principal.ID
	err := o.runtime.checkLocked()
	s.unlockControl()
	if err != nil {
		return successorAdvice{}, nil, err
	}
	if !found {
		return successorAdvice{}, nil, ErrJobUnavailable
	}
	if err := ctx.Err(); err != nil {
		return successorAdvice{}, nil, err
	}
	o.accountingMu.Lock()
	inventory, inventoryErr := o.ledger.Inventory()
	s.mu.Lock()
	defer func() {
		cleanup := s.unlockControlDeferred()
		o.accountingMu.Unlock()
		if cleanup != nil {
			cleanup()
		}
	}()
	if err := o.runtime.checkLocked(); err != nil {
		return successorAdvice{}, nil, err
	}
	if err := ctx.Err(); err != nil {
		return successorAdvice{}, nil, err
	}
	if inventoryErr != nil || !controlCheckpointMatchesInventory(s.snapshot.Accounting, inventory) {
		s.poisonLocked()
		return successorAdvice{}, nil, errControlAccountingUnreconciled
	}
	i = o.runtime.intentLocked(id)
	if i == nil || i.Principal != principal.ID {
		return successorAdvice{}, nil, ErrJobUnavailable
	}
	reason := successorDisposition(s.snapshot, *i, inventory, s.accountingBarriers)
	if reason == "eligible" && o.runtime.successorRetiringLocked(*i) {
		reason = "prior_draining"
	}
	if reason == "eligible" {
		reason = o.runtime.successorPolicyLocked(*i, target)
	}
	var ready *Identity
	if reason == "eligible" && i.State == "ready" {
		if i.Identity == nil {
			reason = "source_unverified"
		} else if i.Identity.RepoID == target {
			reason = "use_existing"
		} else {
			copy := *i.Identity
			ready = &copy
		}
	}
	return projectSuccessorAdvice(*i, target, o.runtime.now(), reason), ready, nil
}
