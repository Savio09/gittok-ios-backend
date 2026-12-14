package walkthrough

import (
	"context"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"time"
)

type workerPublication struct {
	ctx         context.Context
	cancel      context.CancelFunc
	options     artifactOptions
	ref         artifactReference
	disposition artifactWriteDisposition
	prepared    bool
}

func (w *executionWorker) publish(accepted Accepted) error {
	q := w.queue
	r := q.runtime
	permit, err := w.fresh()
	if err != nil {
		return err
	}
	defer permit.Close()
	now := r.now()
	deadline := now.Add(10 * time.Second)
	ctx, cancel := context.WithDeadline(r.ctx, deadline)
	defer cancel()
	p := &workerPublication{ctx: ctx, cancel: cancel, options: artifactOptions{SourceSnapshot: w.presentation.source, Publication: artifactPublication{ArtifactID: q.reservation.artifactID, ExecutionID: q.id, Generation: q.generation, Deadline: deadline.UTC()}, Descriptor: q.descriptor, ExpiresAt: accepted.capsule.acceptedAt.Add(maxArtifactTTL).UTC(), Reusable: w.investigation.Outcome().Cacheable() && w.investigation.Snapshot().Complete}}
	r.owner.store.mu.Lock()
	w.publication = p
	r.owner.store.unlockControl()
	if err = w.lease.Commit(githubclient.WorkerPreparePublication, permit); err != nil {
		return err
	}
	encoded, ref, err := encodeAcceptedArtifact(accepted, p.options)
	if err != nil {
		return err
	}
	p.ref = ref
	if err = ctx.Err(); err != nil {
		return err
	}
	expected := artifactReservationRequest{ExecutionID: q.id, Generation: q.generation, ContentKey: q.key, MaximumBytes: maxArtifactEncodedBytes, Deadline: w.deadline.UTC()}
	replacement, err := r.offline.artifacts.Rebind(q.reservation, expected, q.generation, deadline.UTC())
	if err != nil {
		return err
	}
	s := r.owner.store
	s.mu.Lock()
	q.reservation = replacement
	s.unlockControl()
	if err = w.lease.Commit(githubclient.WorkerPublication, nil); err != nil {
		return err
	}
	p.disposition, err = r.offline.artifacts.PutWithDisposition(q.reservation, encoded, ref, q.descriptor)
	s.mu.Lock()
	switch p.disposition {
	case artifactWriteDurable:
		q.released = true
	case artifactWriteRetained:
		q.releaseErr = errArtifactStoreLease
		s.poisonLocked()
	}
	s.unlockControl()
	if err != nil {
		return err
	}
	if p.disposition != artifactWriteDurable {
		return errArtifactStoreLease
	}
	return w.lease.Commit(githubclient.WorkerReady, nil)
}
func (w *executionWorker) commitPublicationLocked(action githubclient.WorkerAction, epoch uint64) (githubclient.CommitOutcome, error) {
	p := w.publication
	q := w.queue
	s := q.runtime.owner.store
	if p == nil || p.ctx.Err() != nil || !q.runtime.now().Before(p.options.Publication.Deadline) {
		return githubclient.CommitNotCommitted, errProbeOwner
	}
	c := cloneControlSnapshot(s.snapshot)
	e := executionIn(&c, q.id)
	if e == nil || e.Generation != q.generation || !e.Eligible || !activeExecutionState(e.State) {
		return githubclient.CommitNotCommitted, errProbeOwner
	}
	for _, call := range e.Calls {
		if call.Disposition != "settled" {
			return githubclient.CommitNotCommitted, errControlAccountingUnreconciled
		}
	}
	if action == githubclient.WorkerPreparePublication {
		if w.ctx.Err() != nil || p.prepared || len(e.Calls) == 0 {
			return githubclient.CommitNotCommitted, errProbeOwner
		}
		p.options.Publication.VisibilityGeneration = epoch
		p.prepared = true
		return githubclient.CommitAcknowledged, nil
	}
	if !p.prepared || epoch != p.options.Publication.VisibilityGeneration || !sameArtifactPublication(p.ref.Publication, p.options.Publication) || p.ref.ContentKey != q.key || !validSHA256Digest(p.ref.PayloadSHA256) {
		return githubclient.CommitNotCommitted, errProbeOwner
	}
	now := q.runtime.now().UTC()
	if action == githubclient.WorkerPublication {
		if e.State == executionPublishing {
			return githubclient.CommitNotCommitted, errProbeOwner
		}
		e.State = executionPublishing
		e.Publication = &publicationPermit{ExecutionID: q.id, Generation: q.generation, ArtifactID: p.ref.Publication.ArtifactID, PayloadSHA256: p.ref.PayloadSHA256, Deadline: p.ref.Publication.Deadline, VisibilityGeneration: epoch}
	} else if action == githubclient.WorkerReady {
		if e.Publication == nil || p.disposition != artifactWriteDurable || !q.released {
			return githubclient.CommitNotCommitted, errProbeOwner
		}
		check := publicationCommitCheck{State: e.State, ExecutionID: q.id, Generation: q.generation, Eligible: e.Eligible, AccountingFinal: true, ArtifactID: p.ref.Publication.ArtifactID, PayloadSHA256: p.ref.PayloadSHA256, ArtifactExpiresAt: p.options.ExpiresAt, VisibilityGeneration: epoch, PublicIdentityVerified: true, Now: now}
		if err := validatePublicationCommit(*e.Publication, check); err != nil {
			return githubclient.CommitNotCommitted, err
		}
		e.State = executionReady
		e.ArtifactID = p.ref.Publication.ArtifactID
		e.ArtifactSHA256 = p.ref.PayloadSHA256
		e.ArtifactExpires = p.options.ExpiresAt
		e.Reusable = p.options.Reusable
	} else {
		return githubclient.CommitNotCommitted, errProbeOwner
	}
	e.APIAttempts = q.seed.budget.AttemptsUsed()
	e.Updated = laterControlTime(e.Updated, now)
	updateExecutionReceipts(&c, *e)
	return commitWorkerCandidate(s, c)
}
