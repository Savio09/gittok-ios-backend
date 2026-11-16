package walkthrough

import (
	"context"
	"errors"
	"unicode/utf8"

	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

var (
	errSuccessorExists       = errors.New("walkthrough: successor already exists")
	errSuccessorUnavailable  = errors.New("walkthrough: predecessor not conclusive")
	errTargetIdentityChanged = errors.New("walkthrough: asserted target changed")
)

func (o *offlineAdmissionOwner) beginSuccessor(ctx context.Context, key, owner, name string, request intentRequest) (beginIntentResult, error) {
	if !o.registeredLifecycle() {
		return beginIntentResult{}, errProbeOwner
	}
	if ctx == nil || request.Version != 2 {
		return beginIntentResult{}, errIntentRequest
	}
	if err := ctx.Err(); err != nil {
		return beginIntentResult{}, err
	}
	principal, ok := auth.FromContext(ctx)
	if !ok || !utf8.ValidString(principal.ID) {
		return beginIntentResult{}, errIntentRequest
	}
	digest, err := intentKeyDigest(key)
	if err != nil {
		return beginIntentResult{}, err
	}
	hash, err := request.fingerprint(owner, name)
	if err != nil {
		return beginIntentResult{}, err
	}
	r, s := o.runtime, o.runtime.owner.store
	s.mu.Lock()
	if err = r.checkLocked(); err != nil {
		s.unlockControl()
		return beginIntentResult{}, err
	}
	if result, found, err := r.replayIntentLocked(principal.ID, digest, request, hash); found {
		s.unlockControl()
		return result, err
	}
	parent := r.intentLocked(request.PredecessorReceiptID)
	found := parent != nil && parent.Principal == principal.ID
	s.unlockControl()
	if !found {
		return beginIntentResult{}, ErrJobUnavailable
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
	if err = r.checkLocked(); err != nil {
		return beginIntentResult{}, err
	}
	if err = ctx.Err(); err != nil {
		return beginIntentResult{}, err
	}
	if result, found, err := r.replayIntentLocked(principal.ID, digest, request, hash); found {
		return result, err
	}
	if inventoryErr != nil || !controlCheckpointMatchesInventory(s.snapshot.Accounting, inventory) {
		s.poisonLocked()
		return beginIntentResult{}, errControlAccountingUnreconciled
	}
	parent = r.intentLocked(request.PredecessorReceiptID)
	if parent == nil || parent.Principal != principal.ID {
		return beginIntentResult{}, ErrJobUnavailable
	}
	if admissionTarget(parent.RequestedOwner, parent.RequestedName) != admissionTarget(owner, name) {
		return beginIntentResult{}, errIntentConflict
	}
	if err = r.successorAuthorityLocked(*parent, request.ExpectedGitHubID, inventory, ""); err != nil {
		return beginIntentResult{}, err
	}
	return r.insertIntentLocked(ctx, principal.ID, digest, owner, name, request, hash)
}
func (r *intentRuntime) successorAuthorityLocked(parent controlIntent, targetID int64, inventory generation.AccountingInventory, childID string) error {
	reason := r.successorEligibilityLocked(parent, inventory, childID)
	if reason == "successor_exists" {
		return errSuccessorExists
	}
	if reason != "eligible" {
		return errSuccessorUnavailable
	}
	// Only the owned advice visibility gate may first retire a ready predecessor;
	// a remembered offer or a supplied different target cannot authorize that step.
	if parent.State == "ready" {
		return errSuccessorUnavailable
	}
	return r.successorCooldownLocked(parent, targetID)
}
func (r *intentRuntime) validateSuccessorAdmissionLocked(child *controlIntent, inventory generation.AccountingInventory, targetID int64) error {
	if child == nil {
		return errProbeOwner
	}
	if child.RequestHashVersion == 1 {
		return nil
	}
	if child.ExpectedGitHubID != targetID {
		return errTargetIdentityChanged
	}
	parent := r.intentLocked(child.PredecessorReceiptID)
	if child.RequestHashVersion != 2 || parent == nil || parent.Principal != child.Principal || admissionTarget(parent.RequestedOwner, parent.RequestedName) != admissionTarget(child.RequestedOwner, child.RequestedName) {
		return errProbeOwner
	}
	return r.successorAuthorityLocked(*parent, targetID, inventory, child.ID)
}
