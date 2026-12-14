package analysis

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type contributionSelectionSource struct {
	files                  map[string]string
	calls, requested, refs []string
	missing                bool
}

func newContributionSelectionSource() *contributionSelectionSource {
	f := &contributionSelectionSource{files: map[string]string{"package.json": `{"name":"fixture","exports":"./lib.js"}`, "CONTRIBUTING.md": "# Contributing\n\nRun npm test before submitting a patch.\n\n", "app.ts": "export const app = 1;\n", "index.ts": "export const index = 1;\n", "main.py": "print('fixture')\n", "server.js": "export const server = 1;\n"}}
	for n := 0; n < 20; n++ {
		f.files[fmt.Sprintf("packages/p%02d/package.json", n)] = fmt.Sprintf(`{"name":"p%02d","exports":"./lib.js"}`, n)
	}
	return f
}
func (f *contributionSelectionSource) RoundTrip(r *http.Request) (*http.Response, error) {
	f.calls = append(f.calls, r.URL.Path)
	response := func(status int, value any) (*http.Response, error) {
		raw, _ := json.Marshal(value)
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
	}
	switch {
	case r.URL.Path == "/repos/fixture/project":
		return response(200, map[string]any{"id": 42, "owner": map[string]string{"login": "fixture"}, "name": "project", "full_name": "fixture/project", "private": false, "default_branch": "main"})
	case r.URL.Path == "/repos/fixture/project/commits/main":
		return response(200, map[string]string{"sha": contributionProbeCommit})
	case r.URL.Path == "/repos/fixture/project/git/trees/"+contributionProbeCommit:
		f.refs = append(f.refs, contributionProbeCommit)
		names := make([]string, 0, len(f.files))
		for p := range f.files {
			names = append(names, p)
		}
		slices.Sort(names)
		var entries []any
		for _, p := range names {
			entries = append(entries, map[string]any{"path": p, "type": "blob", "mode": "100644", "size": len(f.files[p])})
		}
		return response(200, map[string]any{"tree": entries, "truncated": false})
	case strings.HasPrefix(r.URL.Path, "/repos/fixture/project/contents/"):
		p := strings.TrimPrefix(r.URL.Path, "/repos/fixture/project/contents/")
		f.requested = append(f.requested, p)
		f.refs = append(f.refs, r.URL.Query().Get("ref"))
		if f.missing && p == "CONTRIBUTING.md" {
			return response(404, map[string]string{"message": "not found"})
		}
		text, ok := f.files[p]
		if !ok {
			return nil, errors.New("unexpected fixture path")
		}
		return response(200, map[string]any{"type": "file", "encoding": "base64", "size": len(text), "content": base64.StdEncoding.EncodeToString([]byte(text))})
	default:
		return nil, errors.New("unexpected fixture request")
	}
}
func (f *contributionSelectionSource) service() *Service {
	return NewPublicService(githubclient.WithHTTPClient(&http.Client{Transport: f}), githubclient.WithMaxRetries(0))
}
func selectionGuideSection(t *testing.T, p apimodel.RepoPreview) apimodel.Section {
	t.Helper()
	for _, s := range p.Sections {
		if s.Title == "Contribution documents" {
			return s
		}
	}
	t.Fatal("missing contribution section")
	return apimodel.Section{}
}
func TestContributionReservationActualPinnedAcquisition(t *testing.T) {
	for _, mode := range []string{"complete", "missing", "clipped", "total-exhausted"} {
		t.Run(mode, func(t *testing.T) {
			f := newContributionSelectionSource()
			s := f.service()
			limits := DefaultLimits()
			switch mode {
			case "missing":
				f.missing = true
			case "clipped":
				f.files["CONTRIBUTING.md"] += strings.Repeat("Additional author paragraph. ", 50)
				limits.MaxFileBytes = 64
			case "total-exhausted":
				limits.MaxTotalBytes = 64
			}
			if err := s.UseLimits(limits); err != nil {
				t.Fatal(err)
			}
			result, err := s.Acquire(context.Background(), "fixture", "project")
			if err != nil {
				t.Fatal(err)
			}
			p, err := s.render(context.Background(), result)
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Requested) != 16 || len(f.requested) > 16 || len(f.calls) > limits.MaxAPICalls || !slices.Contains(result.Requested, "CONTRIBUTING.md") {
				t.Fatalf("file/API reservation bounds: %v/%v", result.Requested, f.requested)
			}
			for _, entry := range []string{"app.ts", "index.ts", "main.py", "server.js", "package.json"} {
				if !slices.Contains(result.Requested, entry) {
					t.Fatal("protected entry/manifest lost", entry)
				}
			}
			for _, ref := range f.refs {
				if ref != contributionProbeCommit {
					t.Fatal("unpinned acquisition", ref)
				}
			}
			total := 0
			for _, file := range result.Fetched.Files {
				total += len(file.Content)
				if len(file.Content) > limits.MaxFileBytes {
					t.Fatal("per-file budget grew")
				}
			}
			if total > limits.MaxTotalBytes {
				t.Fatal("total content budget grew")
			}
			section := selectionGuideSection(t, p)
			if mode == "missing" || mode == "total-exhausted" {
				if len(section.Claims) != 0 || section.Body != "Contribution guidance is unavailable in the inspected sources." {
					t.Fatal("unacquired guide fabricated claim", section)
				}
			} else {
				if len(section.Claims) != 1 || section.Claims[0].Source.Ref != "CONTRIBUTING.md" || section.Claims[0].Excerpt != "Run npm test before submitting a patch." || !strings.Contains(section.Claims[0].Explanation, "states:") {
					t.Fatalf("missing attributed acquired guide: %+v", section)
				}
				if mode == "clipped" && !strings.Contains(section.Claims[0].Limit, "partial read") {
					t.Fatal("clipping lost qualification")
				}
			}
			count := 0
			for _, path := range f.requested {
				if path == "CONTRIBUTING.md" {
					count++
				}
			}
			if count > 1 || mode != "total-exhausted" && count != 1 {
				t.Fatal("guide retry/acquisition count", count)
			}
			snapshot, ok := result.SourceSnapshot()
			if !ok {
				t.Fatal("bounded complete/partial-file observation not sealed")
			}
			raw, _ := snapshot.Encode()
			if _, err := DecodeSourceSnapshot(raw, snapshot.Identity(), snapshot.PolicySHA256()); err != nil {
				t.Fatal("current selector order not retained", err)
			}
		})
	}
}

// Literal pre-upgrade captures were produced by the prior selector and encoder.
// They must not be regenerated with the current policy.
func TestContributionReservationInvalidatesLiteralBuilderEightCache(t *testing.T) {
	raw, err := os.ReadFile("testdata/contribution_selection/cache_builder8.json")
	if err != nil {
		t.Fatal(err)
	}
	var old cacheEnvelope
	if err = json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	if old.Entry.Version != 8 || len(old.Entry.Source) != 0 || len(selectionGuideSection(t, old.Entry.Preview).Claims) != 0 {
		t.Fatal("not the old guide-absent cache")
	}
	dir := t.TempDir()
	oldKey := CacheKey{RepoID: 42, Owner: "fixture", Name: "project", version: 8}
	if err = os.WriteFile(filepath.Join(dir, oldKey.file()), raw, 0600); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{old.Entry.CapturedAt.Add(time.Second)}
	cache := openTestCache(t, dir, DefaultCacheLimits(), clock)
	f := newContributionSelectionSource()
	service := f.service().UseCache(cache)
	service.afterCacheMiss = func() { clock.t = time.Now() }
	cold, err := service.Preview(context.Background(), "fixture", "project")
	if err != nil {
		t.Fatal(err)
	}
	if len(f.requested) != 16 || !slices.Contains(f.requested, "CONTRIBUTING.md") || len(selectionGuideSection(t, cold).Claims) != 1 {
		t.Fatal("old builder cache replayed instead of current guide acquisition", f.requested)
	}
	before := len(f.calls)
	warm, err := service.Preview(context.Background(), "fixture", "project")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cold, warm) || len(f.calls) != before+1 || f.calls[before] != "/repos/fixture/project" || len(f.requested) != 16 {
		t.Fatal("warm reuse skipped visibility or reacquired source")
	}
}

func TestContributionReservationRejectsPriorSourcePolicy(t *testing.T) {
	raw, err := os.ReadFile("testdata/contribution_selection/source_policy2.json")
	if err != nil {
		t.Fatal(err)
	}
	var old snapshotEnvelope
	if err = json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	policy, err := SourceSnapshotPolicySHA256(DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if old.Payload.PolicySHA256 == policy {
		t.Fatal("changed selection still carries the prior source policy")
	}
	if slices.Contains(old.Payload.Requested, "CONTRIBUTING.md") {
		t.Fatal("old capture unexpectedly contains guide")
	}
	if _, err = DecodeSourceSnapshot(raw, old.Payload.identity(), old.Payload.PolicySHA256); !errors.Is(err, ErrSourceSnapshot) {
		t.Fatal("old policy snapshot accepted", err)
	}
	// A policy retag cannot make the old requested set/order a current observation.
	old.Payload.PolicySHA256 = policy
	old.SHA256, err = snapshotPayloadDigest(old.Payload)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = DecodeSourceSnapshot(raw, old.Payload.identity(), policy); !errors.Is(err, ErrSourceSnapshot) {
		t.Fatal("old requested order accepted after policy retag", err)
	}
}
