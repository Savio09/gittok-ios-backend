package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

type snapshotGitHub struct {
	finalPrivate                bool
	contentsError               error
	repo                        githubclient.Repo
	tree                        githubclient.FileTree
	fetched                     githubclient.FetchedContents
	metadataReturned, resolving time.Time
	calls                       int
}

func snapshotProvider() *snapshotGitHub {
	content := "# Project\n\nA small useful library.\n"
	return &snapshotGitHub{
		repo:    githubclient.Repo{ID: 42, Owner: "o", Name: "r", FullName: "o/r", DefaultBranch: "main", Public: true, Description: "Description", Metadata: map[string]githubclient.MetadataField{"description": {Value: "Description"}}},
		tree:    githubclient.FileTree{Entries: []githubclient.TreeEntry{{Path: "README.md", Type: "blob", Size: len(content)}}},
		fetched: githubclient.FetchedContents{Files: []githubclient.FileContent{{Path: "README.md", Content: content, Size: len(content)}}},
	}
}
func (f *snapshotGitHub) GetRepo(context.Context, string, string) (githubclient.Repo, error) {
	f.calls++
	if f.calls == 1 {
		f.metadataReturned = time.Now().UTC()
	}
	if f.finalPrivate && f.calls > 1 {
		r := f.repo
		r.Public = false
		return r, nil
	}
	return f.repo, nil
}
func (f *snapshotGitHub) ResolveRef(context.Context, string, string, string) (string, error) {
	f.resolving = time.Now().UTC()
	return strings.Repeat("a", 40), nil
}
func (f *snapshotGitHub) GetTree(context.Context, string, string, string, githubclient.TreeLimits) (githubclient.FileTree, error) {
	return f.tree, nil
}
func (f *snapshotGitHub) GetFileContents(context.Context, string, string, string, []string, githubclient.ContentLimits) (githubclient.FetchedContents, error) {
	return f.fetched, f.contentsError
}
func snapshotAcquire(t *testing.T, f *snapshotGitHub) Result {
	t.Helper()
	s := NewService(f)
	s.publicOnly = true
	result, err := s.Acquire(context.Background(), "o", "r")
	if err != nil {
		t.Fatal(err)
	}
	return result
}
func TestSourceSnapshotAcquisitionAndOwnedCopies(t *testing.T) {
	f := snapshotProvider()
	result := snapshotAcquire(t, f)
	snapshot, ok := result.SourceSnapshot()
	if !ok {
		t.Fatal("public acquisition did not seal snapshot")
	}
	if result.MetadataObservedAt.Before(f.metadataReturned) || result.MetadataObservedAt.After(f.resolving) || result.CapturedAt.Before(result.MetadataObservedAt) {
		t.Fatal("metadata timestamp is not the first response observation")
	}
	before, err := snapshot.PreviewInput()
	if err != nil {
		t.Fatal(err)
	}
	want := preview.Input{Repo: result.Repo, Inspection: result.Inspection, CapturedAt: result.CapturedAt, MetadataObservedAt: result.MetadataObservedAt, Coverage: result.Coverage}
	if !reflect.DeepEqual(before, want) {
		t.Fatalf("evidence changed: %+v", before)
	}
	raw, err := snapshot.Encode()
	if err != nil {
		t.Fatal(err)
	}
	restored, err := DecodeSourceSnapshot(raw, snapshot.Identity(), snapshot.PolicySHA256())
	if err != nil {
		t.Fatal(err)
	}
	after, _ := restored.PreviewInput()
	if !reflect.DeepEqual(before, after) {
		t.Fatal("round trip changed evidence")
	}
	result.Repo.Metadata["description"] = githubclient.MetadataField{Value: "changed"}
	result.Tree.Entries[0].Mode = "120000"
	result.Fetched.Files[0].Content = "changed"
	before.Repo.Metadata["description"] = githubclient.MetadataField{Value: "also changed"}
	before.Inspection.Files[0].Content = "changed"
	raw[0] = '!'
	original, _ := snapshot.Encode()
	again, _ := result.SourceSnapshot()
	unchanged, _ := again.Encode()
	if !bytes.Equal(original, unchanged) {
		t.Fatal("exported mutation altered private acquisition")
	}
	var envelope snapshotEnvelope
	if err := json.Unmarshal(original, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Payload.Tree.Entries[0].Mode != "" || envelope.Payload.Tree.Entries[0].SHA != "" || envelope.Payload.Tree.Request != "" {
		t.Fatal("invented original provenance")
	}
	if _, ok := (Result{Repo: f.repo}).SourceSnapshot(); ok {
		t.Fatal("caller fabricated observed snapshot")
	}
}
func TestSourceSnapshotRejectsUnsafeEvidenceWithoutFailingPreview(t *testing.T) {
	for name, content := range map[string]string{"secret": "ghp_" + strings.Repeat("A", 36), "nul": "hello\x00world", "utf8": string([]byte{0xff}), "oversize": strings.Repeat("\\", 300000)} {
		t.Run(name, func(t *testing.T) {
			f := snapshotProvider()
			f.fetched.Files[0].Content = content
			f.fetched.Files[0].Size = len(content)
			f.tree.Entries[0].Size = len(content)
			s := NewService(f)
			s.publicOnly = true
			s.limits.MaxFileBytes = 256 << 10
			if name == "oversize" {
				f.fetched.Files[0].Content = strings.Repeat("\\", 200000)
				f.fetched.Files[0].Size = 200000
				f.tree.Entries[0].Size = 200000
				f.tree.Entries = append(f.tree.Entries, githubclient.TreeEntry{Path: "package.json", Type: "blob", Size: 200000})
				f.fetched.Files = append(f.fetched.Files, githubclient.FileContent{Path: "package.json", Content: strings.Repeat("\\", 200000), Size: 200000})
			}
			result, err := s.Acquire(context.Background(), "o", "r")
			if err != nil {
				t.Fatal(err)
			}
			if name == "oversize" && (len(result.Requested) != 2 || result.Outcome != OutcomeComplete) {
				t.Fatal("oversize fixture did not complete two-file acquisition")
			}
			if _, ok := result.SourceSnapshot(); ok {
				t.Fatal("unsafe/oversize snapshot retained")
			}
			if _, err := s.render(context.Background(), result); err != nil {
				t.Fatal("snapshot rejection failed ordinary preview", err)
			}
		})
	}
}
func TestSourceSnapshotStrictDecode(t *testing.T) {
	snapshot, ok := snapshotAcquire(t, snapshotProvider()).SourceSnapshot()
	if !ok {
		t.Fatal("missing snapshot")
	}
	raw, _ := snapshot.Encode()
	for name, edit := range map[string]func([]byte) []byte{
		"duplicate": func(b []byte) []byte { return append([]byte(`{"sha256":"",`), b[1:]...) },
		"alias":     func(b []byte) []byte { return bytes.Replace(b, []byte(`"version":`), []byte(`"Version":`), 1) },
		"missing":   func(b []byte) []byte { return bytes.Replace(b, []byte(`"version":1,`), nil, 1) },
		"surrogate": func(b []byte) []byte {
			return bytes.Replace(b, []byte(`"Description":"Description"`), []byte(`"Description":"\ud800"`), 1)
		},
		"unknown":    func(b []byte) []byte { return append([]byte(`{"unknown":1,`), b[1:]...) },
		"whitespace": func(b []byte) []byte { return append([]byte(" "), b...) },
		"trailing":   func(b []byte) []byte { return append(b, []byte("{}")...) },
		"deep":       func([]byte) []byte { return []byte(strings.Repeat("[", 17) + strings.Repeat("]", 17)) },
		"collection": func([]byte) []byte { return []byte("[" + strings.Repeat("0,", 10000) + "0]") },
		"size":       func([]byte) []byte { return bytes.Repeat([]byte(" "), (512<<10)+1) },
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := DecodeSourceSnapshot(edit(append([]byte(nil), raw...)), snapshot.Identity(), snapshot.PolicySHA256()); !errors.Is(err, ErrSourceSnapshot) {
				t.Fatal("accepted malformed snapshot", err)
			}
		})
	}
	for name, edit := range map[string]func(*snapshotPayload){
		"private": func(p *snapshotPayload) { p.Repo.Public = false }, "commit": func(p *snapshotPayload) { p.Commit = "main" },
		"policy": func(p *snapshotPayload) { p.PolicySHA256 = strings.Repeat("0", 64) }, "size": func(p *snapshotPayload) { p.Fetched.Files[0].Size = 1 },
		"symlink": func(p *snapshotPayload) { p.Tree.Entries[0].Mode = "120000" }, "unrequested": func(p *snapshotPayload) { p.Requested = nil },
		"secret": func(p *snapshotPayload) {
			p.Fetched.Files[0].Content = "ghp_" + strings.Repeat("A", 36)
			p.Fetched.Files[0].Size = len(p.Fetched.Files[0].Content)
			p.Tree.Entries[0].Size = p.Fetched.Files[0].Size
		},
		"time": func(p *snapshotPayload) { p.MetadataObservedAt = p.CapturedAt.Add(time.Second) }, "outcome": func(p *snapshotPayload) { p.Outcome = OutcomePartial },
	} {
		t.Run(name, func(t *testing.T) {
			var envelope snapshotEnvelope
			_ = json.Unmarshal(raw, &envelope)
			edit(&envelope.Payload)
			// Resealing invalid evidence must not bypass semantic validation.
			envelope.SHA256, _ = snapshotPayloadDigest(envelope.Payload)
			changed, _ := json.Marshal(envelope)
			if _, err := DecodeSourceSnapshot(changed, snapshot.Identity(), snapshot.PolicySHA256()); err == nil {
				t.Fatal("accepted invalid provenance")
			}
		})
	}
	for _, id := range []SourceIdentity{{RepoID: 99, Owner: "o", Name: "r", Commit: strings.Repeat("a", 40)}, {RepoID: 42, Owner: "o", Name: "other", Commit: strings.Repeat("a", 40)}, {RepoID: 42, Owner: "o", Name: "r", Commit: strings.Repeat("b", 40)}} {
		if _, err := DecodeSourceSnapshot(raw, id, snapshot.PolicySHA256()); err == nil {
			t.Fatal("accepted identity mismatch")
		}
	}
	if _, err := DecodeSourceSnapshot(raw, snapshot.Identity(), strings.Repeat("0", 64)); err == nil {
		t.Fatal("accepted expected-policy mismatch")
	}
	if _, err := (SourceSnapshot{}).Encode(); err == nil {
		t.Fatal("encoded empty snapshot")
	}
}

func TestSourceSnapshotRequiresVerifiedPublicAcquisition(t *testing.T) {
	for _, publicOnly := range []bool{false, true} {
		f := snapshotProvider()
		f.finalPrivate = true
		service := NewService(f)
		service.publicOnly = publicOnly
		result, err := service.Acquire(context.Background(), "o", "r")
		if err != nil {
			t.Fatal(err)
		}
		if f.calls != 2 {
			t.Fatal("fixture did not perform final verification")
		}
		if _, ok := result.SourceSnapshot(); ok {
			t.Fatal("final private observation minted snapshot")
		}
		if !publicOnly && result.Outcome != OutcomeComplete {
			t.Fatal("generic acquisition behavior changed")
		}
	}
	f := snapshotProvider()
	f.contentsError = errors.New("interrupted contents")
	result := snapshotAcquire(t, f)
	if result.Outcome != OutcomePartial {
		t.Fatal("partial fixture unexpectedly complete")
	}
	if _, ok := result.SourceSnapshot(); ok {
		t.Fatal("partial acquisition minted complete snapshot")
	}
}

func TestSourceSnapshotRetainsBoundedCoverage(t *testing.T) {
	f := snapshotProvider()
	f.tree.Truncated = true
	f.tree.DepthLimited = true
	f.tree.MaxDepth = 2
	f.tree.Request = githubclient.TreeRequestPath("o", "r", strings.Repeat("a", 40))
	f.tree.Entries[0].Mode = "100644"
	f.tree.Entries[0].SHA = strings.Repeat("b", 40)
	f.tree.Entries[0].Size = 1000
	f.fetched.Files[0].Size = 1000
	f.fetched.Files[0].Truncated = true
	f.tree.Entries = append(f.tree.Entries, githubclient.TreeEntry{Path: "package.json", Type: "blob", Mode: "100644"}, githubclient.TreeEntry{Path: "link", Type: "blob", Mode: "120000"})
	f.fetched.Skipped = []githubclient.SkippedFile{{Path: "package.json", Reason: "content budget reached"}}
	result := snapshotAcquire(t, f)
	snapshot, ok := result.SourceSnapshot()
	if !ok {
		t.Fatal("bounded acquisition lost snapshot")
	}
	input, err := snapshot.PreviewInput()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(input.Inspection, result.Inspection) || !input.Coverage.SymlinksExcluded || !input.Inspection.Files[0].Truncated {
		t.Fatal("coverage widened or provenance changed")
	}
	if len(input.Inspection.Unavailable) != 1 || input.Inspection.Unavailable[0].Path != "package.json" {
		t.Fatal("lost unavailable evidence")
	}
}

func TestSourceSnapshotPolicyBindsLimits(t *testing.T) {
	original, _ := SourceSnapshotPolicySHA256(DefaultLimits())
	changed := DefaultLimits()
	changed.MaxFiles++
	other, _ := SourceSnapshotPolicySHA256(changed)
	if original == other {
		t.Fatal("changed acquisition limits retained compatibility")
	}
	if _, err := SourceSnapshotPolicySHA256(Limits{}); err == nil {
		t.Fatal("unbounded limits acquired identity")
	}
}

func TestSourceSnapshotRejectsCorruptedRetainedSource(t *testing.T) {
	snapshot, ok := snapshotAcquire(t, snapshotProvider()).SourceSnapshot()
	if !ok {
		t.Fatal("missing snapshot")
	}
	raw, _ := snapshot.Encode()
	changed := bytes.Replace(raw, []byte("small"), []byte("false"), 1)
	if len(changed) != len(raw) || bytes.Equal(changed, raw) {
		t.Fatal("fixture did not make a same-length source edit")
	}
	if _, err := DecodeSourceSnapshot(changed, snapshot.Identity(), snapshot.PolicySHA256()); err == nil {
		t.Fatal("same-length serialized source corruption retained acquired trust")
	}
}

func TestSourceSnapshotRejectsAcquisitionPolicyContradictions(t *testing.T) {
	snapshot, ok := snapshotAcquire(t, snapshotProvider()).SourceSnapshot()
	if !ok {
		t.Fatal("missing snapshot")
	}
	raw, _ := snapshot.Encode()
	for name, edit := range map[string]func(*snapshotPayload){
		"omitted_selection": func(p *snapshotPayload) { p.Requested = nil; p.Fetched = githubclient.FetchedContents{} },
		"normalized_transient": func(p *snapshotPayload) {
			p.Fetched = githubclient.FetchedContents{Skipped: []githubclient.SkippedFile{{Path: "README.md", Reason: "GitHub acquisition failed"}}}
		},
		"raw_transient": func(p *snapshotPayload) {
			p.Fetched = githubclient.FetchedContents{Skipped: []githubclient.SkippedFile{{Path: "README.md", Reason: "fetch error: connection reset"}}}
		},
		"unknown_reason": func(p *snapshotPayload) {
			p.Fetched = githubclient.FetchedContents{Skipped: []githubclient.SkippedFile{{Path: "README.md", Reason: "future unknown failure"}}}
		},
		"zero_tree_scope_depth": func(p *snapshotPayload) {
			p.Tree.Entries = append(p.Tree.Entries, githubclient.TreeEntry{Path: strings.Repeat("dir/", p.Limits.MaxDepth) + "unselected.bin", Type: "blob"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			var envelope snapshotEnvelope
			if err := json.Unmarshal(raw, &envelope); err != nil {
				t.Fatal(err)
			}
			edit(&envelope.Payload)
			envelope.SHA256, _ = snapshotPayloadDigest(envelope.Payload)
			changed, _ := json.Marshal(envelope)
			if _, err := DecodeSourceSnapshot(changed, snapshot.Identity(), snapshot.PolicySHA256()); err == nil {
				t.Fatal("accepted policy contradiction after resealing")
			}
		})
	}
}

func TestSourceSnapshotRejectsReorderedCanonicalSelection(t *testing.T) {
	f := snapshotProvider()
	f.tree.Entries = append(f.tree.Entries, githubclient.TreeEntry{Path: "package.json", Type: "blob", Size: 2})
	f.fetched.Files = append(f.fetched.Files, githubclient.FileContent{Path: "package.json", Content: "{}", Size: 2})
	snapshot, ok := snapshotAcquire(t, f).SourceSnapshot()
	if !ok {
		t.Fatal("missing two-file snapshot")
	}
	raw, _ := snapshot.Encode()
	var envelope snapshotEnvelope
	_ = json.Unmarshal(raw, &envelope)
	envelope.Payload.Requested[0], envelope.Payload.Requested[1] = envelope.Payload.Requested[1], envelope.Payload.Requested[0]
	envelope.SHA256, _ = snapshotPayloadDigest(envelope.Payload)
	changed, _ := json.Marshal(envelope)
	if _, err := DecodeSourceSnapshot(changed, snapshot.Identity(), snapshot.PolicySHA256()); err == nil {
		t.Fatal("accepted reordered canonical selection")
	}
}

func TestSourceSnapshotRetainsCompletedBoundedSkipOutcomes(t *testing.T) {
	for _, reason := range []string{"file limit reached", "content budget reached", "not found", "not a file", "too large to fetch inline", "decode error"} {
		t.Run(reason, func(t *testing.T) {
			f := snapshotProvider()
			f.fetched = githubclient.FetchedContents{Skipped: []githubclient.SkippedFile{{Path: "README.md", Reason: reason}}}
			snapshot, ok := snapshotAcquire(t, f).SourceSnapshot()
			if !ok {
				t.Fatal("non-transient skip lost snapshot")
			}
			raw, _ := snapshot.Encode()
			restored, err := DecodeSourceSnapshot(raw, snapshot.Identity(), snapshot.PolicySHA256())
			if err != nil {
				t.Fatal(err)
			}
			input, _ := restored.PreviewInput()
			if len(input.Inspection.Files) != 0 || len(input.Inspection.Unavailable) != 1 || input.Inspection.Unavailable[0].Reason != reason {
				t.Fatal("skip was lost or upgraded to read evidence")
			}
		})
	}
}

func TestSourceSnapshotFreezingEnforcesPolicyDepth(t *testing.T) {
	f := snapshotProvider()
	f.tree.Entries = append(f.tree.Entries, githubclient.TreeEntry{Path: strings.Repeat("dir/", DefaultLimits().MaxDepth) + "unselected.bin", Type: "blob"})
	result := snapshotAcquire(t, f)
	if result.Outcome != OutcomeComplete || len(result.Inspection.Paths) != 2 {
		t.Fatal("ordinary acquisition changed")
	}
	if _, ok := result.SourceSnapshot(); ok {
		t.Fatal("acquisition froze over-depth policy evidence")
	}
}

func TestSourceSnapshotSelectionUsesRecordedFileLimit(t *testing.T) {
	f := snapshotProvider()
	f.tree.Entries = append(f.tree.Entries, githubclient.TreeEntry{Path: "package.json", Type: "blob", Size: 2})
	f.fetched = githubclient.FetchedContents{Files: []githubclient.FileContent{{Path: "package.json", Content: "{}", Size: 2}}}
	service := NewService(f)
	service.publicOnly = true
	service.limits.MaxFiles = 1
	result, err := service.Acquire(context.Background(), "o", "r")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, ok := result.SourceSnapshot()
	if !ok {
		t.Fatal("recorded smaller canonical selection rejected")
	}
	input, _ := snapshot.PreviewInput()
	if len(input.Inspection.Files) != 1 || input.Inspection.Files[0].Path != "package.json" || len(result.Requested) != 1 {
		t.Fatal("unexpected one-file evidence")
	}
	raw, _ := snapshot.Encode()
	if _, err := DecodeSourceSnapshot(raw, snapshot.Identity(), snapshot.PolicySHA256()); err != nil {
		t.Fatal(err)
	}
}
