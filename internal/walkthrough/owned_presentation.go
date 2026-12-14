package walkthrough

import (
	"reflect"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

// One execution's selected evidence, never a source or publication authority.
// SourceSnapshot's private encoded string makes the value copy immutable.
type ownedPresentation struct {
	descriptor contentIdentityDescriptor
	source     *analysis.SourceSnapshot
	selectedAt time.Time
}

func (p ownedPresentation) validate(identity Identity) error {
	if p.descriptor.Identity != identity || p.selectedAt.IsZero() {
		return errArtifact
	}
	if _, err := contentIdentityKey(p.descriptor); err != nil {
		return err
	}
	_, err := makeArtifactAnalysis(p.source, identity, p.descriptor, p.selectedAt)
	return err
}
func (p ownedPresentation) final(accepted Accepted, frame apimodel.RepoPreview) error {
	actual, disposition := composePreview(accepted, p.source)
	expected := compositionLimitedStorySource
	if p.source != nil {
		expected = compositionMatchedSource
	}
	if disposition != expected || !reflect.DeepEqual(actual, attachNarrative(frame, accepted.Sections())) {
		return errArtifact
	}
	return nil
}
