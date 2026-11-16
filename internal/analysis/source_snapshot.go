package analysis

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Savio09/gittok-ios-backend/internal/corpus"

	"github.com/Savio09/gittok-ios-backend/internal/crawler"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

const maxSourceSnapshotBytes = 512 << 10
const sourceSnapshotVersion = 1

// Bump when selection, interpretation, or retained-source safety policy changes.
const sourceSnapshotPolicyVersion = 4

var ErrSourceSnapshot = errors.New("analysis: invalid or incompatible source snapshot")

// SourceIdentity is the exact pinned identity required by a snapshot consumer.
type SourceIdentity struct {
	RepoID              int64
	Owner, Name, Commit string
}

// SourceSnapshot owns canonical, immutable bytes. It is a source observation,
// not authorization to publish or proof of authenticity on a compromised host.
// Only acquisition and strict persisted-input decoding construct it.
type SourceSnapshot struct{ encoded string }

type snapshotEnvelope struct {
	Payload snapshotPayload `json:"payload"`
	SHA256  string          `json:"sha256"`
}

type snapshotPayload struct {
	Version            int                          `json:"version"`
	Repo               githubclient.Repo            `json:"repo"`
	Commit             string                       `json:"commit"`
	CapturedAt         time.Time                    `json:"captured_at"`
	MetadataObservedAt time.Time                    `json:"metadata_observed_at"`
	Tree               githubclient.FileTree        `json:"tree"`
	Requested          []string                     `json:"requested"`
	Fetched            githubclient.FetchedContents `json:"fetched"`
	Coverage           preview.Coverage             `json:"coverage"`
	Outcome            Outcome                      `json:"outcome"`
	Limits             Limits                       `json:"limits"`
	PolicySHA256       string                       `json:"policy_sha256"`
}

// SourceSnapshotPolicySHA256 binds the current versioned policies and limits.
func SourceSnapshotPolicySHA256(limits Limits) (string, error) {
	if limits.Validate() != nil {
		return "", ErrSourceSnapshot
	}
	raw, _ := json.Marshal(struct {
		Version, Builder int
		Limits           Limits
	}{sourceSnapshotPolicyVersion, preview.BuilderVersion, limits})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
func (p snapshotPayload) identity() SourceIdentity {
	return SourceIdentity{p.Repo.ID, p.Repo.Owner, p.Repo.Name, p.Commit}
}
func (s SourceSnapshot) payload() snapshotPayload {
	var e snapshotEnvelope
	_ = json.Unmarshal([]byte(s.encoded), &e)
	return e.Payload
}
func (s SourceSnapshot) Identity() SourceIdentity { return s.payload().identity() }
func (s SourceSnapshot) PolicySHA256() string     { return s.payload().PolicySHA256 }
func (s SourceSnapshot) Encode() ([]byte, error) {
	if s.encoded == "" {
		return nil, ErrSourceSnapshot
	}
	return []byte(s.encoded), nil
}
func (s SourceSnapshot) PreviewInput() (preview.Input, error) {
	if s.encoded == "" {
		return preview.Input{}, ErrSourceSnapshot
	}
	p := s.payload()
	return preview.Input{Repo: p.Repo, Inspection: crawler.NewInspection(p.Repo.Language, crawler.Revision{Ref: p.Commit, Resolved: true}, p.Tree, p.Fetched), CapturedAt: p.CapturedAt, MetadataObservedAt: p.MetadataObservedAt, Coverage: p.Coverage}, nil
}

// SourceSnapshot returns the original acquisition, independently of mutations
// to Result's exported fields. A manually assembled Result has no observation.
func (r Result) SourceSnapshot() (SourceSnapshot, bool) { return r.snapshot, r.snapshot.encoded != "" }
func freezeSourceSnapshot(r Result, limits Limits) SourceSnapshot {
	policy, _ := SourceSnapshotPolicySHA256(limits)
	p := snapshotPayload{
		Version: sourceSnapshotVersion, Repo: r.Repo, Commit: r.Inspection.Revision.Ref,
		CapturedAt: r.CapturedAt, MetadataObservedAt: r.MetadataObservedAt,
		Tree: r.Tree, Requested: r.Requested, Fetched: r.Fetched,
		Coverage: r.Coverage, Outcome: r.Outcome, Limits: limits, PolicySHA256: policy,
	}
	if !validSourceSnapshot(p) {
		return SourceSnapshot{}
	}
	digest, err := snapshotPayloadDigest(p)
	if err != nil {
		return SourceSnapshot{}
	}
	raw, err := json.Marshal(snapshotEnvelope{Payload: p, SHA256: digest})
	if err != nil || len(raw) > maxSourceSnapshotBytes {
		return SourceSnapshot{}
	}
	return SourceSnapshot{string(raw)}
}

// DecodeSourceSnapshot validates persisted observations against the caller's
// expected identity and policy. Storage integrity and current visibility remain
// the caller's responsibility; this function neither authenticates nor refreshes.
func DecodeSourceSnapshot(raw []byte, expected SourceIdentity, policy string) (SourceSnapshot, error) {
	if !boundedSourceSnapshotJSON(raw) {
		return SourceSnapshot{}, ErrSourceSnapshot
	}
	var envelope snapshotEnvelope
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&envelope) != nil {
		return SourceSnapshot{}, ErrSourceSnapshot
	}
	canonical, err := json.Marshal(envelope)
	if err != nil || !bytes.Equal(raw, canonical) {
		return SourceSnapshot{}, ErrSourceSnapshot
	}
	p := envelope.Payload
	digest, err := snapshotPayloadDigest(p)
	if err != nil || digest != envelope.SHA256 || p.identity() != expected || p.PolicySHA256 != policy || !validSourceSnapshot(p) {
		return SourceSnapshot{}, ErrSourceSnapshot
	}
	return SourceSnapshot{string(raw)}, nil
}

// The checksum binds exact acquired bytes across serialization. It detects
// accidental corruption, not deliberate changes by an attacker controlling storage.
func snapshotPayloadDigest(p snapshotPayload) (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func validSourceSnapshot(p snapshotPayload) bool {
	policy, err := SourceSnapshotPolicySHA256(p.Limits)
	if err != nil || p.Version != sourceSnapshotVersion || p.PolicySHA256 != policy || p.Outcome != OutcomeComplete || !validSnapshotRepo(p.Repo) || !githubclient.ValidCommitID(p.Commit) {
		return false
	}
	if p.CapturedAt.IsZero() || p.MetadataObservedAt.IsZero() || p.MetadataObservedAt.After(p.CapturedAt) || p.Coverage.IdentityUnverified || p.Coverage.FilesNotAcquired || p.Coverage.ContentsIncomplete || p.Coverage.AnalysisIncomplete {
		return false
	}
	if len(p.Tree.Entries) > p.Limits.MaxTreeEntries || p.Tree.MaxDepth < 0 || p.Tree.MaxDepth > p.Limits.MaxDepth || (p.Tree.DepthLimited && p.Tree.MaxDepth == 0) || len(p.Requested) > p.Limits.MaxFiles || len(p.Fetched.Files)+len(p.Fetched.Skipped) != len(p.Requested) {
		return false
	}
	if p.Tree.Request != "" && p.Tree.Request != githubclient.TreeRequestPath(p.Repo.Owner, p.Repo.Name, p.Commit) {
		return false
	}
	entries := make(map[string]githubclient.TreeEntry, len(p.Tree.Entries))
	rawSize := 0
	symlinks := false
	for _, e := range p.Tree.Entries {
		if !snapshotPath(e.Path) || e.Size < 0 || (e.SHA != "" && !githubclient.ValidCommitID(e.SHA)) {
			return false
		}
		if _, exists := entries[e.Path]; exists {
			return false
		}
		switch e.Type {
		case "blob", "tree", "commit":
		default:
			return false
		}
		switch e.Mode {
		case "", "100644", "100755", "040000", "40000", "120000", "160000":
		default:
			return false
		}
		if e.Mode != "" && ((e.Type == "tree" && e.Mode != "040000" && e.Mode != "40000") || (e.Type == "commit" && e.Mode != "160000") || (e.Type == "blob" && e.Mode != "100644" && e.Mode != "100755" && e.Mode != "120000")) {
			return false
		}
		depth := strings.Count(e.Path, "/") + 1
		if depth > p.Limits.MaxDepth || (p.Tree.MaxDepth > 0 && depth > p.Tree.MaxDepth) {
			return false
		}
		symlinks = symlinks || e.Mode == "120000"
		entries[e.Path] = e
		rawSize += len(e.Path) + len(e.SHA) + len(e.Mode)
	}
	if symlinks != p.Coverage.SymlinksExcluded {
		return false
	}
	// This snapshot records canonical source analysis, not an arbitrary subset
	// or a narrative investigation. Bind the stored order to the actual policy.
	budget := crawler.DefaultSelectionBudget()
	budget.MaxFiles = p.Limits.MaxFiles
	selected := crawler.SelectFiles(p.Tree.Entries, budget)
	if len(selected) != len(p.Requested) {
		return false
	}
	requested := make(map[string]bool, len(p.Requested))
	for index, name := range p.Requested {
		if selected[index].Path != name {
			return false
		}
		e, exists := entries[name]
		if !exists || requested[name] || e.Type != "blob" || (e.Mode != "" && e.Mode != "100644" && e.Mode != "100755") {
			return false
		}
		requested[name] = true
		rawSize += len(name)
	}
	seen := make(map[string]bool, len(p.Requested))
	consumed := 0
	for _, f := range p.Fetched.Files {
		e := entries[f.Path]
		if !requested[f.Path] || seen[f.Path] || f.Size < len(f.Content) || (!f.Truncated && f.Size != len(f.Content)) || (e.Size > 0 && e.Size != f.Size) || len(f.Content) > p.Limits.MaxFileBytes || !snapshotText(f.Content, p.Limits.MaxFileBytes) || corpus.Secretish(f.Path, f.Content) {
			return false
		}
		seen[f.Path] = true
		consumed += len(f.Content)
		rawSize += len(f.Path) + len(f.Content)
	}
	for _, f := range p.Fetched.Skipped {
		if !requested[f.Path] || seen[f.Path] || !completeSnapshotSkipReason(f.Reason) {
			return false
		}
		seen[f.Path] = true
		rawSize += len(f.Path) + len(f.Reason)
	}
	return consumed <= p.Limits.MaxTotalBytes && rawSize <= maxSourceSnapshotBytes
}

// These are the finite non-transient outcomes emitted by GetFileContents.
// Transport/provider failures (including analysis's normalized failure reason)
// make acquisition partial and cannot appear in a completed source snapshot.
func completeSnapshotSkipReason(reason string) bool {
	switch reason {
	case "file limit reached", "content budget reached", "not found", "not a file", "too large to fetch inline", "decode error":
		return true
	default:
		return false
	}
}

func snapshotText(s string, limit int) bool {
	return len(s) <= limit && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}
func snapshotPath(s string) bool {
	return s != "" && s != "." && snapshotText(s, 1024) && !strings.ContainsAny(s, "\\\r\n") && !strings.HasPrefix(s, "/") && path.Clean(s) == s && s != ".." && !strings.HasPrefix(s, "../")
}

func validSnapshotRepo(r githubclient.Repo) bool {
	if !r.Public || r.ID <= 0 || !preview.ValidIdentity(r.Owner, r.Name) || r.DefaultBranch == "" || r.Stars < 0 || len(r.Topics) > 128 || len(r.Metadata) > 8 || (r.FullName != "" && r.FullName != r.Owner+"/"+r.Name) {
		return false
	}
	for _, s := range []string{r.FullName, r.Description, r.Language, r.License, r.HTMLURL, r.DefaultBranch} {
		if !snapshotText(s, 4096) {
			return false
		}
	}
	for _, s := range r.Topics {
		if !snapshotText(s, 128) {
			return false
		}
	}
	values := map[string]string{"full_name": r.FullName, "description": r.Description, "language": r.Language, "stargazers_count": strconv.Itoa(r.Stars), "pushed_at": r.PushedAt.Format(time.RFC3339), "archived": strconv.FormatBool(r.Archived), "fork": strconv.FormatBool(r.Fork), "license.spdx_id": r.License}
	for key, f := range r.Metadata {
		value, ok := values[key]
		if !ok || !snapshotText(f.Value, 4096) {
			return false
		}
		if f.Null {
			if f.Value != "" {
				return false
			}
			continue
		}
		if f.Value != value && !(key == "license.spdx_id" && r.License == "" && f.Value == "NOASSERTION") {
			return false
		}
	}
	return true
}

// Token scanning bounds allocations before typed decoding. Canonical re-encoding
// then rejects duplicates, aliases, unknown/omitted fields and trailing data.
func boundedSourceSnapshotJSON(raw []byte) bool {
	if len(raw) == 0 || len(raw) > maxSourceSnapshotBytes || !utf8.Valid(raw) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var counts []int
	tokens := 0
	for {
		token, err := d.Token()
		if err == io.EOF {
			return len(counts) == 0 && tokens > 0
		}
		if err != nil {
			return false
		}
		tokens++
		if tokens > 160000 {
			return false
		}
		delimiter, isDelimiter := token.(json.Delim)
		if isDelimiter && (delimiter == '}' || delimiter == ']') {
			if len(counts) == 0 {
				return false
			}
			counts = counts[:len(counts)-1]
			continue
		}
		if len(counts) > 0 {
			counts[len(counts)-1]++
			if counts[len(counts)-1] > 10000 {
				return false
			}
		}
		if isDelimiter && (delimiter == '{' || delimiter == '[') {
			counts = append(counts, 0)
			if len(counts) > 16 {
				return false
			}
		}
	}
}
