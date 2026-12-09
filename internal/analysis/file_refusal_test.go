package analysis

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/corpus"
)

func fileRefusalSource() *contributionSelectionSource {
	f := newContributionSelectionSource()
	f.files = map[string]string{"package.json": `{"name":"fixture","exports":"./lib.js"}`, "CONTRIBUTING.md": "A safe first paragraph.\n\nSynthetic later credential: " + "gh" + "p_" + strings.Repeat("A", 30) + ".\n"}
	return f
}
func assertSafeFileRefusalPreview(t *testing.T, p apimodel.RepoPreview) {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "gh"+"p_"+strings.Repeat("A", 30)) {
		t.Fatal("recognized synthetic credential serialized")
	}
	if section := selectionGuideSection(t, p); len(section.Claims) != 0 || section.Body != "Contribution guidance is unavailable in the inspected sources." {
		t.Fatal("refused guide still authorizes citation")
	}
	safe := false
	for _, section := range p.Sections {
		for _, claim := range section.Claims {
			safe = safe || claim.Source.Ref == "package.json"
		}
	}
	if !safe {
		t.Fatal("independent safe manifest lost")
	}
}
func TestFileRefusalActualAnalysisRetainsObservationButNoCanonicalSnapshot(t *testing.T) {
	f := fileRefusalSource()
	s := f.service()
	a, err := s.Acquire(context.Background(), "fixture", "project")
	if err != nil {
		t.Fatal(err)
	}
	seen := false
	for _, file := range a.Inspection.Files {
		if file.Path == "CONTRIBUTING.md" {
			seen = corpus.Secretish(file.Path, file.Content) && file.Content == f.files[file.Path]
		}
	}
	if !seen || a.Outcome != OutcomeComplete || !slices.Contains(a.Requested, "CONTRIBUTING.md") {
		t.Fatal("test did not acquire the complete sensitive file")
	}
	if _, ok := a.SourceSnapshot(); ok {
		t.Fatal("invented sanitized canonical snapshot")
	}
	p, err := s.render(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	assertSafeFileRefusalPreview(t, p)
	if len(f.requested) != 2 {
		t.Fatal("changed bounded acquisition")
	}
	for _, ref := range f.refs {
		if ref != contributionProbeCommit {
			t.Fatal("unpinned source")
		}
	}
}
func TestFileRefusalInvalidatesLiteralBuilderNinePreviewOnlyCache(t *testing.T) {
	encoded, err := os.ReadFile("testdata/file_refusal/cache_builder9.json.b64")
	if err != nil {
		t.Fatal(err)
	}
	// Base64 preserves the exact captured historical envelope bytes, including
	// a deliberately synthetic detector marker; it is not a new cache encoder.
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(encoded)))
	if err != nil {
		t.Fatal(err)
	}
	var old cacheEnvelope
	if err = json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	if old.Entry.Version != 9 || len(old.Entry.Source) != 0 || !strings.Contains(string(raw), "gh"+"p_"+strings.Repeat("A", 30)) {
		t.Fatal("not the prior unsafe preview-only envelope")
	}
	dir := t.TempDir()
	key := CacheKey{RepoID: 42, Owner: "fixture", Name: "project", version: 9}
	if err = os.WriteFile(filepath.Join(dir, key.file()), raw, 0600); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{old.Entry.CapturedAt.Add(time.Second)}
	cache := openTestCache(t, dir, DefaultCacheLimits(), clock)
	f := fileRefusalSource()
	service := f.service().UseCache(cache)
	service.afterCacheMiss = func() { clock.t = time.Now() }
	cold, err := service.Preview(context.Background(), "fixture", "project")
	if err != nil {
		t.Fatal(err)
	}
	assertSafeFileRefusalPreview(t, cold)
	if len(f.requested) != 2 {
		t.Fatal("current key reused old envelope")
	}
	before := len(f.calls)
	warm, err := service.Preview(context.Background(), "fixture", "project")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cold, warm) || len(f.calls) != before+1 || f.calls[before] != "/repos/fixture/project" || len(f.requested) != 2 {
		t.Fatal("warm safe preview failed visibility-only reuse")
	}
	// Preview-only cacheability is deliberate; no canonical source was fabricated.
	sourcePolicy, _ := SourceSnapshotPolicySHA256(DefaultLimits())
	if _, ok := service.CachedSource(42, "fixture", "project", contributionProbeCommit, sourcePolicy); ok {
		t.Fatal("unsafe source became canonical via cache")
	}
}
func TestFileRefusalRejectsLiteralP4SourcePolicy(t *testing.T) {
	raw, err := os.ReadFile("testdata/file_refusal/source_policy3_builder9.json")
	if err != nil {
		t.Fatal(err)
	}
	var old snapshotEnvelope
	if err = json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	current, err := SourceSnapshotPolicySHA256(DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if current == old.Payload.PolicySHA256 {
		t.Fatal("publication policy still equals Builder9")
	}
	if _, err = DecodeSourceSnapshot(raw, old.Payload.identity(), old.Payload.PolicySHA256); !errors.Is(err, ErrSourceSnapshot) {
		t.Fatal("old builder source accepted", err)
	}
}
