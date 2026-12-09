package walkthrough

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// Investigation's worker consumer needs only pinned reads and fresh identity.
// ResolveRef belongs exclusively to the original acquisition driver.
type investigationSource interface {
	GetRepo(context.Context, string, string) (githubclient.Repo, error)
	GetTree(context.Context, string, string, string, githubclient.TreeLimits) (githubclient.FileTree, error)
	GetFileContents(context.Context, string, string, string, []string, githubclient.ContentLimits) (githubclient.FetchedContents, error)
}
type workerSource struct {
	worker        *executionWorker
	path, outcome string
	bytes         int
}

func newWorkerInvestigation(w *executionWorker) *Investigation {
	q := w.queue
	return &Investigation{github: w.source, ctx: w.ctx, cancel: func() {}, limits: q.runtime.observationAdapter.limits, repo: copyArtifactRepo(q.seed.repo), repoObservedAt: q.seed.metadataObservedAt, originalSizes: map[string]int{}, eligible: map[string]bool{}, components: map[string]bool{}, attempted: map[string]bool{}, read: map[string]EvidenceFile{}, outcome: analysis.OutcomeComplete, bundle: Bundle{Identity: q.identity, CapturedAt: time.Now().UTC()}}
}
func (s *workerSource) exact(ctx context.Context, owner, name, commit string) error {
	if s == nil || s.worker == nil || s.worker.queue == nil || s.worker.source != s {
		return errProbeOwner
	}
	q := s.worker.queue
	if ctx != s.worker.ctx || owner != q.identity.Owner || name != q.identity.Name || commit != q.identity.Commit {
		return errProbeOwner
	}
	return nil
}
func (w *executionWorker) identity() githubclient.VisibilityIdentity {
	q := w.queue
	return githubclient.VisibilityIdentity{RepoID: q.identity.RepoID, Owner: q.identity.Owner, Name: q.identity.Name}
}
func (w *executionWorker) fresh() (*githubclient.OwnedVisibilityPermit, error) {
	return w.queue.runtime.observationAdapter.gate.CheckOwned(w, w.identity())
}
func (s *workerSource) GetRepo(ctx context.Context, owner, name string) (githubclient.Repo, error) {
	if s == nil || s.worker == nil || s.worker.queue == nil {
		return githubclient.Repo{}, errProbeOwner
	}
	if err := s.exact(ctx, owner, name, s.worker.queue.identity.Commit); err != nil {
		return githubclient.Repo{}, err
	}
	p, err := s.worker.fresh()
	if err != nil {
		return githubclient.Repo{}, err
	}
	p.Close()
	s.path = ""
	s.outcome = ""
	s.bytes = 0
	if err = s.worker.lease.Commit(githubclient.WorkerSourceReturned, nil); err != nil {
		return githubclient.Repo{}, err
	}
	return copyArtifactRepo(s.worker.queue.seed.repo), nil
}
func (s *workerSource) begin(ctx context.Context, owner, name, commit string) (*githubclient.SourceObservation, error) {
	if err := s.exact(ctx, owner, name, commit); err != nil {
		return nil, err
	}
	return s.worker.queue.runtime.observationAdapter.gate.BeginSourceRequest(s.worker, s.worker.identity())
}
func (s *workerSource) GetTree(ctx context.Context, owner, name, commit string, limits githubclient.TreeLimits) (tree githubclient.FileTree, err error) {
	if err = s.exact(ctx, owner, name, commit); err != nil {
		return tree, err
	}
	// The first bulk acquisition always follows a current public-only check.
	if _, err = s.GetRepo(ctx, owner, name); err != nil {
		return tree, err
	}
	op, err := s.begin(ctx, owner, name, commit)
	if err != nil {
		return tree, err
	}
	tree, err = s.worker.queue.runtime.offline.workers.client.GetTree(ctx, owner, name, commit, limits)
	err = op.Finish(err)
	s.path = ""
	s.bytes = 0
	s.outcome = ""
	err = errors.Join(err, s.worker.lease.Commit(githubclient.WorkerSourceReturned, nil))
	if err != nil {
		return githubclient.FileTree{}, err
	}
	return tree, nil
}
func (s *workerSource) GetFileContents(ctx context.Context, owner, name, commit string, paths []string, limits githubclient.ContentLimits) (f githubclient.FetchedContents, err error) {
	if err = s.exact(ctx, owner, name, commit); err != nil {
		return f, err
	}
	lim := s.worker.queue.runtime.observationAdapter.limits
	if limits.MaxFiles != 1 || limits.MaxFileBytes < 1 || limits.MaxFileBytes > lim.MaxFileBytes || limits.MaxTotalBytes < 1 || limits.MaxTotalBytes > lim.MaxTotalBytes {
		return f, ErrInvestigationBudget
	}
	if len(paths) != 1 || !safeReadPath(paths[0]) {
		return f, ErrSourceUnavailable
	}
	sum := sha256.Sum256([]byte(paths[0]))
	s.path = hex.EncodeToString(sum[:])
	s.outcome = "attempted"
	s.bytes = 0
	if err = s.worker.lease.Commit(githubclient.WorkerSource, nil); err != nil {
		return f, err
	}
	op, err := s.begin(ctx, owner, name, commit)
	if err != nil {
		return f, err
	}
	f, err = s.worker.queue.runtime.offline.workers.client.GetFileContents(ctx, owner, name, commit, paths, limits)
	err = op.Finish(err)
	s.outcome = "unavailable"
	s.bytes = 0
	if err == nil && len(f.Files) == 1 && f.Files[0].Path == paths[0] {
		s.bytes = min(len(f.Files[0].Content), limits.MaxFileBytes, limits.MaxTotalBytes)
		s.outcome = "retained"
		if f.Files[0].Truncated {
			s.outcome = "truncated"
		}
	}
	err = errors.Join(err, s.worker.lease.Commit(githubclient.WorkerSourceReturned, nil))
	if err != nil {
		return githubclient.FetchedContents{}, err
	}
	return f, nil
}
func (s *workerSource) commitLocked(returned bool) (githubclient.CommitOutcome, error) {
	w := s.worker
	q := w.queue
	store := q.runtime.owner.store
	c := cloneControlSnapshot(store.snapshot)
	e := executionIn(&c, q.id)
	if store.failed || e == nil || (!returned && (e.Generation != q.generation || !activeExecutionState(e.State))) || (returned && e.Generation != q.generation && e.Generation != q.generation+1) {
		return githubclient.CommitNotCommitted, errProbeOwner
	}
	e.APIAttempts = q.seed.budget.AttemptsUsed()
	if s.path != "" {
		found := false
		for n := range e.Attempts {
			if e.Attempts[n].PathSHA256 == s.path {
				if e.Attempts[n].Outcome != "attempted" {
					return githubclient.CommitNotCommitted, errProbeOwner
				}
				e.Attempts[n].Outcome = s.outcome
				found = true
				break
			}
		}
		if !found {
			if s.outcome != "attempted" || len(e.Attempts) >= e.AcquisitionLimits.MaxFiles {
				return githubclient.CommitNotCommitted, ErrInvestigationBudget
			}
			e.Attempts = append(e.Attempts, controlPathAttempt{PathSHA256: s.path, Outcome: s.outcome})
		}
	}
	if s.bytes < 0 || s.bytes > e.AcquisitionLimits.MaxTotalBytes-e.ConsumedBytes {
		return githubclient.CommitNotCommitted, ErrInvestigationBudget
	}
	e.ConsumedBytes += s.bytes
	if activeExecutionState(e.State) {
		e.Updated = laterControlTime(e.Updated, q.runtime.now().UTC())
		updateExecutionReceipts(&c, *e)
	}
	return commitWorkerCandidate(store, c)
}
