package walkthrough

import (
	"fmt"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

// Called only with the current inventory under the exclusive accounting turn.
// It consumes durable dispositions; it never reconciles/clears uncertainty.
func successorDisposition(snapshot controlSnapshot, i controlIntent, inventory generation.AccountingInventory, barriers controlAccountingBarriers) string {
	if i.LegacyVersion != 0 || i.KeyDigest == "" || (i.RequestHashVersion != 1 && i.RequestHashVersion != 2) {
		return "unsupported_predecessor"
	}
	if activeExecutionState(executionState(i.State)) || i.State == "probe" {
		return "prior_active"
	}
	if snapshot.Accounting == nil || !barriers.valid || len(barriers.global) > 0 {
		return "accounting_unresolved"
	}
	acknowledged, err := acknowledgedLegacyKeys(snapshot, inventory)
	if err != nil {
		return "accounting_unresolved"
	}
	unresolved := make(map[string]bool)
	for _, row := range snapshot.Accounting.Entries {
		if row.GlobalReviewRequired && !acknowledged[row.Key] {
			return "accounting_unresolved"
		}
		if row.ReviewRequired {
			unresolved[row.Key] = true
		}
	}
	if i.Identity != nil {
		source, err := sourceIdentityFor(*i.Identity)
		if err != nil || barriers.Blocks(source) {
			return "accounting_unresolved"
		}
	}
	if i.ExecutionID == "" {
		// New probe IDs are checked against every supported historical reservation
		// ordinal at insertion; no-paid probes cannot acquire ledger attribution.
		for n := 1; n <= 16; n++ {
			_, exists, err := inventory.Find(i.ID, fmt.Sprintf("responses-v1-%d", n))
			if err != nil || exists {
				return "accounting_unresolved"
			}
		}
		return "eligible"
	}
	e := executionIn(&snapshot, i.ExecutionID)
	if e == nil {
		return "accounting_unresolved"
	}
	if activeExecutionState(e.State) {
		return "prior_active"
	}
	source, err := sourceIdentityFor(e.Identity)
	if err != nil || barriers.Blocks(source) {
		return "accounting_unresolved"
	}
	for _, call := range e.Calls {
		row, exists, err := inventory.Find(e.ID, call.ID)
		if err != nil || unresolved[controlReservationKey(e.ID, call.ID)] {
			return "accounting_unresolved"
		}
		switch call.Disposition {
		case "not_reserved":
			if exists {
				return "accounting_unresolved"
			}
		case "settled":
			if !exists || !row.Settled || row.MaximumMicros != call.MaximumMicros || call.ActualMicros == nil || row.ActualMicros != *call.ActualMicros {
				return "accounting_unresolved"
			}
		default:
			return "accounting_unresolved"
		}
	}
	return "eligible"
}

// This matches exact generation owners, including preparations not yet linked
// to an execution. Observation-only HTTP readers/writers are not this witness.
func (r *intentRuntime) successorRetiringLocked(i controlIntent) bool {
	related := func(id string) bool {
		if id == i.ID {
			return true
		}
		other := r.intentLocked(id)
		return i.ExecutionID != "" && other != nil && other.ExecutionID == i.ExecutionID
	}
	for id := range r.sessions {
		if related(id) {
			return true
		}
	}
	for run := range r.associations {
		if related(run.session.id) {
			return true
		}
	}
	matching := func(q *queuedExecution) bool {
		return related(q.creator.id) || i.ExecutionID != "" && q.id == i.ExecutionID
	}
	for _, q := range r.queues {
		if matching(q) {
			return true
		}
	}
	for q := range r.preparationCleanup {
		if matching(q) {
			return true
		}
	}
	for q := range r.queueCleanup {
		if matching(q) {
			return true
		}
	}
	return false
}

// Shared by advice, insertion and admission; allowedChild is empty until the
// exact child has been durably claimed. No new ledger or cleanup logic lives here.
func (r *intentRuntime) successorEligibilityLocked(i controlIntent, inventory generation.AccountingInventory, allowedChild string) string {
	reason := successorDisposition(r.owner.store.snapshot, i, inventory, r.owner.store.accountingBarriers)
	if reason == "eligible" && r.successorRetiringLocked(i) {
		reason = "prior_draining"
	}
	if reason == "eligible" {
		for _, child := range r.owner.store.snapshot.Intents {
			if child.PredecessorReceiptID == i.ID && child.ID != allowedChild {
				return "successor_exists"
			}
		}
	}
	return reason
}
