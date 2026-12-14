package walkthrough

import (
	"context"
	"errors"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// The consumer owns only the complete, immutable encoding. Source-bearing
// bytes become available only at the bound gate's receipt release below.
type durableReceiptResponse struct {
	body        []byte
	state       string
	association receiptAssociation
}

// This comparable tuple contains release authority, not mutable worker
// accounting or the store's global revision. Unrelated accounting may advance
// while the artifact is being restored or visibility is being checked.
type receiptAttachment struct {
	executionID string
	identity    Identity
	descriptor  contentIdentityDescriptor
	contentKey  string
	reference   artifactReference
	expires     time.Time
}

var errReceiptAttachmentChanged = errors.New("walkthrough: receipt attachment changed")

func (o *offlineAdmissionOwner) readReceipt(ctx context.Context, id string) (durableReceiptResponse, error) {
	i, attached, err := o.receiptSnapshot(ctx, id)
	if err != nil {
		return durableReceiptResponse{}, err
	}
	job := receiptProjection(i, o.runtime.now())
	if job.State != "ready" {
		return encodeObservedReceipt(job, i)
	}
	if attached == nil {
		return encodeObservedReceipt(unavailableReceipt(job, "artifact_unavailable", "terminal"), i)
	}
	a := *attached
	restored, err := o.artifacts.Read(a.reference, a.descriptor)
	if err != nil {
		o.artifacts.mu.Lock()
		poisoned := o.artifacts.failed
		o.artifacts.mu.Unlock()
		if poisoned {
			s := o.runtime.owner.store
			s.mu.Lock()
			s.poisonLocked()
			s.unlockControl()
			return durableReceiptResponse{}, errControlStoreUnavailable
		}
		return o.receiptWithoutSource(ctx, id, "artifact_unavailable", "terminal")
	}
	if !restored.expiresAt.Equal(a.expires) {
		return o.receiptWithoutSource(ctx, id, "artifact_unavailable", "terminal")
	}
	accepted := restored.Accepted
	if accepted.capsule == nil || accepted.capsule.inputs.Bundle.provenance == nil {
		return o.receiptWithoutSource(ctx, id, "artifact_unavailable", "terminal")
	}
	p, disposition := composePreview(accepted, restored.SourceSnapshot)
	expected := compositionLimitedStorySource
	if restored.SourceSnapshot != nil {
		expected = compositionMatchedSource
	}
	if disposition != expected {
		return o.receiptWithoutSource(ctx, id, "artifact_unavailable", "terminal")
	}
	job.Preview = &p
	encoded, err := encodeDurableReceipt(job)
	if err != nil {
		return durableReceiptResponse{}, err
	}
	if err := ctx.Err(); err != nil {
		return durableReceiptResponse{}, err
	}
	permit, err := o.adapter.gate.Acquire(ctx, githubclient.VisibilityIdentity{RepoID: a.identity.RepoID, Owner: a.identity.Owner, Name: a.identity.Name})
	if err != nil {
		return o.receiptWithoutSource(ctx, id, "visibility_unverified", "transient")
	}
	defer permit.Close()
	// The permit and bytes are private locals from this exact gate/read, never
	// parameters supplied by another caller. Publish performs only validation;
	// all detached cancellation/poison cleanup runs after gate release.
	var cleanup func()
	err = permit.Publish(func() error {
		s := o.runtime.owner.store
		s.mu.Lock()
		defer func() { cleanup = s.unlockControlDeferred() }()
		current, found, err := o.receiptSnapshotLocked(ctx, i.ID)
		if err != nil {
			return err
		}
		if current.Principal != i.Principal || current.State != i.State || current.Interest != i.Interest || !current.RetryUntil.Equal(i.RetryUntil) || found == nil || *found != a || receiptProjection(current, o.runtime.now()).State != "ready" {
			return errReceiptAttachmentChanged
		}
		return nil
	})
	if cleanup != nil {
		cleanup()
	}
	if err != nil {
		if ctx.Err() != nil {
			return durableReceiptResponse{}, ctx.Err()
		}
		if errors.Is(err, errReceiptAttachmentChanged) || errors.Is(err, githubclient.ErrVisibilitySuperseded) {
			return o.receiptWithoutSource(ctx, i.ID, "visibility_unverified", "transient")
		}
		return durableReceiptResponse{}, err
	}
	encoded.association = receiptAssociation{receiptID: i.ID, state: job.State, executionID: i.ExecutionID, artifactID: a.reference.Publication.ArtifactID}
	return encoded, nil
}

func (o *offlineAdmissionOwner) receiptSnapshot(ctx context.Context, id string) (controlIntent, *receiptAttachment, error) {
	if !o.registeredLifecycle() {
		return controlIntent{}, nil, errProbeOwner
	}
	if ctx == nil {
		return controlIntent{}, nil, errIntentRequest
	}
	principal, ok := auth.FromContext(ctx)
	if !ok || principal.ID == "" || !validArtifactID(id) {
		return controlIntent{}, nil, ErrJobUnavailable
	}
	if err := ctx.Err(); err != nil {
		return controlIntent{}, nil, err
	}
	s := o.runtime.owner.store
	s.mu.Lock()
	defer s.unlockControl()
	return o.receiptSnapshotLocked(ctx, id)
}

func (o *offlineAdmissionOwner) receiptSnapshotLocked(ctx context.Context, id string) (controlIntent, *receiptAttachment, error) {
	r := o.runtime
	if !o.registeredLifecycle() || r.offline != o || r.observationAdapter != o.adapter {
		return controlIntent{}, nil, errProbeOwner
	}
	if err := r.checkLocked(); err != nil {
		return controlIntent{}, nil, err
	}
	if err := ctx.Err(); err != nil {
		return controlIntent{}, nil, err
	}
	principal, ok := auth.FromContext(ctx)
	i := r.intentLocked(id)
	if !ok || principal.ID == "" || i == nil || i.Principal != principal.ID {
		return controlIntent{}, nil, ErrJobUnavailable
	}
	// Copy only the receipt's small value fields and pointed-to records. The
	// general snapshot clone serializes JSON, which must stay out of Publish.
	copied := *i
	if i.Identity != nil {
		identity := *i.Identity
		copied.Identity = &identity
	}
	if i.Descriptor != nil {
		descriptor := *i.Descriptor
		copied.Descriptor = &descriptor
	}
	if i.AdmissionAudit != nil {
		audit := *i.AdmissionAudit
		copied.AdmissionAudit = &audit
	}
	if receiptProjection(copied, r.now()).State != "ready" {
		return copied, nil, nil
	}
	e := executionIn(&r.owner.store.snapshot, i.ExecutionID)
	if e == nil || i.Identity == nil || i.Descriptor == nil || i.Interest != "attached" || e.State != executionReady || !e.Eligible || e.Publication == nil || i.ArtifactID != e.ArtifactID || i.ContentKey != e.ContentKey || *i.Identity != e.Identity || *i.Descriptor != e.Descriptor {
		return copied, nil, nil
	}
	expected := o.descriptor
	expected.Identity = e.Identity
	if !r.now().Before(e.ArtifactExpires) {
		copied.State, copied.Reason = "unavailable", "artifact_expired"
		return copied, nil, nil
	}
	if expected != e.Descriptor {
		return copied, nil, nil
	}
	ref := artifactReference{Publication: artifactPublication{ArtifactID: e.ArtifactID, ExecutionID: e.ID, Generation: e.Generation, Deadline: e.Publication.Deadline, VisibilityGeneration: e.Publication.VisibilityGeneration}, ContentKey: e.ContentKey, PayloadSHA256: e.ArtifactSHA256}
	return copied, &receiptAttachment{executionID: e.ID, identity: e.Identity, descriptor: e.Descriptor, contentKey: e.ContentKey, reference: ref, expires: e.ArtifactExpires}, nil
}

func (o *offlineAdmissionOwner) receiptWithoutSource(ctx context.Context, id, reason, kind string) (durableReceiptResponse, error) {
	i, attached, err := o.receiptSnapshot(ctx, id)
	if err != nil {
		return durableReceiptResponse{}, err
	}
	job := receiptProjection(i, o.runtime.now())
	if job.State == "ready" {
		if attached == nil {
			reason, kind = "artifact_unavailable", "terminal"
		}
		job = unavailableReceipt(job, reason, kind)
	}
	return encodeObservedReceipt(job, i)
}
func receiptProjection(i controlIntent, now time.Time) Job {
	job := Job{ID: i.ID, State: i.State, ReasonCode: i.Reason}
	if !i.RetryUntil.IsZero() && i.RetryUntil.UTC().Year() >= 1 && i.RetryUntil.UTC().Year() <= 9999 {
		job.RetryUntil = i.RetryUntil.UTC().Truncate(time.Millisecond).Format("2006-01-02T15:04:05.000Z")
	}
	if i.Identity != nil && i.Identity.RepoID > 0 {
		job.GitHubID = i.Identity.RepoID
	}
	if !i.RetryUntil.IsZero() && !now.Before(i.RetryUntil) {
		return unavailableReceipt(job, "receipt_expired", "terminal")
	}
	if i.Interest == "cancelled" && i.State == "ready" {
		return unavailableReceipt(job, "cancelled", "terminal")
	}
	switch i.State {
	case "probe":
		job.State = "queued"
		job.PollAfterMS = 1000
	case "queued", "reading", "writing", "reviewing":
		job.PollAfterMS = 1000
	case "publishing":
		job.State = "reviewing"
		job.PollAfterMS = 1000
	case "expired":
		return unavailableReceipt(job, "receipt_expired", "terminal")
	case "unavailable":
		job.UnavailabilityKind = "terminal"
		job.Message = visibilityMessage
	case "ready":
		job.ReasonCode = ""
	}
	return job
}
func unavailableReceipt(job Job, reason, kind string) Job {
	job.State = "unavailable"
	job.Preview = nil
	job.Stage = ""
	job.PollAfterMS = 0
	job.ReasonCode = reason
	job.UnavailabilityKind = kind
	job.Message = visibilityMessage
	return job
}
func encodeDurableReceipt(job Job) (durableReceiptResponse, error) {
	body, err := encodeReceiptResponse(job)
	if err != nil {
		return durableReceiptResponse{}, err
	}
	return durableReceiptResponse{body: body, state: job.State}, nil
}
