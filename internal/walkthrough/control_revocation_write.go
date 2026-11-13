package walkthrough

import (
	"crypto/sha256"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// revokeRepositories is a typed runtime transaction, not a snapshot setter.
// Before adapter binding this is an offline control-only operation. A bound
// runtime must revoke through its gate, after fencing observations.
func (r *intentRuntime) revokeRepositories(repoIDs []int64) error {
	if r == nil || r.owner.store == nil {
		return errControlStoreUnavailable
	}
	s := r.owner.store
	s.mu.Lock()
	defer s.unlockControl()
	if r.observationAdapter != nil {
		return errProbeOwner
	}
	return r.revokeRepositoriesLocked(repoIDs)
}

func (r *intentRuntime) revokeRepositoriesLocked(repoIDs []int64) error {
	s := r.owner.store
	if err := r.checkLocked(); err != nil {
		return err
	}
	now := r.now().UTC()
	candidate, err := revokeControlRepositories(s.snapshot, repoIDs, now)
	if err != nil {
		return err
	}
	matched := map[*probeSession]bool{}
	for run, a := range r.associations {
		selected := false
		for _, id := range repoIDs {
			if a.repo.ID == id {
				selected = true
				break
			}
		}
		if !selected || !run.session.eligible {
			continue
		}
		if run.runtime != r || r.sessions[run.session.id] != run.session || run.session.run != run {
			return errProbeOwner
		}
		for n := range candidate.Intents {
			if candidate.Intents[n].ID == run.session.id {
				if candidate.Intents[n].State != "probe" || candidate.Intents[n].Interest != "attached" {
					return errControlSnapshot
				}
				end := probeSourceUnavailable
				if actual, contextErr := r.contextEnd(run.session); contextErr != nil {
					end = actual
				}
				if err := r.terminalProbeAtLocked(&candidate.Intents[n], end, now); err != nil {
					return err
				}
				matched[run.session] = true
			}
		}
	}
	data, err := encodeControlSnapshot(candidate)
	if err != nil {
		return err
	}
	if r.ctx.Err() != nil {
		return errControlStoreUnavailable
	}
	// Validate owner, complete batch and input before recognizing a no-op.
	// A repeated/unmatched revocation never spends another durable revision.
	if sha256.Sum256(data) == s.digest {
		return nil
	}
	for session := range matched {
		r.retireLocked(session)
	}
	if err := s.commitRuntimeSnapshotLocked(s.snapshot.Revision, candidate); err != nil {
		if len(matched) > 0 {
			s.poisonLocked()
		}
		return err
	}
	for session := range matched {
		r.releaseRetiredLocked(session)
	}
	for _, q := range r.queues {
		for _, id := range repoIDs {
			if q.identity.RepoID == id {
				r.requestQueueEndLocked(q, githubclient.QueueStopped)
				break
			}
		}
	}
	return nil
}
