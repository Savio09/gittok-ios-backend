package analysis

import (
	"context"
	"encoding/json"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/sandbox"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

// SandboxObservationStore reads cached commit-pinned observations and enqueues
// eligible cache misses for out-of-band Docker sandbox workers.
type SandboxObservationStore interface {
	GetRuntimeObservation(ctx context.Context, repoID int64, commitSHA string) (store.RuntimeObservationRecord, bool, error)
	GetSandboxJobStatus(ctx context.Context, repoID int64, commitSHA string) (string, bool, error)
	EnqueueSandboxJob(ctx context.Context, repoID int64, commitSHA, slug, recipe string) (bool, error)
}

// UseSandboxStore wires durable PostgreSQL runtime observations & pull-queue.
func (s *Service) UseSandboxStore(st SandboxObservationStore) { s.sandboxStore = st }

func (s *Service) attachSandboxStatus(ctx context.Context, p *apimodel.RepoPreview) {
	if !s.publicOnly || p == nil || p.Sandbox != nil {
		return
	}
	var paths []string
	if in, ok := s.CachedPreviewInput(p.GitHubID, p.Owner, p.Name); ok {
		paths = in.Inspection.Paths
	} else if p.Architecture != nil {
		for _, m := range p.Architecture.Modules {
			if m.Path != "" {
				paths = append(paths, m.Path)
			}
		}
		for _, ep := range p.Architecture.EntryPoints {
			if ep.Path != "" {
				paths = append(paths, ep.Path)
			}
		}
	}

	status := sandbox.EvaluateEligibility(p, p.Architecture, paths)
	commit := ""
	if p.Architecture != nil && githubclient.ValidCommitID(p.Architecture.Commit) {
		commit = p.Architecture.Commit
	} else if p.SourceContext != nil && githubclient.ValidCommitID(p.SourceContext.Commit) {
		commit = p.SourceContext.Commit
	}

	if s.sandboxStore != nil && p.GitHubID > 0 && githubclient.ValidCommitID(commit) {
		// 1. Instant cache HIT from Postgres (zero VM overhead).
		if rec, found, err := s.sandboxStore.GetRuntimeObservation(ctx, p.GitHubID, commit); err == nil && found {
			var obs apimodel.RuntimeObservation
			if json.Unmarshal(rec.PayloadJSON, &obs) == nil && sandbox.ValidateObservation(obs) == nil {
				status.Status = "observed_running"
				status.EvidenceMode = apimodel.ObservedRunning
				status.Observation = &obs
				p.Sandbox = &status
				return
			}
		}
		// 2. Eligible cache MISS -> idempotently enqueue for outbound Docker worker.
		if (status.Eligibility == "eligible_cli" || status.Eligibility == "eligible_library") && sandbox.SupportedRecipes[status.Recipe] {
			if jobStatus, found, err := s.sandboxStore.GetSandboxJobStatus(ctx, p.GitHubID, commit); err == nil && found {
				if jobStatus == "queued" || jobStatus == "claimed" {
					status.Status = "queued"
				}
			} else if _, err := s.sandboxStore.EnqueueSandboxJob(ctx, p.GitHubID, commit, p.Slug, status.Recipe); err == nil {
				status.Status = "queued"
			}
		}
	}
	p.Sandbox = &status
}
