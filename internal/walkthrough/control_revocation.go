package walkthrough

import (
	"math"
	"slices"
	"time"
)

// This is the absolute VisibilityLimits.MaxActive ceiling. The later adapter
// must also enforce its configured lower bound before supplying the whole set.
const maxControlRevocationRepositories = 128

// revokeControlRepositories constructs a pure candidate; it grants no runtime
// ownership and performs no persistence. The typed writer will own Revision.
// Never-admitted probes have no durable identity and are not matched here.
func revokeControlRepositories(input controlSnapshot, repoIDs []int64, now time.Time) (controlSnapshot, error) {
	if len(repoIDs) == 0 || len(repoIDs) > maxControlRevocationRepositories || now.IsZero() || !validControlTime(now) {
		return controlSnapshot{}, errControlSnapshot
	}
	ids := make(map[int64]bool, len(repoIDs))
	for _, id := range repoIDs {
		if id <= 0 || ids[id] {
			return controlSnapshot{}, errControlSnapshot
		}
		ids[id] = true
	}
	if _, err := encodeControlSnapshot(input); err != nil {
		return controlSnapshot{}, err
	}
	// Even cancelled links constrain the execution's terminal timestamp.
	admitted := make(map[string]time.Time)
	for _, i := range input.Intents {
		if i.ExecutionID != "" {
			admitted[i.ExecutionID] = laterControlTime(admitted[i.ExecutionID], i.Admitted)
		}
	}
	for _, e := range input.Executions {
		if ids[e.Identity.RepoID] && (activeExecutionState(e.State) || e.State == executionReady) {
			if e.Generation == math.MaxUint64 || validateExecutionTransition(e.State, executionUnavailable) != nil {
				return controlSnapshot{}, errControlSnapshot
			}
		}
	}
	candidate := cloneControlSnapshot(input)
	// The canonical encoder normalizes empty slices. A reducer must preserve
	// the exact historical evidence, including nil versus allocated empties.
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
	terminal := make(map[string]time.Time)
	for n := range candidate.Executions {
		e := &candidate.Executions[n]
		e.Attempts = slices.Clone(input.Executions[n].Attempts)
		if len(e.Calls) == 0 {
			e.Calls = slices.Clone(input.Executions[n].Calls)
		}
		if !ids[e.Identity.RepoID] {
			continue
		}
		if activeExecutionState(e.State) || e.State == executionReady {
			e.Generation++
			e.State, e.Reason = executionUnavailable, "source_unavailable"
			e.Eligible, e.Reusable = false, false
			e.Publication = nil
			e.ArtifactID, e.ArtifactSHA256, e.ArtifactExpires = "", "", time.Time{}
			e.Terminal = laterControlTime(laterControlTime(now, e.Updated), admitted[e.ID])
			e.Updated = e.Terminal
		}
		terminal[e.ID] = e.Terminal
	}
	for n := range candidate.Intents {
		i := &candidate.Intents[n]
		if i.Identity == nil || !ids[i.Identity.RepoID] || !(activeExecutionState(executionState(i.State)) || i.State == "ready") {
			continue
		}
		// Cancelled interest alone is not a terminal state. Any retained ready
		// artifact or active receipt must lose source-serving authority as well.
		i.State, i.Reason, i.ArtifactID = "unavailable", "source_unavailable", ""
		i.Terminal = laterControlTime(laterControlTime(now, i.Updated), terminal[i.ExecutionID])
		i.Updated = i.Terminal
	}
	if _, err := encodeControlSnapshot(candidate); err != nil {
		return controlSnapshot{}, err
	}
	return candidate, nil
}
