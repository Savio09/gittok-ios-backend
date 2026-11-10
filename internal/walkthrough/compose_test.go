package walkthrough

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

// Transport exercises the actual anonymous public acquisition path without
// opening a socket. No model or external provider participates in these tests.
type composeTransport struct {
	g      *investigationFake
	calls  int
	commit string
}

func (f *composeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.calls++
	var value any
	status := 200
	prefix := "/repos/" + f.g.repo.Owner + "/" + f.g.repo.Name
	switch {
	case r.URL.Path == prefix:
		repo := f.g.repo
		value = map[string]any{"id": repo.ID, "owner": map[string]string{"login": repo.Owner}, "name": repo.Name, "full_name": repo.FullName, "private": false, "default_branch": repo.DefaultBranch, "description": repo.Description, "language": repo.Language, "stargazers_count": repo.Stars, "license": map[string]string{"spdx_id": repo.License}, "pushed_at": repo.PushedAt.Format(time.RFC3339), "archived": false, "fork": false}
	case r.URL.Path == prefix+"/commits/main":
		value = map[string]string{"sha": f.commit}
	case r.URL.Path == prefix+"/git/trees/"+f.commit:
		var entries []map[string]any
		for _, entry := range f.g.entries {
			entries = append(entries, map[string]any{"path": entry.Path, "type": entry.Type, "mode": entry.Mode, "size": entry.Size, "sha": entry.SHA})
		}
		value = map[string]any{"tree": entries, "truncated": false}
	case strings.HasPrefix(r.URL.Path, prefix+"/contents/"):
		if r.URL.Query().Get("ref") != f.commit {
			return nil, fmt.Errorf("fixture received unpinned read")
		}
		content, found := f.g.files[strings.TrimPrefix(r.URL.Path, prefix+"/contents/")]
		if !found {
			status = 404
			value = map[string]string{"message": "not found"}
		} else {
			value = map[string]any{"type": "file", "encoding": "base64", "size": len(content), "content": base64.StdEncoding.EncodeToString([]byte(content))}
		}
	default:
		return nil, fmt.Errorf("unexpected fixture request %s", r.URL.Path)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data)), Request: r}, nil
}
func composeRepository() *investigationFake {
	g := &investigationFake{repo: githubclient.Repo{ID: 12, Owner: "owner", Name: "project", FullName: "owner/project", Public: true, DefaultBranch: "main", Description: "A source description", Language: "TypeScript", Stars: 42, License: "MIT", PushedAt: time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)}, files: map[string]string{
		"package.json": `{"private":true,"dependencies":{"react":"19"},"scripts":{"dev":"vite","test":"vitest"}}`,
		"README.md":    "# Project\n\nTransforms input in a browser.\n", "CONTRIBUTING.md": "# Contributing\n\nRead the tests.\n", "Dockerfile": "FROM node:20\n", "Makefile": "check:\n\tnpm test\n", "tsconfig.json": "{}", "vite.config.ts": "export default {};\n", "next.config.js": "module.exports = {};\n", "webpack.config.js": "module.exports = {};\n", "rollup.config.js": "export default {};\n", "babel.config.js": "module.exports = {};\n", "tailwind.config.js": "module.exports = {};\n", "app.json": "{}", ".github/workflows/check.yml": "name: check\n", "src/index.ts": "export const start = 1;\n", "src/extra.ts": "export const extra = 2;\n", "index.html": "<div id=\"root\"></div>\n",
	}}
	g.repo.Metadata = map[string]githubclient.MetadataField{"description": {Value: g.repo.Description}, "language": {Value: g.repo.Language}, "stargazers_count": {Value: "42"}, "license.spdx_id": {Value: "MIT"}, "pushed_at": {Value: g.repo.PushedAt.Format(time.RFC3339)}}
	for name, content := range g.files {
		g.entries = append(g.entries, githubclient.TreeEntry{Path: name, Type: "blob", Mode: "100644", SHA: strings.Repeat("b", 40), Size: len(content)})
	}
	sort.Slice(g.entries, func(i, j int) bool { return g.entries[i].Path < g.entries[j].Path })
	// The non-transient missing config supplies honest body-only coverage.
	delete(g.files, "babel.config.js")
	return g
}
func acquireComposeSource(t *testing.T, g *investigationFake, commit string) (analysis.SourceSnapshot, *composeTransport) {
	t.Helper()
	transport := &composeTransport{g: g, commit: commit}
	service := analysis.NewPublicService(githubclient.WithHTTPClient(&http.Client{Transport: transport}), githubclient.WithMaxRetries(0))
	result, err := service.Acquire(context.Background(), g.repo.Owner, g.repo.Name)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Requested) != 16 {
		t.Fatalf("wanted actual 16-file selection, got %d", len(result.Requested))
	}
	snapshot, ok := result.SourceSnapshot()
	if !ok {
		t.Fatal("public acquisition did not retain source")
	}
	return snapshot, transport
}
func acceptComposeBundle(t *testing.T, b Bundle, scenes int) Accepted {
	t.Helper()
	_, d, r := artifactInputsFixture()
	file := b.Files[0]
	quote := strings.Split(file.Content, "\n")[0]
	for i := range d.Statements {
		d.Statements[i].Sources = []Citation{{FileID: file.ID, StartLine: 1, EndLine: 1, Quote: quote}}
	}
	for i := 1; i < scenes; i++ {
		d.Scenes = append(d.Scenes, Scene{ID: fmt.Sprintf("scene-%d", i), Role: "purpose", StatementIDs: []string{"purpose"}})
	}
	accepted, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	return accepted
}
func composeFixture(t *testing.T, scenes int) (Accepted, analysis.SourceSnapshot, *composeTransport, *investigationFake) {
	t.Helper()
	g := composeRepository()
	source, transport := acquireComposeSource(t, g, strings.Repeat("a", 40))
	inv, err := BeginInvestigation(context.Background(), g, g.repo.Owner, g.repo.Name, analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer inv.Close()
	if err := inv.Seed(); err != nil {
		t.Fatal(err)
	}
	if err := inv.Verify(); err != nil {
		t.Fatal(err)
	}
	bundle := inv.Snapshot()
	if len(bundle.Files) != 6 {
		t.Fatalf("wanted real six-file seed, got %d", len(bundle.Files))
	}
	return acceptComposeBundle(t, bundle, scenes), source, transport, g
}
func TestComposeRetainsCanonicalSourceAndAcceptedScenes(t *testing.T) {
	for _, count := range []int{1, 3, 7} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			accepted, source, transport, g := composeFixture(t, count)
			input, _ := source.PreviewInput()
			expected := preview.Build(input)
			if expected.Kind != apimodel.KindFrontend {
				t.Fatalf("source fixture did not establish frontend: %s", expected.Kind)
			}
			requests, reads, metadata := transport.calls, len(g.reads), g.metadata
			storyID := accepted.ID()
			scenes := accepted.Sections()
			got, disposition := composePreview(accepted, &source)
			if disposition != compositionMatchedSource || got.SourceContext == nil || got.SourceContext.Scope != apimodel.SourceScopeSelected {
				t.Fatal("canonical context not selected")
			}
			if !reflect.DeepEqual(got.Sections, scenes) || accepted.ID() != storyID || len(got.Sections) != count {
				t.Fatal("accepted narrative identity/order/count changed")
			}
			if got.Kind != expected.Kind || got.KindEvidenceStatus != expected.KindEvidenceStatus || got.GitHubID != expected.GitHubID || got.Language != expected.Language || got.License != expected.License || !reflect.DeepEqual(got.Metrics, expected.Metrics) || !reflect.DeepEqual(got.SourceContext.Sections, expected.Sections) {
				t.Fatal("source facts or their order/proofs changed")
			}
			if got.SourceContext.CapturedAt == nil || !got.SourceContext.CapturedAt.Equal(input.CapturedAt) || got.SourceContext.MetadataObservedAt == nil || !got.SourceContext.MetadataObservedAt.Equal(input.MetadataObservedAt) || got.SourceContext.Commit != accepted.Identity().Commit {
				t.Fatal("observation provenance changed")
			}
			setup, coverage := false, false
			for _, section := range got.SourceContext.Sections {
				setup = setup || section.Kind == apimodel.SectionSetup
				coverage = coverage || (section.Kind == apimodel.SectionDecision && section.Body != "" && len(section.Claims) == 0)
				if section.EvidenceMode != apimodel.NotExecuted {
					t.Fatal("context upgraded execution")
				}
			}
			if !setup || !coverage || got.EvidenceMode != apimodel.NotExecuted {
				t.Fatal("setup or body-only coverage lost")
			}
			again, _ := composePreview(accepted, &source)
			if !reflect.DeepEqual(again, got) || requests != transport.calls || reads != len(g.reads) || metadata != g.metadata {
				t.Fatal("composition is not pure")
			}
		})
	}
}
func TestComposeLimitedAndMetadataFallback(t *testing.T) {
	accepted, _, _, _ := composeFixture(t, 2)
	got, disposition := composePreview(accepted, nil)
	if disposition != compositionLimitedStorySource || got.SourceContext == nil || got.SourceContext.Scope != apimodel.SourceScopeStory {
		t.Fatal("verified capsule did not provide limited context")
	}
	if !strings.Contains(got.SourceContext.Sections[len(got.SourceContext.Sections)-1].Body, "limited to the sources inspected") {
		t.Fatal("six-file scope not disclosed")
	}
	for name, change := range map[string]func(*Accepted){"missing": func(a *Accepted) { a.capsule = nil }, "unverified": func(a *Accepted) { a.capsule.inputs.Bundle.provenance.Verified = false }, "seal": func(a *Accepted) { a.capsule.inputs.Bundle.Files[0].Content = "mutated" }, "future": func(a *Accepted) { a.capsule.inputs.Bundle.provenance.CapturedAt = a.capsule.acceptedAt.Add(time.Hour) }} {
		t.Run(name, func(t *testing.T) {
			copy := accepted
			capsule := *accepted.capsule
			capsule.inputs = copyAcceptanceInputs(capsule.inputs.Bundle, capsule.inputs.Draft, capsule.inputs.Review)
			copy.capsule = &capsule
			change(&copy)
			fallback, state := composePreview(copy, nil)
			if state != compositionMetadataOnly || fallback.SourceContext == nil || fallback.SourceContext.Scope != apimodel.SourceScopeMetadata || fallback.GitHubID != accepted.Identity().RepoID || fallback.KindEvidenceStatus != apimodel.EvidenceUnknown || len(fallback.Metrics) != 0 || fallback.Language != "" || fallback.SourceContext.CapturedAt != nil || fallback.SourceContext.MetadataObservedAt != nil {
				t.Fatal("invalid provenance contributed metadata or analysis")
			}
			if !reflect.DeepEqual(fallback.Sections, accepted.Sections()) {
				t.Fatal("fallback changed accepted story")
			}
		})
	}
	zero, _ := composePreview(Accepted{}, nil)
	if !reflect.DeepEqual(zero, apimodel.RepoPreview{}) {
		t.Fatal("zero Accepted rendered a story")
	}
}

func TestComposeRejectsUnrelatedZeroAndFutureSnapshots(t *testing.T) {
	for _, change := range []string{"numeric ID", "owner", "name", "commit", "zero", "future"} {
		t.Run(change, func(t *testing.T) {
			other := composeRepository()
			commit := strings.Repeat("a", 40)
			switch change {
			case "numeric ID":
				other.repo.ID++
			case "owner":
				other.repo.Owner = "different"
			case "name":
				other.repo.Name = "different"
			case "commit":
				commit = strings.Repeat("c", 40)
			}
			other.repo.FullName = other.repo.Owner + "/" + other.repo.Name
			source, _ := acquireComposeSource(t, other, commit)
			accepted, _, _, _ := composeFixture(t, 3)
			if change == "zero" {
				source = analysis.SourceSnapshot{}
			}
			if change == "future" {
				source, _ = acquireComposeSource(t, composeRepository(), commit)
			}
			expected, _ := composePreview(accepted, nil)
			got, state := composePreview(accepted, &source)
			if state != compositionLimitedStorySource || !reflect.DeepEqual(got, expected) {
				t.Fatal("unusable snapshot contributed facts or metadata")
			}
		})
	}
}

type composeScopedRepository struct{ *investigationFake }

func (g composeScopedRepository) GetTree(ctx context.Context, owner, name, ref string, limits githubclient.TreeLimits) (githubclient.FileTree, error) {
	tree, err := g.investigationFake.GetTree(ctx, owner, name, ref, limits)
	tree.DepthLimited, tree.Truncated, tree.MaxDepth = true, true, limits.MaxDepth
	tree.Request = githubclient.TreeRequestPath(owner, name, ref)
	return tree, err
}
func TestComposeLimitedAdapterRetainsAcquisitionEvidence(t *testing.T) {
	g := composeRepository()
	limits := analysis.DefaultLimits()
	g.files["README.md"] = "# Project\n" + strings.Repeat("A source paragraph.\n", limits.MaxFileBytes/10)
	for i := range g.entries {
		if g.entries[i].Path == "README.md" {
			g.entries[i].Size = len(g.files["README.md"])
			g.entries[i].Mode = "100755"
		}
		if g.entries[i].Path == "package.json" {
			g.entries[i].Mode = ""
			g.entries[i].SHA = ""
		}
	}
	g.entries = append(g.entries, githubclient.TreeEntry{Path: "linked.go", Type: "blob", Mode: "120000", Size: 12})
	inv, err := BeginInvestigation(context.Background(), composeScopedRepository{g}, g.repo.Owner, g.repo.Name, limits)
	if err != nil {
		t.Fatal(err)
	}
	defer inv.Close()
	if _, err := inv.Read("README.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := inv.Read("package.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := inv.Read("babel.config.js"); err == nil {
		t.Fatal("missing fixture unexpectedly readable")
	}
	if err := inv.Verify(); err != nil {
		t.Fatal(err)
	}
	bundle := inv.Snapshot()
	accepted := acceptComposeBundle(t, bundle, 1)
	original, _ := json.Marshal(accepted.capsule.inputs.Bundle.provenance)
	input, err := sourceFromAccepted(accepted)
	if err != nil {
		t.Fatal(err)
	}
	if !input.Coverage.ContentsIncomplete || !input.Coverage.SymlinksExcluded || !input.Inspection.Scope.Truncated || !input.Inspection.Scope.DepthLimited || input.Inspection.Scope.MaxDepth != limits.MaxDepth || input.Inspection.TreeRequest != bundle.provenance.Tree.Request {
		t.Fatal("listing scope or acquisition gaps lost")
	}
	if !input.CapturedAt.Equal(bundle.CapturedAt) || !input.MetadataObservedAt.Equal(bundle.provenance.MetadataObservedAt) {
		t.Fatal("original observation time changed")
	}
	found := false
	for _, f := range input.Inspection.Files {
		if f.Path == "README.md" {
			found = true
			if !f.Truncated || f.Size != len(g.files[f.Path]) || len(f.Content) != limits.MaxFileBytes {
				t.Fatal("original size or clipping changed")
			}
		}
		if f.Path == "linked.go" {
			t.Fatal("symlink acquired as regular file")
		}
	}
	if !found || len(input.Inspection.Unavailable) != 1 || input.Inspection.Unavailable[0].Path != "babel.config.js" {
		t.Fatal("retained or unavailable paths lost")
	}
	got, state := composePreview(accepted, nil)
	if state != compositionLimitedStorySource || got.Kind != apimodel.KindFrontend {
		t.Fatal("limited verified positive evidence discarded")
	}
	input.Inspection.Files[0].Content = "mutated"
	input.Inspection.Paths[0] = "mutated"
	input.Repo.Metadata["language"] = githubclient.MetadataField{Value: "mutated"}
	after, _ := json.Marshal(accepted.capsule.inputs.Bundle.provenance)
	if !bytes.Equal(original, after) {
		t.Fatal("adapter changed original modes, sizes or metadata")
	}
	again, _ := composePreview(accepted, nil)
	if !reflect.DeepEqual(got, again) {
		t.Fatal("limited input aliases accepted source")
	}
}

func TestComposeOutputsOwnAllMutableFields(t *testing.T) {
	accepted, source, _, _ := composeFixture(t, 3)
	sealed, _ := source.Encode()
	for _, snapshot := range []*analysis.SourceSnapshot{&source, nil} {
		expected, _ := composePreview(accepted, snapshot)
		output, _ := composePreview(accepted, snapshot)
		*output.SourceContext.CapturedAt = time.Time{}
		*output.SourceContext.MetadataObservedAt = time.Time{}
		for i := range output.SourceContext.Sections {
			output.SourceContext.Sections[i].Body = "changed"
			for j := range output.SourceContext.Sections[i].Claims {
				output.SourceContext.Sections[i].Claims[j].Label = "changed"
			}
		}
		output.Sections[0].Body = "changed"
		if output.Sections[0].Storyboard != nil {
			output.Sections[0].Storyboard.Beats[0].ID = "changed"
		}
		again, _ := composePreview(accepted, snapshot)
		if !reflect.DeepEqual(again, expected) {
			t.Fatal("composition output aliases original evidence or scenes")
		}
	}
	after, _ := source.Encode()
	if !bytes.Equal(sealed, after) {
		t.Fatal("composition changed sealed source")
	}
}
