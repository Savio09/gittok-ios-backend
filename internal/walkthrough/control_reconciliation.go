package walkthrough

import (
	"math"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

// These derived observations grant no admission or dispatch authority. A zero
// result fails closed, and accessors never expose the private key collections.
type controlAccountingBarriers struct {
	valid   bool
	global  []string
	sources map[stableSourceIdentity][]string
}

func (b controlAccountingBarriers) Blocks(source stableSourceIdentity) bool {
	_, err := sourceIdentityFor(Identity{RepoID: source.RepoID, Commit: source.Commit})
	return !b.valid || err != nil || len(b.global) > 0 || len(b.sources[source]) > 0
}
func (b controlAccountingBarriers) GlobalKeys() []string { return append([]string(nil), b.global...) }
func (b controlAccountingBarriers) SourceKeys(source stableSourceIdentity) []string {
	return append([]string(nil), b.sources[source]...)
}

type controlAccountingClaim struct {
	source stableSourceIdentity
	legacy bool
}

// reconcileControlSnapshot is a pure candidate reduction. Its inventory must
// come from the actual quiescent ledger owner. The eventual constructor must
// recheck ownership and inventory around an atomic commit; this function neither
// commits nor establishes that persistence/lifecycle barrier itself.
func reconcileControlSnapshot(input controlSnapshot, inventory generation.AccountingInventory, now time.Time) (controlSnapshot, controlAccountingBarriers, error) {
	fail := func(err error) (controlSnapshot, controlAccountingBarriers, error) {
		return controlSnapshot{}, controlAccountingBarriers{}, err
	}
	if _, err := encodeControlSnapshot(input); err != nil {
		return fail(err)
	}
	if now.IsZero() || !validControlTime(now) || input.Revision == math.MaxUint64 {
		return fail(errControlSnapshot)
	}
	if _, _, err := inventory.Find("reconciliation-check", "inventory-check"); err != nil {
		return fail(err)
	}
	if inventory.LedgerID() != input.LedgerID || inventory.WindowID() != input.Migration.WindowID || input.Accounting == nil && inventory.Digest() != input.Migration.InventorySHA256 {
		return fail(errControlAccountingUnreconciled)
	}
	rows := inventory.Entries()
	if len(rows) > maxControlRecords {
		return fail(errControlSnapshot)
	}
	checkpoint := &controlAccountingCheckpoint{Version: 1, LedgerID: inventory.LedgerID(), WindowID: inventory.WindowID(), InventorySHA256: inventory.Digest(), OwnerStartRevision: input.Revision + 1, Entries: make([]controlAccountingObservation, 0, len(rows))}
	current := make(map[string]generation.AccountingEntry, len(rows))
	for _, row := range rows {
		if _, duplicate := current[row.Key]; duplicate {
			return fail(errControlAccountingUnreconciled)
		}
		current[row.Key] = row
		checkpoint.Entries = append(checkpoint.Entries, controlAccountingObservation{Key: row.Key, MaximumMicros: row.MaximumMicros, ActualMicros: row.ActualMicros, Settled: row.Settled})
	}
	candidate := cloneControlSnapshot(input)
	// Preserve the historical audit's exact values, including empty slices;
	// the general canonical snapshot clone normalizes those to nil.
	candidate.Migration.UnmappedKeys = slices.Clone(input.Migration.UnmappedKeys)
	candidate.Migration.Sources = slices.Clone(input.Migration.Sources)
	for n := range candidate.Migration.Sources {
		candidate.Migration.Sources[n].Keys = slices.Clone(input.Migration.Sources[n].Keys)
	}
	candidate.Revision++
	candidate.Accounting = checkpoint
	if err := validateControlAccounting(checkpoint, candidate); err != nil {
		return fail(err)
	}
	prior := make(map[string]controlAccountingObservation)
	if input.Accounting != nil {
		sameDigest := input.Accounting.InventorySHA256 == inventory.Digest()
		if sameDigest && len(input.Accounting.Entries) != len(rows) {
			return fail(errControlAccountingUnreconciled)
		}
		for _, old := range input.Accounting.Entries {
			row, exists := current[old.Key]
			if !exists || row.MaximumMicros != old.MaximumMicros || old.Settled && (!row.Settled || row.ActualMicros != old.ActualMicros) || sameDigest && (row.Settled != old.Settled || row.ActualMicros != old.ActualMicros) {
				return fail(errControlAccountingUnreconciled)
			}
			prior[old.Key] = old
		}
	}
	claims, err := controlReconciliationClaims(input)
	if err != nil {
		return fail(err)
	}
	historicalSources := make(map[string]stableSourceIdentity)
	historicalGlobal := make(map[string]bool)
	for _, source := range input.Migration.Sources {
		for _, key := range source.Keys {
			historicalSources[key] = source.Identity
			if claim, ok := claims[key]; ok && claim.source != source.Identity {
				return fail(errControlAccountingUnreconciled)
			}
		}
	}
	for _, key := range input.Migration.UnmappedKeys {
		historicalGlobal[key] = true
	}
	// Historical accounting rows cannot disappear from the same ledger window.
	// A complete prior checkpoint must have observed every historical audit key.
	for _, source := range input.Migration.Sources {
		for _, key := range source.Keys {
			if _, ok := current[key]; !ok {
				return fail(errControlAccountingUnreconciled)
			}
			if input.Accounting != nil {
				if _, ok := prior[key]; !ok {
					return fail(errControlAccountingUnreconciled)
				}
			}
		}
	}
	for key := range historicalGlobal {
		if _, ok := current[key]; !ok {
			return fail(errControlAccountingUnreconciled)
		}
		if input.Accounting != nil {
			if _, ok := prior[key]; !ok {
				return fail(errControlAccountingUnreconciled)
			}
		}
	}
	unresolved := make(map[string]bool)
	for n := range candidate.Executions {
		e := &candidate.Executions[n]
		for k := range e.Calls {
			call := &e.Calls[k]
			key := controlReservationKey(e.ID, call.ID)
			row, exists := current[key]
			if exists && row.MaximumMicros != call.MaximumMicros {
				return fail(errControlAccountingUnreconciled)
			}
			switch call.Disposition {
			case "not_reserved":
				if exists {
					return fail(errControlAccountingUnreconciled)
				}
			case "settled":
				if !exists || !row.Settled || row.ActualMicros != *call.ActualMicros {
					return fail(errControlAccountingUnreconciled)
				}
			case "planned":
				if !exists {
					call.Disposition = "not_reserved"
					continue
				}
				fallthrough
			case "reserved", "dispatching", "unknown":
				if !exists {
					return fail(errControlAccountingUnreconciled)
				}
				call.Disposition = "unknown"
				call.ActualMicros = nil
				unresolved[key] = true
			}
		}
	}
	acknowledged, err := acknowledgedLegacyKeys(input, inventory)
	if err != nil {
		return fail(err)
	}
	barriers := controlAccountingBarriers{valid: true, sources: make(map[stableSourceIdentity][]string)}
	for n := range checkpoint.Entries {
		row := &checkpoint.Entries[n]
		old, observed := prior[row.Key]
		claim, claimed := claims[row.Key]
		source, historical := historicalSources[row.Key]
		row.ReviewRequired = old.ReviewRequired || !row.Settled || unresolved[row.Key]
		if input.Accounting == nil {
			row.ReviewRequired = row.ReviewRequired || historical || historicalGlobal[row.Key]
		} else if !observed && (!claimed || claim.legacy) {
			row.ReviewRequired = true
		}
		if !row.ReviewRequired {
			continue
		}
		// Persist global scope as well as the hold: attribution may reappear
		// later, but that cannot clear uncertainty for unrelated sources.
		row.GlobalReviewRequired = old.GlobalReviewRequired || historicalGlobal[row.Key] || !historical && !claimed
		if acknowledged[row.Key] {
			continue
		} // Keep both review flags and the full reserved charge.

		if row.GlobalReviewRequired {
			barriers.global = append(barriers.global, row.Key)
		} else if historical {
			barriers.sources[source] = append(barriers.sources[source], row.Key)
		} else if claimed {
			barriers.sources[claim.source] = append(barriers.sources[claim.source], row.Key)
		}
	}
	reduceControlStartupLifecycle(&candidate, now)
	if _, err := encodeControlSnapshot(candidate); err != nil {
		return fail(err)
	}
	sort.Slice(checkpoint.Entries, func(i, j int) bool { return checkpoint.Entries[i].Key < checkpoint.Entries[j].Key })
	sort.Strings(barriers.global)
	for source := range barriers.sources {
		sort.Strings(barriers.sources[source])
	}
	return candidate, barriers, nil
}

func controlReservationKey(recordID, callID string) string {
	return sha256Digest([]byte(recordID + "\x00" + callID))
}

// Validation and prepaid byte limits bound the dictionaries. Check collisions
// even for currently absent keys: recognized legacy ordinals are attribution,
// never durable v3 plans or authorization for newly observed spending.
func controlReconciliationClaims(s controlSnapshot) (map[string]controlAccountingClaim, error) {
	claims := make(map[string]controlAccountingClaim)
	add := func(id, callID string, claim controlAccountingClaim) error {
		key := controlReservationKey(id, callID)
		if _, exists := claims[key]; exists {
			return errControlAccountingUnreconciled
		}
		claims[key] = claim
		return nil
	}
	for _, e := range s.Executions {
		source, _ := sourceIdentityFor(e.Identity)
		for _, call := range e.Calls {
			if err := add(e.ID, call.ID, controlAccountingClaim{source: source}); err != nil {
				return nil, err
			}
		}
	}
	for _, i := range s.Intents {
		if i.LegacyVersion == 0 {
			continue
		}
		source, _ := sourceIdentityFor(*i.Identity)
		for ordinal := 1; ordinal <= 16; ordinal++ {
			if err := add(i.ID, "responses-v1-"+strconv.Itoa(ordinal), controlAccountingClaim{source: source, legacy: true}); err != nil {
				return nil, err
			}
		}
	}
	return claims, nil
}

func laterControlTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func reduceControlStartupLifecycle(s *controlSnapshot, now time.Time) {
	// An attached receipt can have been admitted after the execution's last
	// update. Even cancelled links constrain that execution's terminal history.
	admitted := make(map[string]time.Time)
	for _, i := range s.Intents {
		if i.ExecutionID != "" {
			admitted[i.ExecutionID] = laterControlTime(admitted[i.ExecutionID], i.Admitted)
		}
	}
	interrupted := make(map[string]controlExecution)
	for n := range s.Executions {
		e := &s.Executions[n]
		if !activeExecutionState(e.State) {
			continue
		}
		e.State = executionInterrupted
		e.Eligible = false
		e.Reusable = false
		e.Publication = nil
		e.Reason = "interrupted"
		for _, call := range e.Calls {
			if call.Disposition == "unknown" {
				e.Reason = "provider_outcome_unknown"
			}
		}
		e.Terminal = laterControlTime(laterControlTime(now, e.Updated), admitted[e.ID])
		e.Updated = e.Terminal
		interrupted[e.ID] = *e
	}
	for n := range s.Intents {
		i := &s.Intents[n]
		if i.Interest == "cancelled" {
			continue
		}
		if e, ok := interrupted[i.ExecutionID]; ok {
			i.State = string(executionInterrupted)
			i.Reason = e.Reason
			i.Terminal = laterControlTime(e.Terminal, i.Updated)
			i.Updated = i.Terminal
		} else if i.State == "probe" {
			i.State = string(executionInterrupted)
			i.Reason = "interrupted"
			i.Terminal = laterControlTime(now, i.Updated)
			i.Updated = i.Terminal
		}
	}
}
