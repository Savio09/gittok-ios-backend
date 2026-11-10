package walkthrough

import (
	"encoding/json"
	"sort"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// sourceProvenance is private acquisition history, never a model input. Empty
// tree modes/SHAs/requests remain empty when the source did not supply them.
// ConsumedBytes includes bytes withheld or removed at a UTF-8 clipping boundary;
// it is not the sum of retained source sizes. Attempts are logical file reads,
// not physical HTTP request counts (which are not exposed by the client).
type sourceProvenance struct {
	// BundleSHA256 seals the exact exported snapshot at acquisition time. It
	// binds retained bytes (including clipped prefixes), source IDs, component
	// scope, truncation and pinned identity; it is not the original Git blob SHA.
	BundleSHA256       string                `json:"bundle_sha256"`
	Repo               githubclient.Repo     `json:"repo"`
	MetadataObservedAt time.Time             `json:"metadata_observed_at"`
	CapturedAt         time.Time             `json:"captured_at"`
	Tree               githubclient.FileTree `json:"tree"`
	Listed             bool                  `json:"listed"`
	Limits             analysis.Limits       `json:"limits"`
	Outcome            analysis.Outcome      `json:"outcome"`
	Verified           bool                  `json:"verified"`
	Attempts           []string              `json:"attempts"`
	ConsumedBytes      int                   `json:"consumed_bytes"`
	OriginalSizes      map[string]int        `json:"original_sizes"`
}

func copyArtifactRepo(r githubclient.Repo) githubclient.Repo {
	r.Topics = append([]string(nil), r.Topics...)
	if r.Metadata != nil {
		metadata := make(map[string]githubclient.MetadataField, len(r.Metadata))
		for k, v := range r.Metadata {
			metadata[k] = v
		}
		r.Metadata = metadata
	}
	return r
}

func copySourceProvenance(p *sourceProvenance) *sourceProvenance {
	if p == nil {
		return nil
	}
	copied := *p
	copied.Repo = copyArtifactRepo(p.Repo)
	copied.Tree.Entries = append([]githubclient.TreeEntry(nil), p.Tree.Entries...)
	copied.Attempts = append([]string(nil), p.Attempts...)
	copied.OriginalSizes = make(map[string]int, len(p.OriginalSizes))
	for k, v := range p.OriginalSizes {
		copied.OriginalSizes[k] = v
	}
	return &copied
}

func (s *Investigation) sourceProvenance(bundle Bundle) *sourceProvenance {
	attempts := make([]string, 0, len(s.attempted))
	for p := range s.attempted {
		attempts = append(attempts, p)
	}
	sort.Strings(attempts)
	return copySourceProvenance(&sourceProvenance{BundleSHA256: acquiredBundleDigest(bundle), Repo: s.repo, MetadataObservedAt: s.repoObservedAt, CapturedAt: time.Now().UTC(), Tree: s.tree, Listed: s.listed, Limits: s.limits, Outcome: s.outcome, Verified: s.verified, Attempts: attempts, ConsumedBytes: s.used, OriginalSizes: s.originalSizes})
}

// Bundle's private provenance is excluded by encoding/json, avoiding a cycle.
// Compute this seal while Investigation still owns the exact snapshot, before
// the caller can change its exported fields. The later envelope digest alone
// cannot establish this acquisition-to-acceptance relationship.
func acquiredBundleDigest(bundle Bundle) string {
	raw, err := json.Marshal(bundle)
	if err != nil {
		return ""
	}
	return sha256Digest(raw)
}

// validateSourceProvenance checks consistency of acquired observations without
// fabricating absent modes, blob IDs, request paths or metadata. A checksum
// cannot prove those observations truthful; trusted acquisition supplies them.
func validateSourceProvenance(p *sourceProvenance, b Bundle, acceptedAt time.Time, reusable bool) error {
	if p == nil || !validSHA256Digest(p.BundleSHA256) || p.BundleSHA256 != acquiredBundleDigest(b) || p.Limits.Validate() != nil || p.MetadataObservedAt.IsZero() || p.MetadataObservedAt.After(b.CapturedAt) || p.CapturedAt.Before(b.CapturedAt) || p.CapturedAt.After(acceptedAt) {
		return errArtifact
	}
	if p.Outcome != analysis.OutcomeComplete && p.Outcome != analysis.OutcomePartial {
		return errArtifact
	}
	if b.Complete != (p.Outcome == analysis.OutcomeComplete && p.Verified) || (reusable && (!b.Complete || !p.Listed)) {
		return errArtifact
	}
	if p.Repo.ID != b.Identity.RepoID || p.Repo.Owner != b.Identity.Owner || p.Repo.Name != b.Identity.Name || !p.Repo.Public || p.Repo.DefaultBranch == "" || !validArtifactRepo(p.Repo) {
		return errArtifact
	}
	if len(p.Tree.Entries) > p.Limits.MaxTreeEntries || p.Tree.MaxDepth < 0 || p.Tree.MaxDepth > p.Limits.MaxDepth || (!p.Listed && (len(p.Tree.Entries) > 0 || len(b.Paths) > 0 || len(b.Files) > 0)) {
		return errArtifact
	}
	if p.Tree.Request != "" && p.Tree.Request != githubclient.TreeRequestPath(b.Identity.Owner, b.Identity.Name, b.Identity.Commit) {
		return errArtifact
	}
	entries := make(map[string]githubclient.TreeEntry, len(p.Tree.Entries))
	eligible := make(map[string]bool)
	for _, entry := range p.Tree.Entries {
		if !regularPath(entry.Path) || entry.Size < 0 || (entry.SHA != "" && !commitPattern.MatchString(entry.SHA)) {
			return errArtifact
		}
		if _, duplicate := entries[entry.Path]; duplicate {
			return errArtifact
		}
		entries[entry.Path] = entry
		switch entry.Type {
		case "blob", "tree", "commit":
		default:
			return errArtifact
		}
		switch entry.Mode {
		case "", "100644", "100755", "040000", "40000", "120000", "160000":
		default:
			return errArtifact
		}
		if entry.Type == "blob" && (entry.Mode == "" || entry.Mode == "100644" || entry.Mode == "100755") && safeReadPath(entry.Path) {
			eligible[entry.Path] = true
		}
	}
	if len(b.Paths) != len(eligible) {
		return errArtifact
	}
	for _, path := range b.Paths {
		if !eligible[path] {
			return errArtifact
		}
	}
	if len(p.Attempts) > p.Limits.MaxFiles || p.ConsumedBytes < 0 || p.ConsumedBytes > p.Limits.MaxTotalBytes || len(p.OriginalSizes) != len(b.Files) {
		return errArtifact
	}
	attempted := make(map[string]bool, len(p.Attempts))
	for i, path := range p.Attempts {
		if !eligible[path] || (i > 0 && path <= p.Attempts[i-1]) {
			return errArtifact
		}
		attempted[path] = true
	}
	retained := 0
	for _, f := range b.Files {
		size, ok := p.OriginalSizes[f.Path]
		entry, listed := entries[f.Path]
		if !ok || !listed || !attempted[f.Path] || size < len(f.Content) || (!f.Truncated && size != len(f.Content)) || len(f.Content) > p.Limits.MaxFileBytes {
			return errArtifact
		}
		// A positive listing size is a supplied observation; zero may represent
		// absent provider size metadata. Never synthesize it from retained content.
		if entry.Size > 0 && entry.Size != size {
			return errArtifact
		}
		retained += len(f.Content)
	}
	if retained > p.ConsumedBytes {
		return errArtifact
	}
	return nil
}

func validArtifactRepo(r githubclient.Repo) bool {
	if r.Stars < 0 || len(r.Topics) > 128 || len(r.Metadata) > 8 {
		return false
	}
	for _, s := range []string{r.FullName, r.Description, r.Language, r.License, r.HTMLURL, r.DefaultBranch} {
		if !validText(s, 4096, true) {
			return false
		}
	}
	for _, topic := range r.Topics {
		if !validText(topic, 128, false) {
			return false
		}
	}
	for key, field := range r.Metadata {
		switch key {
		case "full_name", "description", "language", "stargazers_count", "pushed_at", "archived", "fork", "license.spdx_id":
		default:
			return false
		}
		if !validText(field.Value, 4096, true) || (field.Null && field.Value != "") {
			return false
		}
	}
	return true
}
