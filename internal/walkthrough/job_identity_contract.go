package walkthrough

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

var (
	errJobIdentity = errors.New("invalid walkthrough content identity")
	errIntentKey   = errors.New("invalid walkthrough intent key")
)

// stableSourceIdentity indexes unresolved accounting independently of caller,
// repository aliases and generation policies. Historical missing slugs must not
// erase a barrier when numeric repository identity and commit are known.
type stableSourceIdentity struct {
	RepoID int64
	Commit string
}

func sourceIdentityFor(identity Identity) (stableSourceIdentity, error) {
	if identity.RepoID <= 0 || !commitPattern.MatchString(identity.Commit) {
		return stableSourceIdentity{}, errJobIdentity
	}
	return stableSourceIdentity{RepoID: identity.RepoID, Commit: identity.Commit}, nil
}

// contentIdentityDescriptor is a versioned compatibility contract, not the
// unresolved-accounting key. Component digest builders must cover every policy
// input before reuse is activated: acquisition limits/selector/sanitization;
// analyzer/witness schemas; provider/model/prompts/tools/reviewer/limits/pricing;
// and presentation/citation/visual schemas. Empty digests never get defaults.
type contentIdentityDescriptor struct {
	Version            int      `json:"version"`
	Identity           Identity `json:"identity"`
	ArtifactSchema     int      `json:"artifact_schema"`
	AcquisitionSHA256  string   `json:"acquisition_sha256"`
	AnalysisSHA256     string   `json:"analysis_sha256"`
	GenerationSHA256   string   `json:"generation_sha256"`
	PresentationSHA256 string   `json:"presentation_sha256"`
}

func contentIdentityKey(descriptor contentIdentityDescriptor) (string, error) {
	if descriptor.Version != 1 || descriptor.ArtifactSchema <= 0 || !preview.ValidIdentity(descriptor.Identity.Owner, descriptor.Identity.Name) {
		return "", errJobIdentity
	}
	if _, err := sourceIdentityFor(descriptor.Identity); err != nil {
		return "", err
	}
	for _, digest := range []string{descriptor.AcquisitionSHA256, descriptor.AnalysisSHA256, descriptor.GenerationSHA256, descriptor.PresentationSHA256} {
		if !validSHA256Digest(digest) {
			return "", errJobIdentity
		}
	}
	// Fixed fields, integer values and explicit tags define canonical encoding.
	// Any encoding change needs a descriptor version change.
	data, err := json.Marshal(descriptor)
	if err != nil {
		return "", errJobIdentity
	}
	return sha256Digest(data), nil
}

func validSHA256Digest(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	for _, c := range digest {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func sha256Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// intentKeyDigest preserves the literal opaque key. Store uniqueness is
// (verified principal, key digest); the request fingerprint is compared apart.
func intentKeyDigest(key string) (string, error) {
	if len(key) < 16 || len(key) > 128 {
		return "", errIntentKey
	}
	for _, c := range key {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == ':' || c == '.') {
			return "", errIntentKey
		}
	}
	return sha256Digest([]byte(key)), nil
}

// intentRequestFingerprint covers the current empty-options POST contract.
// The handler must reject nonempty options before calling it. HEAD, current
// policies and credentials cannot change the identity of an existing intent.
func intentRequestFingerprint(owner, name string) (string, error) {
	if !preview.ValidIdentity(owner, name) {
		return "", errJobIdentity
	}
	request := struct {
		Version             int    `json:"version"`
		Method              string `json:"method"`
		Route               string `json:"route"`
		Owner               string `json:"owner"`
		Name                string `json:"name"`
		EmptyOptionsVersion int    `json:"empty_options_version"`
	}{1, "POST", "repository-walkthrough", strings.ToLower(owner), strings.ToLower(name), 1}
	data, err := json.Marshal(request)
	if err != nil {
		return "", errJobIdentity
	}
	return sha256Digest(data), nil
}
