package walkthrough

import (
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
)

// restoredArtifact preserves narrative acceptance and deterministic source
// context separately. The context is not part of what Accepted attests.
type restoredArtifact struct {
	reusable       bool
	expiresAt      time.Time
	Accepted       Accepted
	SourceSnapshot *analysis.SourceSnapshot
}

// makeArtifactAnalysis never substitutes absence for a selected snapshot that
// cannot be preserved. Later runtime integration must freeze selection before
// paid work; this codec itself neither acquires nor refreshes source context.
func makeArtifactAnalysis(snapshot *analysis.SourceSnapshot, identity Identity, descriptor contentIdentityDescriptor, acceptedAt time.Time) (artifactAnalysis, error) {
	if snapshot == nil {
		return artifactAnalysis{State: "absent"}, nil
	}
	encoded, err := snapshot.Encode()
	if err != nil {
		return artifactAnalysis{}, errArtifact
	}
	stored := artifactAnalysis{State: "snapshot", PolicySHA256: snapshot.PolicySHA256(), Snapshot: encoded}
	if _, err := decodeArtifactAnalysis(stored, identity, descriptor, acceptedAt); err != nil {
		return artifactAnalysis{}, err
	}
	return stored, nil
}

// Absent state has no policy preimage: the artifact validator separately
// compares its full descriptor with the caller's trusted configured descriptor.
// Snapshot state binds the supplied policy to that descriptor before decoding
// exact source bytes under the same identity/policy. Persisted data cannot
// choose its own compatibility policy merely by carrying a valid checksum.
func decodeArtifactAnalysis(context artifactAnalysis, identity Identity, descriptor contentIdentityDescriptor, acceptedAt time.Time) (*analysis.SourceSnapshot, error) {
	switch context.State {
	case "absent":
		if context.PolicySHA256 != "" || len(context.Snapshot) != 0 {
			return nil, errArtifact
		}
		return nil, nil
	case "snapshot":
		policy, err := analysisPolicyDigest(context.PolicySHA256)
		if err != nil || policy != descriptor.AnalysisSHA256 || descriptor.Identity != identity || len(context.Snapshot) == 0 {
			return nil, errArtifact
		}
		expected := analysis.SourceIdentity{RepoID: identity.RepoID, Owner: identity.Owner, Name: identity.Name, Commit: identity.Commit}
		snapshot, err := analysis.DecodeSourceSnapshot(context.Snapshot, expected, context.PolicySHA256)
		if err != nil {
			return nil, errArtifact
		}
		input, err := snapshot.PreviewInput()
		if err != nil || input.CapturedAt.After(acceptedAt) || input.MetadataObservedAt.After(acceptedAt) {
			return nil, errArtifact
		}
		return &snapshot, nil
	default:
		return nil, errArtifact
	}
}
