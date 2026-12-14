package walkthrough

import (
	"bytes"
	"encoding/json"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// Only the original private driver can install this verified read proof. The
// complete captured execution is compared again before the receipt-only write.
type readyReuseProof struct {
	execution controlExecution
	artifact  restoredArtifact
}
type readyAdmissionGuard struct {
	owner     *probeObservationOwner
	gate      *githubclient.VisibilityGate
	plan      *probeAdmission
	promotion *targetPromotion
	committed bool
}

func (a *probeAcquisitionAdapter) prepareReadyReuse(seed *probeAcquisitionSeed) (bool, error) {
	r := a.runtime
	s := r.owner.store
	s.mu.Lock()
	guard := probeAdmissionGuard{owner: seed.owner, gate: a.gate}
	if err := guard.validateStructure(); err != nil {
		s.unlockControl()
		return false, err
	}
	var selected *controlExecution
	for _, e := range s.snapshot.Executions {
		if e.ContentKey == guard.plan.key && e.State == executionReady {
			copy := cloneControlSnapshot(controlSnapshot{Executions: []controlExecution{e}}).Executions[0]
			selected = &copy
			break
		}
	}
	if selected == nil {
		s.unlockControl()
		return false, nil
	}
	e := *selected
	if !e.Eligible || !e.Reusable || e.Descriptor != guard.plan.descriptor || e.Identity != guard.plan.descriptor.Identity || e.Publication == nil || !r.now().Before(e.ArtifactExpires) {
		s.unlockControl()
		return true, ErrSourceUnavailable
	}
	ref := artifactReference{Publication: artifactPublication{ArtifactID: e.ArtifactID, ExecutionID: e.ID, Generation: e.Generation, Deadline: e.Publication.Deadline, VisibilityGeneration: e.Publication.VisibilityGeneration}, ContentKey: e.ContentKey, PayloadSHA256: e.ArtifactSHA256}
	s.unlockControl()
	restored, err := r.offline.artifacts.Read(ref, e.Descriptor)
	if err != nil {
		// Read can fail locally (missing/incompatible bytes) or poison its owner.
		r.offline.artifacts.mu.Lock()
		failed := r.offline.artifacts.failed
		r.offline.artifacts.mu.Unlock()
		if failed {
			s.mu.Lock()
			s.poisonLocked()
			s.unlockControl()
		}
		return true, err
	}
	if !restored.reusable || !restored.expiresAt.Equal(e.ArtifactExpires) {
		return true, ErrSourceUnavailable
	}
	s.mu.Lock()
	guard = probeAdmissionGuard{owner: seed.owner, gate: a.gate}
	err = guard.validateStructure()
	if err == nil {
		guard.plan.ready = &readyReuseProof{execution: e, artifact: restored}
	}
	s.unlockControl()
	return true, err
}
func (o *probeObservationOwner) LockReadyAdmission(g *githubclient.VisibilityGate) githubclient.ReadyAdmissionGuard {
	o.adapter.runtime.owner.store.mu.Lock()
	return &readyAdmissionGuard{owner: o, gate: g}
}
func (h *readyAdmissionGuard) ValidateReady() error {
	base := probeAdmissionGuard{owner: h.owner, gate: h.gate}
	if err := base.ValidateAdmission(); err != nil {
		return err
	}
	p := base.plan
	r := h.owner.adapter.runtime
	if p.ready == nil {
		return errProbeOwner
	}
	expected := p.ready.execution
	if !p.ready.artifact.reusable || !p.ready.artifact.expiresAt.Equal(expected.ArtifactExpires) || !r.now().Before(expected.ArtifactExpires) {
		return ErrSourceUnavailable
	}
	found := false
	for _, e := range r.owner.store.snapshot.Executions {
		if e.ID != expected.ID {
			continue
		}
		before, _ := json.Marshal(expected)
		now, _ := json.Marshal(e)
		if e.State != executionReady || !e.Eligible || !e.Reusable || e.Descriptor != p.descriptor || !bytes.Equal(before, now) {
			return ErrSourceUnavailable
		}
		found = true
		break
	}
	if !found {
		return ErrSourceUnavailable
	}
	promotion, err := r.policy.preparePromotion(h.owner.run.session.target, canonicalAdmissionTarget(p.seed.repo.ID))
	if err != nil {
		return err
	}
	h.plan, h.promotion = p, promotion
	return nil
}
func (h *readyAdmissionGuard) CommitReady() (githubclient.CommitOutcome, error) {
	if err := h.ValidateReady(); err != nil {
		return githubclient.CommitNotCommitted, err
	}
	r := h.owner.adapter.runtime
	s := r.owner.store
	candidate := cloneControlSnapshot(s.snapshot)
	e := h.plan.ready.execution
	found := false
	now := r.now().UTC()
	for n := range candidate.Intents {
		i := &candidate.Intents[n]
		if i.ID != h.owner.run.session.id {
			continue
		}
		if i.State != "probe" || i.Interest != "attached" {
			return githubclient.CommitNotCommitted, errProbeOwner
		}
		identity, descriptor := e.Identity, e.Descriptor
		i.Identity, i.Descriptor = &identity, &descriptor
		i.ContentKey, i.ExecutionID, i.ArtifactID = e.ContentKey, e.ID, e.ArtifactID
		i.State = "ready"
		i.Admitted = laterControlTime(laterControlTime(now, i.Updated), h.plan.seed.metadataObservedAt)
		i.Updated = i.Admitted
		i.AdmissionAudit = &controlAdmissionAudit{Version: 1, VerifiedRequestedAlias: true, MetadataObservedAt: h.plan.seed.metadataObservedAt}
		found = true
	}
	if !found {
		return githubclient.CommitNotCommitted, errProbeOwner
	}
	if err := s.replaceIntentRuntimeLocked(s.snapshot.Revision, candidate); err != nil {
		if s.failed {
			return githubclient.CommitUncertain, err
		}
		return githubclient.CommitNotCommitted, err
	}
	h.committed = true
	return githubclient.CommitAcknowledged, nil
}
func (h *readyAdmissionGuard) AcceptReady() {
	if !h.committed {
		panic("walkthrough: unacknowledged ready handoff")
	}
	r := h.owner.adapter.runtime
	session := h.owner.run.session
	h.promotion.apply(r.policy)
	session.target = canonicalAdmissionTarget(h.plan.seed.repo.ID)
	r.retireLocked(session)
	h.plan.result = admitProbeResult{observation: observeIntent(*r.intentLocked(session.id)), kind: githubclient.AdmissionReady}
}
func (h *readyAdmissionGuard) PoisonUncertain() { h.owner.adapter.runtime.owner.store.poisonLocked() }
func (h *readyAdmissionGuard) Unlock() func() {
	return unlockAdmissionAccounting(h.owner.adapter.runtime.owner.store, h.owner.run.admission)
}
