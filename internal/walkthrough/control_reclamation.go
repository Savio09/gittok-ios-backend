package walkthrough

import (
	"math"
	"slices"
	"time"
)

const artifactOrphanMinimumAge = 24 * time.Hour

// Expiry removes serving references, never receipts, financial history, or retry
// identities. This pure candidate must be durably acknowledged before deletion.
func expireControlArtifacts(input controlSnapshot, now time.Time) (controlSnapshot, map[string]bool, error) {
	if now.IsZero() || !validControlTime(now) {
		return controlSnapshot{}, nil, errControlSnapshot
	}
	if _, err := encodeControlSnapshot(input); err != nil {
		return controlSnapshot{}, nil, err
	}
	candidate := cloneControlSnapshot(input)
	// Preserve historical slice representation just as revocation does.
	if len(input.Intents) == 0 {
		candidate.Intents = slices.Clone(input.Intents)
	}
	if len(input.Executions) == 0 {
		candidate.Executions = slices.Clone(input.Executions)
	}
	candidate.Migration.UnmappedKeys = slices.Clone(input.Migration.UnmappedKeys)
	candidate.Migration.Sources = slices.Clone(input.Migration.Sources)
	for n := range candidate.Migration.Sources {
		candidate.Migration.Sources[n].Keys = slices.Clone(input.Migration.Sources[n].Keys)
	}
	if candidate.Accounting != nil {
		candidate.Accounting.Entries = slices.Clone(input.Accounting.Entries)
	}
	terminal := map[string]time.Time{}
	for _, i := range input.Intents {
		terminal[i.ExecutionID] = laterControlTime(terminal[i.ExecutionID], laterControlTime(i.Admitted, i.Updated))
	}
	expired := map[string]bool{}
	changed := map[string]time.Time{}
	for n := range candidate.Executions {
		e := &candidate.Executions[n]
		e.Attempts = slices.Clone(input.Executions[n].Attempts)
		if len(e.Calls) == 0 {
			e.Calls = slices.Clone(input.Executions[n].Calls)
		}
		if e.State != executionReady || e.ArtifactExpires.After(now) {
			continue
		}
		if e.Generation == math.MaxUint64 || validateExecutionTransition(e.State, executionUnavailable) != nil {
			return controlSnapshot{}, nil, errControlSnapshot
		}
		expired[e.ArtifactID] = true
		e.Generation++
		e.State, e.Reason = executionUnavailable, "artifact_expired"
		e.Eligible, e.Reusable = false, false
		e.Publication = nil
		e.ArtifactID, e.ArtifactSHA256, e.ArtifactExpires = "", "", time.Time{}
		e.Terminal = laterControlTime(laterControlTime(now, e.Updated), terminal[e.ID])
		e.Updated = e.Terminal
		changed[e.ID] = e.Terminal
	}
	for n := range candidate.Intents {
		i := &candidate.Intents[n]
		end, ok := changed[i.ExecutionID]
		if !ok || i.State != "ready" {
			continue
		}
		i.State, i.Reason, i.ArtifactID = "unavailable", "artifact_expired", ""
		i.Terminal = end
		i.Updated = end
	}
	if _, err := encodeControlSnapshot(candidate); err != nil {
		return controlSnapshot{}, nil, err
	}
	return candidate, expired, nil
}

func artifactReferences(s controlSnapshot) map[string]bool {
	refs := map[string]bool{}
	for _, e := range s.Executions {
		refs[e.ArtifactID] = true
		if e.Publication != nil {
			refs[e.Publication.ArtifactID] = true
		}
	}
	for _, i := range s.Intents {
		refs[i.ArtifactID] = true
	}
	return refs
}

// Only the consumed offline admin operation calls this method. Dependency
// ownership remains exclusive for the whole batch; no dependency locks are
// acquired beneath the control mutex. A failed ack never authorizes unlink.
func (s *controlStore) reclaimArtifacts(now time.Time) (result StoreAdminReclamation, err error) {
	inventory, artifactID, err := controlDependencies(s.ledger, s.artifacts)
	if err != nil {
		return result, err
	}
	s.artifacts.mu.Lock()
	leases := len(s.artifacts.leases)
	s.artifacts.mu.Unlock()
	if leases != 0 {
		return result, errArtifactStoreLease
	}
	files, err := s.artifacts.Inventory()
	if err != nil {
		return result, err
	}
	s.mu.Lock()
	if s.runtime != nil || s.checkOwnerHandleLocked(controlOwner{s, s.ownerStartRevision}) != nil || !controlCheckpointMatchesInventory(s.snapshot.Accounting, inventory) || s.snapshot.ArtifactStoreID != artifactID {
		s.mu.Unlock()
		return result, errControlStoreUnavailable
	}
	candidate, expired, err := expireControlArtifacts(s.snapshot, now)
	if err == nil && len(expired) > 0 {
		err = s.commitRuntimeSnapshotLocked(s.snapshot.Revision, candidate)
	}
	revision := s.snapshot.Revision
	s.mu.Unlock()
	if err != nil {
		return result, err
	}
	result.DetachedExecutions = len(expired)
	verify := func() error {
		if err := s.checkDependencies(inventory, artifactID); err != nil {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.runtime != nil || s.checkOwnerHandleLocked(controlOwner{s, s.ownerStartRevision}) != nil || s.snapshot.Revision != revision || !controlCheckpointMatchesInventory(s.snapshot.Accounting, inventory) {
			return errControlStoreUnavailable
		}
		return nil
	}
	if err = verify(); err != nil {
		return result, err
	}
	refs := artifactReferences(candidate)
	cutoff := now.Add(-artifactOrphanMinimumAge)
	for _, file := range files {
		if refs[file.artifactID] {
			continue
		}
		modified := file.modified.UTC()
		if !expired[file.artifactID] && (modified.IsZero() || !validControlTime(modified) || modified.After(cutoff)) {
			continue
		}
		if err = s.artifacts.DeleteDetached(file); err != nil {
			return result, err
		}
		result.DeletedFiles++
		result.DeletedBytes += file.size
	}
	remaining, err := s.artifacts.Inventory()
	if err != nil {
		return result, err
	}
	if err = verify(); err != nil {
		return result, err
	}
	count := len(remaining)
	result.RetainedFiles = &count
	return result, nil
}
