package walkthrough

import (
	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/crawler"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

type compositionDisposition string

const (
	compositionMatchedSource      compositionDisposition = "matched_source"
	compositionLimitedStorySource compositionDisposition = "limited_story_source"
	compositionMetadataOnly       compositionDisposition = "metadata_only"
)

// composePreview interprets one evidence pool and preserves the accepted scenes.
// It neither acquires evidence nor grants publication authorization. Callers must
// freeze a compatible source before generation; an unrelated snapshot adds nothing.
func composePreview(a Accepted, source *analysis.SourceSnapshot) (apimodel.RepoPreview, compositionDisposition) {
	if a.ID() == "" {
		return apimodel.RepoPreview{}, compositionMetadataOnly
	}
	id := a.Identity()
	disposition := compositionMetadataOnly
	var input preview.Input
	if source != nil && a.capsule != nil && !a.capsule.acceptedAt.IsZero() && source.Identity() == (analysis.SourceIdentity{RepoID: id.RepoID, Owner: id.Owner, Name: id.Name, Commit: id.Commit}) {
		if in, err := source.PreviewInput(); err == nil && !in.CapturedAt.IsZero() && !in.MetadataObservedAt.IsZero() && !in.CapturedAt.After(a.capsule.acceptedAt) && !in.MetadataObservedAt.After(a.capsule.acceptedAt) {
			input, disposition = in, compositionMatchedSource
		}
	}
	if disposition != compositionMatchedSource {
		if in, err := sourceFromAccepted(a); err == nil {
			input, disposition = in, compositionLimitedStorySource
		}
	}
	slug := id.Owner + "/" + id.Name
	p := apimodel.RepoPreview{ID: slug, GitHubID: id.RepoID, Owner: id.Owner, Name: id.Name, Slug: slug, GitHubURL: "https://github.com/" + slug, Kind: apimodel.KindOther, KindEvidenceStatus: apimodel.EvidenceUnknown, EvidenceMode: apimodel.NotExecuted}
	context := &apimodel.SourceContext{Scope: apimodel.SourceScopeMetadata, Commit: id.Commit, Sections: []apimodel.Section{{Kind: apimodel.SectionDecision, Title: "Coverage notes", Body: "Source analysis is unavailable for this walkthrough.", EvidenceMode: apimodel.NotExecuted}}}
	if disposition != compositionMetadataOnly {
		p = preview.Build(input)
		context.Scope = apimodel.SourceScopeSelected
		context.CapturedAt, context.MetadataObservedAt = &input.CapturedAt, &input.MetadataObservedAt
		context.Sections = p.Sections
		if disposition == compositionLimitedStorySource {
			context.Scope = apimodel.SourceScopeStory
			const note = "Context is limited to the sources inspected for this walkthrough."
			last := len(context.Sections) - 1
			if last >= 0 && context.Sections[last].Kind == apimodel.SectionDecision {
				if context.Sections[last].Body != "" {
					context.Sections[last].Body += " "
				}
				context.Sections[last].Body += note
			} else {
				context.Sections = append(context.Sections, apimodel.Section{Kind: apimodel.SectionDecision, Title: "Coverage notes", Body: note, EvidenceMode: apimodel.NotExecuted})
			}
		}
	}
	p.SourceContext, p.Presentation, p.Sections = context, "walkthrough", a.Sections()
	p.Description = ""
	for _, section := range p.Sections {
		if section.Kind == apimodel.SectionIdea {
			p.Description = section.Body
			break
		}
	}
	if p.Description == "" && len(p.Sections) > 0 {
		p.Description = p.Sections[0].Body
	}
	return p, disposition
}

// sourceFromAccepted adapts the original bounded story acquisition, never a
// canonical SourceSnapshot. Missing attempt reasons stay unknown; sizes and
// listing scope come from acquisition rather than retained-byte guesses.
func sourceFromAccepted(a Accepted) (preview.Input, error) {
	if a.capsule == nil || a.capsule.acceptedAt.IsZero() {
		return preview.Input{}, errArtifact
	}
	b := a.capsule.inputs.Bundle
	p := b.provenance
	if b.Identity != a.Identity() || p == nil || !p.Verified || !p.Listed {
		return preview.Input{}, errArtifact
	}
	if _, err := validateBundle(b); err != nil {
		return preview.Input{}, errArtifact
	}
	if err := validateSourceProvenance(p, b, a.capsule.acceptedAt, false); err != nil {
		return preview.Input{}, err
	}
	fetched := githubclient.FetchedContents{}
	retained := make(map[string]bool, len(b.Files))
	for _, f := range b.Files {
		retained[f.Path] = true
		fetched.Files = append(fetched.Files, githubclient.FileContent{Path: f.Path, Content: f.Content, Size: p.OriginalSizes[f.Path], Truncated: f.Truncated})
	}
	for _, path := range p.Attempts {
		if !retained[path] {
			fetched.Skipped = append(fetched.Skipped, githubclient.SkippedFile{Path: path, Reason: "Attempted source was not retained"})
		}
	}
	coverage := preview.Coverage{ContentsIncomplete: p.Outcome == analysis.OutcomePartial || len(fetched.Skipped) > 0}
	for _, entry := range p.Tree.Entries {
		if entry.Mode == "120000" {
			coverage.SymlinksExcluded = true
		}
	}
	return preview.Input{Repo: copyArtifactRepo(p.Repo), Inspection: crawler.NewInspection(p.Repo.Language, crawler.Revision{Ref: b.Identity.Commit, Resolved: true}, p.Tree, fetched), CapturedAt: b.CapturedAt, MetadataObservedAt: p.MetadataObservedAt, Coverage: coverage, Limitations: append([]string(nil), b.Limitations...)}, nil
}
