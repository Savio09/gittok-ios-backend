package walkthrough

import (
	"time"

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
	if source != nil && a.capsule != nil {
		if in, err := selectedPreviewInput(source, id, a.capsule.acceptedAt); err == nil {
			input, disposition = in, compositionMatchedSource
		}
	}
	if disposition != compositionMatchedSource {
		if in, err := sourceFromAccepted(a); err == nil {
			input, disposition = in, compositionLimitedStorySource
		}
	}
	return attachNarrative(composeFrame(id, input, disposition), a.Sections()), disposition
}

// composeFrame builds deterministic source context independently of narrative
// acceptance. Its inputs have already passed the caller's eligibility gates.
func composeFrame(id Identity, input preview.Input, disposition compositionDisposition) apimodel.RepoPreview {
	slug := id.Owner + "/" + id.Name
	p := apimodel.RepoPreview{ID: slug, GitHubID: id.RepoID, Owner: id.Owner, Name: id.Name, Slug: slug, GitHubURL: "https://github.com/" + slug, Kind: apimodel.KindOther, KindEvidenceStatus: apimodel.EvidenceUnknown, EvidenceMode: apimodel.NotExecuted}
	context := &apimodel.SourceContext{Scope: apimodel.SourceScopeMetadata, Commit: id.Commit, Sections: []apimodel.Section{{Kind: apimodel.SectionDecision, Title: "Coverage notes", Body: "Source analysis is unavailable for this walkthrough. Contribution guidance is unavailable in the inspected sources.", EvidenceMode: apimodel.NotExecuted}}}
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
	p.SourceContext, p.Presentation, p.Sections = context, "walkthrough", nil
	p.Description = ""
	return p
}

// attachNarrative derives the duplicated card description by the same rule for
// projection and accepted composition. It grants no acceptance authority.
func attachNarrative(p apimodel.RepoPreview, sections []apimodel.Section) apimodel.RepoPreview {
	p.Presentation, p.Sections = "walkthrough", sections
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
	return p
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
	return sourceFromBundle(b, a.capsule.acceptedAt)
}

// sourceFromBundle is a projection of sealed acquisition, including a normal
// unverified pre-review bundle. It neither verifies identity nor mints Accepted
// or a canonical SourceSnapshot. Final callers retain separate authorization.
func sourceFromBundle(b Bundle, observedAt time.Time) (preview.Input, error) {
	p := b.provenance
	if observedAt.IsZero() || p == nil || !p.Listed {
		return preview.Input{}, errArtifact
	}
	if _, err := validateBundle(b); err != nil {
		return preview.Input{}, err
	}
	if err := validateSourceProvenance(p, b, observedAt, false); err != nil {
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

// selectedPreviewInput preserves the exact selected observation and its times.
func selectedPreviewInput(source *analysis.SourceSnapshot, id Identity, observedAt time.Time) (preview.Input, error) {
	if source == nil || observedAt.IsZero() || source.Identity() != (analysis.SourceIdentity{RepoID: id.RepoID, Owner: id.Owner, Name: id.Name, Commit: id.Commit}) {
		return preview.Input{}, errArtifact
	}
	input, err := source.PreviewInput()
	if err != nil || input.CapturedAt.IsZero() || input.MetadataObservedAt.IsZero() || input.CapturedAt.After(observedAt) || input.MetadataObservedAt.After(observedAt) {
		return preview.Input{}, errArtifact
	}
	return input, nil
}
