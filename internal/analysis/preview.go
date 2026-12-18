package analysis

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

// Preview composes reusable acquisition and pure rendering. Only retained,
// validated evidence survives a partial read. No target code is executed.
//
// With a cache, current metadata is read and gated first on every request:
// only a repository GitHub reports public, with a positive stable ID and a
// valid canonical name, may be answered — from a stored snapshot for exactly
// that identity, or by acquiring from that same verified metadata. Only a
// completed bounded inspection is stored.
//
// With admission, identical misses for one verified identity share a single
// acquisition under its own deadline, and excess work fails fast with
// ErrOverloaded instead of queueing.
func (s *Service) Preview(ctx context.Context, owner, name string) (apimodel.RepoPreview, error) {
	if s.cache == nil && s.flights == nil {
		a, err := s.Acquire(ctx, owner, name)
		if err != nil {
			return apimodel.RepoPreview{}, err
		}
		p, err := s.render(ctx, a)
		if err == nil && a.Inspection.Revision.Resolved {
			s.attachPreviewGuidance(ctx, &p, a.Inspection.Revision.Ref)
		}
		return p, err
	}
	// Admission comes first: a refused caller makes no GitHub request at all.
	if s.flights != nil {
		if !s.flights.enter() {
			return apimodel.RepoPreview{}, ErrOverloaded
		}
		defer s.flights.exit()
	}
	workCtx, cancel, budget, deadline := s.workContext(ctx)
	defer cancel()
	repo, observedAt, err := s.metadata(workCtx, owner, name)
	if err != nil {
		return apimodel.RepoPreview{}, err
	}
	key := CacheKey{RepoID: repo.ID, Owner: repo.Owner, Name: repo.Name}
	cacheable := s.cache != nil && repo.ID > 0
	if cacheable {
		p, ok := s.cachedPreview(workCtx, key)
		s.observeCacheLookup(requestCacheLookup, ok)
		if err := ctx.Err(); err != nil {
			return apimodel.RepoPreview{}, err
		}
		if ok {
			return p, nil
		}
	}
	if s.afterCacheMiss != nil {
		s.afterCacheMiss()
	}
	var commit string
	var captured time.Time
	var source SourceSnapshot
	var immediate []apimodel.SetupStep
	run := func(ctx context.Context) (apimodel.RepoPreview, bool, error) {
		// A previous leader may have stored this identity's result after this
		// caller's lookup missed: serve it as the hit it is, without restoring
		// it (its provenance and expiry stay those of the original capture).
		if cacheable {
			p, ok := s.cachedPreview(workCtx, key)
			s.observeCacheLookup(workCacheLookup, ok)
			if err := ctx.Err(); err != nil {
				return apimodel.RepoPreview{}, false, err
			}
			if ok {
				return p, false, nil
			}
		}
		bounded, stop := context.WithDeadline(ctx, deadline)
		defer stop()
		a, err := s.acquireFrom(ctx, budget.Context(bounded), repo, observedAt, owner, name)
		if err != nil {
			return apimodel.RepoPreview{}, false, err
		}
		p, err := s.render(ctx, a)
		if err != nil {
			return apimodel.RepoPreview{}, false, err
		}
		commit, captured = a.Inspection.Revision.Ref, a.CapturedAt
		source, _ = a.SourceSnapshot()
		immediate = p.SetupGuide
		if a.Inspection.Revision.Resolved {
			s.attachPreviewGuidance(ctx, &p, commit)
		}
		return p, cacheable && a.Outcome.Cacheable() && bounded.Err() == nil, nil
	}
	store := func(p apimodel.RepoPreview) {
		p.SetupGuide = immediate
		p.RepositoryNotes = nil
		p.ReaderPending = false
		p.Recording = nil
		p.SourceTrace = nil
		p.IndexRevision = ""
		s.cache.putWithSource(key, commit, captured, p, source)
	}
	if s.flights != nil {
		return s.flights.do(ctx, key, run, store)
	}
	p, storable, err := run(ctx)
	if err == nil && storable && ctx.Err() == nil {
		store(p)
	}
	return p, err
}

func (s *Service) render(ctx context.Context, a Result) (apimodel.RepoPreview, error) {
	if err := ctx.Err(); err != nil {
		return apimodel.RepoPreview{}, err
	}
	bounded := ctx
	if !a.deadline.IsZero() {
		var cancel context.CancelFunc
		bounded, cancel = context.WithDeadline(ctx, a.deadline)
		defer cancel()
	}
	p := preview.BuildContext(bounded, preview.Input{Repo: a.Repo, Inspection: a.Inspection, CapturedAt: a.CapturedAt, MetadataObservedAt: a.MetadataObservedAt, Coverage: a.Coverage, Limitations: a.Limitations})
	if err := ctx.Err(); err != nil {
		return apimodel.RepoPreview{}, err
	}
	if a.Inspection.Revision.Resolved {
		s.attachPreviewEvidence(&p, a.Inspection.Revision.Ref, a.snapshot)
	}
	return p, nil
}

// CachedSource performs an exact, cache-only evidence lookup. It neither checks
// current visibility nor authorizes publication; callers must retain that gate.
// A miss never acquires source, renews quotas, or extends the stored expiry.
func (s *Service) CachedSource(repoID int64, owner, name, commit, policySHA256 string) (SourceSnapshot, bool) {
	if !s.publicOnly || s.cache == nil {
		return SourceSnapshot{}, false
	}
	return s.cache.source(SourceIdentity{RepoID: repoID, Owner: owner, Name: name, Commit: commit}, policySHA256)
}

func (s *Service) cachedPreview(ctx context.Context, key CacheKey) (apimodel.RepoPreview, bool) {
	entry, ok := s.cache.getEntry(key)
	if ok {
		s.attachPreviewEvidence(&entry.Preview, entry.Commit, entry.snapshot)
		s.attachPreviewGuidance(ctx, &entry.Preview, entry.Commit)
	}
	return entry.Preview, ok
}

// Rebuild a reading path only from the sealed acquisition at this revision.
// Operator-published traces and the on-demand worker take precedence.
func (s *Service) attachPreviewEvidence(p *apimodel.RepoPreview, commit string, snapshot SourceSnapshot) {
	s.attachEvidence(p, commit)
	if !s.publicOnly || p.SourceTrace != nil || p.IndexRevision != "" || p.Recording != nil {
		return
	}
	in, err := snapshot.PreviewInput()
	if err == nil && in.Inspection.Revision.Ref == commit {
		if p.Language == "JavaScript" {
			p.SourceTrace = preview.ExampleTrace(in, *p)
		}
		if p.SourceTrace == nil {
			p.SourceTrace = preview.SourcePair(in, *p)
		}
	}
}

// CachedPreviewInput returns the sealed preview.Input for a cached repository
// when available in the local snapshot cache.
func (s *Service) CachedPreviewInput(repoID int64, owner, name string) (preview.Input, bool) {
	if !s.publicOnly || s.cache == nil || repoID <= 0 {
		return preview.Input{}, false
	}
	if entry, ok := s.cache.getEntry(CacheKey{RepoID: repoID, Owner: owner, Name: name}); ok {
		if in, err := entry.snapshot.PreviewInput(); err == nil && in.Inspection.Revision.Resolved {
			return in, true
		}
	}
	return preview.Input{}, false
}

// AttachArchitecture derives the README-independent CodeArchitecture blueprint
// from the sealed cached SourceSnapshot when available, falling back to the
// non-README commit-pinned source claims already in the cached preview.
func (s *Service) AttachArchitecture(p *apimodel.RepoPreview) {
	s.attachArchitecture(p)
}

func (s *Service) attachArchitecture(p *apimodel.RepoPreview) {
	if !s.publicOnly || p == nil || p.Architecture != nil {
		return
	}
	if in, ok := s.CachedPreviewInput(p.GitHubID, p.Owner, p.Name); ok {
		if arch := preview.BuildArchitecture(in, p.Kind); arch != nil {
			p.Architecture = arch
			return
		}
	}
	p.Architecture = preview.BuildArchitectureFromPreview(p)
}

func (s *Service) attachNarratedWalkthrough(ctx context.Context, p *apimodel.RepoPreview) {
	if !s.publicOnly || p == nil || p.NarratedWalkthrough != nil {
		return
	}
	commit := ""
	if p.Architecture != nil && githubclient.ValidCommitID(p.Architecture.Commit) {
		commit = p.Architecture.Commit
	} else if p.SourceContext != nil && githubclient.ValidCommitID(p.SourceContext.Commit) {
		commit = p.SourceContext.Commit
	}
	if s.artifacts != nil && p.GitHubID > 0 && githubclient.ValidCommitID(commit) {
		if rec, found, err := s.artifacts.GetWalkthroughArtifact(ctx, p.GitHubID, commit, "ai_walkthrough"); err == nil && found {
			var nw apimodel.NarratedWalkthrough
			if json.Unmarshal(rec.PayloadJSON, &nw) == nil && nw.EvidenceMode == apimodel.NotExecuted && len(nw.Sections) > 0 {
				valid := true
				for _, sec := range nw.Sections {
					if len(sec.Claims) != 1 || !preview.ValidateStoryVisual(sec.Claims[0].Visual, sec.Claims[0]) {
						valid = false
						break
					}
				}
				if valid {
					p.NarratedWalkthrough = &nw
					return
				}
			}
		}
	}
	var inPtr *preview.Input
	if in, ok := s.CachedPreviewInput(p.GitHubID, p.Owner, p.Name); ok {
		inPtr = &in
	}
	p.NarratedWalkthrough = preview.BuildCodeWalkthrough(p, p.Architecture, inPtr)
}
