package walkthrough

import "crypto/sha256"

// revokeRepositories is a typed runtime transaction, not a snapshot setter.
// This runtime has no verified probe associations or live execution owners;
// successful revocation only invalidates the matching durable source state.
func (r *intentRuntime) revokeRepositories(repoIDs []int64) error {
	if r == nil || r.owner.store == nil {
		return errControlStoreUnavailable
	}
	s := r.owner.store
	s.mu.Lock()
	defer s.unlockControl()
	if err := r.checkLocked(); err != nil {
		return err
	}
	candidate, err := revokeControlRepositories(s.snapshot, repoIDs, r.now().UTC())
	if err != nil {
		return err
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
	return s.commitRuntimeSnapshotLocked(s.snapshot.Revision, candidate)
}
