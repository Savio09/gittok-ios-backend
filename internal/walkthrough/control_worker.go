package walkthrough

import (
	"context"
	"log/slog"
	"math"
	"sort"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type offlineWorkerConfig struct {
	// Configure UseCache/UseLimits before sharing; runtime reconfiguration is unsupported.
	Source    *analysis.Service
	Admission offlineAdmissionConfig
	Workers   int
	Logger    *slog.Logger
}
type offlineWorkerPool struct {
	source             *analysis.Service
	sourcePolicySHA256 string
	engine             *Engine
	client             PublicGitHub
	count              int
	done               chan struct{}
	logger             *slog.Logger
}

// Explicit inactive constructor. The admission-only owner still never dispatches.
func openOfflineWorkerOwner(ctx context.Context, cfg offlineWorkerConfig, client PublicGitHub, opts ...EngineOption) (*offlineAdmissionOwner, error) {
	if cfg.Workers < 1 || cfg.Workers > cfg.Admission.MaxJobs || cfg.Workers > 64 {
		return nil, errIntentRequest
	}
	o, err := openOfflineAdmissionOwner(ctx, cfg.Admission, client)
	if err != nil {
		return nil, err
	}
	engine, err := NewEngine(cfg.Admission.Engine, o.ledger, opts...)
	if err == nil && (engine.cfg != cfg.Admission.Engine || engine.ledger != o.ledger || engine.driver != nil) {
		err = errIntentRequest
	}
	if err == nil {
		var actual contentIdentityDescriptor
		actual, err = engine.contentDescriptor(o.descriptor.Identity, cfg.Admission.Acquisition, cfg.Admission.SourcePolicySHA256, cfg.Admission.OperatorRevision)
		if err == nil && actual != o.descriptor {
			err = errIntentRequest
		}
	}
	if err != nil {
		_ = o.Close(context.Background())
		return nil, err
	}
	o.workers = &offlineWorkerPool{source: cfg.Source, sourcePolicySHA256: cfg.Admission.SourcePolicySHA256, engine: engine, client: client, count: cfg.Workers, done: make(chan struct{}), logger: cfg.Logger}
	go o.scheduleWorkers()
	return o, nil
}
func (o *offlineAdmissionOwner) scheduleWorkers() {
	defer close(o.workers.done)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-o.runtime.ctx.Done():
			return
		case <-ticker.C:
		}
		s := o.runtime.owner.store
		s.mu.Lock()
		if o.runtime.stopping || s.failed {
			s.unlockControl()
			return
		}
		var pending []*queuedExecution
		occupied := 0
		for _, q := range o.runtime.queues {
			if q.selected {
				occupied++
			} else if q.eligible && q.end == 0 && q.creator.physical == probeReturned && q.runtime.associations[q.creator.run] == nil {
				pending = append(pending, q)
			}
		}
		sort.Slice(pending, func(i, j int) bool { return pending[i].admittedRevision < pending[j].admittedRevision })
		for _, q := range pending {
			if occupied >= o.workers.count {
				break
			}
			q.selected = true
			occupied++
			q.start <- struct{}{}
		}
		s.unlockControl()
	}
}

type executionWorker struct {
	presentation      ownedPresentation
	queue             *queuedExecution
	ctx               context.Context
	cancel            context.CancelFunc
	started, deadline time.Time
	lease             *githubclient.WorkerLease
	returned          bool // control.mu, actual work return only
	source            *workerSource
	investigation     *Investigation
	calls             *workerEngineCalls
	publication       *workerPublication
}

func (q *queuedExecution) executeWorker() {
	entered := time.Now()
	r := q.runtime
	s := r.owner.store
	s.mu.Lock()
	if !q.eligible || q.end != 0 || r.stopping || !r.now().Before(q.deadline) {
		s.unlockControl()
		return
	}
	now := r.now()
	deadline := now.Add(2 * time.Minute)
	base, cancel := context.WithDeadline(r.ctx, deadline)
	w := &executionWorker{queue: q, ctx: q.seed.budget.Context(base), cancel: cancel, started: now.UTC(), deadline: deadline}
	q.worker = w
	expected := artifactReservationRequest{ExecutionID: q.id, Generation: q.generation, ContentKey: q.key, MaximumBytes: maxArtifactEncodedBytes, Deadline: q.deadline.UTC()}
	s.unlockControl()
	stages := workerStageTimer{diagnostics: q.diagnostics, now: time.Now, stage: "preparing", since: entered}
	// Acknowledged worker ownership precedes artifact I/O, so concurrent stop
	// cannot release the old reservation while Rebind is physically in progress.
	var err error
	w.lease, err = q.handle.ClaimWorker()
	if err == nil {
		q.diagnostics.workerStarted(entered)
		replacement, rebindErr := r.offline.artifacts.Rebind(q.reservation, expected, q.generation, deadline.UTC())
		err = rebindErr
		if err == nil {
			s.mu.Lock()
			q.reservation = replacement
			s.unlockControl()
		}
	}
	if err == nil {
		q.timer.Stop()
		s.mu.Lock()
		w.source = &workerSource{worker: w}
		w.calls = &workerEngineCalls{worker: w}
		s.unlockControl()
		w.investigation = newWorkerInvestigation(w)
		w.presentation.descriptor = q.descriptor
		pool := r.offline.workers
		if pool.source != nil && w.ctx.Err() == nil {
			id := q.identity
			if snapshot, ok := pool.source.CachedSource(id.RepoID, id.Owner, id.Name, id.Commit, pool.sourcePolicySHA256); ok {
				w.presentation.source = &snapshot
			}
		}
		w.presentation.selectedAt = time.Now().UTC()
		err = w.ctx.Err()
		if err == nil {
			err = w.presentation.validate(q.identity)
		}
		if err == nil {
			var accepted Accepted
			accepted, err = pool.engine.runOwned(w.ctx, q.id, w.investigation, stages.change, w.calls, w.presentation, q.diagnostics.providerStats())
			if err == nil {
				stages.change("publishing")
				err = w.publish(accepted)
			}
		}
	}
	stages.finish()
	cancel()
	s.mu.Lock()
	w.returned = true
	if err != nil {
		q.workerErr = err
	}
	r.requestQueueEndLocked(q, githubclient.QueueStopped)
	s.unlockControl()
	if w.lease != nil {
		w.lease.Returned()
	}
}
func (q *queuedExecution) LockWorker(g *githubclient.VisibilityGate) githubclient.WorkerGuard {
	q.runtime.owner.store.mu.Lock()
	return &executionWorkerGuard{queue: q, gate: g}
}

type executionWorkerGuard struct {
	queue *queuedExecution
	gate  *githubclient.VisibilityGate
}

func (h *executionWorkerGuard) ValidateWorker(id githubclient.QueueIdentity, cleanup bool) error {
	q := h.queue
	r := q.runtime
	s := r.owner.store
	if s.runtime != r || r.offline == nil || r.offline.workers == nil || r.queues[q.id] != q || q.cleaned || q.worker == nil || h.gate != r.observationAdapter.gate || id.ExecutionID != q.id || id.Generation != q.generation || id.Identity != (githubclient.VisibilityIdentity{RepoID: q.identity.RepoID, Owner: q.identity.Owner, Name: q.identity.Name}) {
		return errProbeOwner
	}
	if cleanup {
		return nil
	}
	if err := r.checkLocked(); err != nil {
		return err
	}
	if !q.eligible || q.end != 0 || q.worker.returned || q.worker.ctx.Err() != nil && (q.worker.publication == nil || !q.worker.publication.prepared || q.worker.publication.ctx.Err() != nil) {
		return errProbeOwner
	}
	return nil
}
func (h *executionWorkerGuard) ClaimWorker() (githubclient.ObservationOwner, uint64, githubclient.CommitOutcome, error) {
	q := h.queue
	w := q.worker
	r := q.runtime
	s := r.owner.store
	candidate := cloneControlSnapshot(s.snapshot)
	e := executionIn(&candidate, q.id)
	if e == nil || e.State != executionQueued || e.Generation != q.generation || e.Generation == math.MaxUint64 || !r.now().Before(q.deadline) || w.started.Before(e.Created) || !w.started.Before(e.QueueDeadline) {
		return nil, 0, githubclient.CommitNotCommitted, errProbeOwner
	}
	e.Generation++
	e.State = executionReading
	e.Started = w.started
	e.Deadline = w.deadline.UTC()
	e.Updated = laterControlTime(e.Updated, w.started)
	updateExecutionReceipts(&candidate, *e)
	outcome, err := commitWorkerCandidate(s, candidate)
	if outcome != githubclient.CommitAcknowledged {
		return nil, 0, outcome, err
	}
	q.generation = e.Generation
	return w, e.Generation, outcome, nil
}
func (h *executionWorkerGuard) CommitWorker(action githubclient.WorkerAction, epoch uint64) (githubclient.CommitOutcome, error) {
	w := h.queue.worker
	switch action {
	case githubclient.WorkerPlan, githubclient.WorkerAccounting, githubclient.WorkerDispatch:
		return w.calls.commitLocked(action)
	case githubclient.WorkerSource, githubclient.WorkerSourceReturned:
		return w.source.commitLocked(action == githubclient.WorkerSourceReturned)
	case githubclient.WorkerPreparePublication, githubclient.WorkerPublication, githubclient.WorkerReady:
		return w.commitPublicationLocked(action, epoch)
	}
	return githubclient.CommitNotCommitted, errProbeOwner
}
func (h *executionWorkerGuard) RetireWorker(end githubclient.QueueEnd) {
	h.queue.runtime.requestQueueEndLocked(h.queue, end)
}
func (h *executionWorkerGuard) PoisonUncertain() { h.queue.runtime.owner.store.poisonLocked() }
func (h *executionWorkerGuard) Unlock() func() {
	return h.queue.runtime.owner.store.unlockControlDeferred()
}
func (h *executionWorkerGuard) UnlockWorker(action githubclient.WorkerAction) func() {
	cleanup := h.queue.runtime.owner.store.unlockControlDeferred()
	return func() {
		if action == githubclient.WorkerPlan || action == githubclient.WorkerAccounting || action == githubclient.WorkerDispatch {
			h.queue.worker.calls.end()
		}
		if cleanup != nil {
			cleanup()
		}
	}
}
func executionIn(s *controlSnapshot, id string) *controlExecution {
	for n := range s.Executions {
		if s.Executions[n].ID == id {
			return &s.Executions[n]
		}
	}
	return nil
}
func updateExecutionReceipts(s *controlSnapshot, e controlExecution) {
	for n := range s.Intents {
		i := &s.Intents[n]
		if i.ExecutionID == e.ID && (activeExecutionState(executionState(i.State)) || i.State == "ready") {
			i.State = string(e.State)
			i.Updated = laterControlTime(i.Updated, e.Updated)
			i.ArtifactID = e.ArtifactID
			if !activeExecutionState(e.State) && e.State != executionReady {
				i.Terminal = e.Terminal
				i.Reason = e.Reason
			}
		}
	}
}
func commitWorkerCandidate(s *controlStore, c controlSnapshot) (githubclient.CommitOutcome, error) {
	err := s.commitRuntimeSnapshotLocked(s.snapshot.Revision, c)
	if err == nil {
		return githubclient.CommitAcknowledged, nil
	}
	if s.failed {
		return githubclient.CommitUncertain, err
	}
	return githubclient.CommitNotCommitted, err
}
func (w *executionWorker) Context() context.Context { return w.ctx }
func (w *executionWorker) LockObservation(g *githubclient.VisibilityGate) githubclient.ObservationGuard {
	w.queue.runtime.owner.store.mu.Lock()
	return &workerObservationGuard{worker: w, gate: g}
}

type workerObservationGuard struct {
	worker *executionWorker
	gate   *githubclient.VisibilityGate
}

func (h *workerObservationGuard) ValidateSource(id githubclient.VisibilityIdentity) error {
	q := h.worker.queue
	if q.worker != h.worker {
		return errProbeOwner
	}
	if id != (githubclient.VisibilityIdentity{RepoID: q.identity.RepoID, Owner: q.identity.Owner, Name: q.identity.Name}) {
		return errProbeOwner
	}
	return (&executionWorkerGuard{q, h.gate}).ValidateWorker(githubclient.QueueIdentity{ExecutionID: q.id, Generation: q.generation, Identity: id}, false)
}
func (h *workerObservationGuard) ValidateLookup(githubclient.RepositorySlug) error {
	return errProbeOwner
}
func (h *workerObservationGuard) ClaimLookup(githubclient.RepositorySlug) error { return errProbeOwner }
func (h *workerObservationGuard) ValidateResult(githubclient.RepositorySlug, githubclient.Repo) error {
	return errProbeOwner
}
func (h *workerObservationGuard) KnownIDs(githubclient.RepositorySlug) ([]int64, error) {
	return nil, errProbeOwner
}
func (h *workerObservationGuard) AcceptLookup(githubclient.RepositorySlug, githubclient.Repo, func(bool)) error {
	return errProbeOwner
}
func (h *workerObservationGuard) ReleaseLookup() bool {
	q := h.worker.queue
	return q.runtime.observationAdapter.gate == h.gate && q.worker == h.worker && h.worker.returned
}
func (h *workerObservationGuard) RevokeRepositories(ids []int64) error {
	return h.worker.queue.runtime.revokeRepositoriesLocked(ids)
}
func (h *workerObservationGuard) Unlock() func() {
	return h.worker.queue.runtime.owner.store.unlockControlDeferred()
}
