package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func standaloneSource() *contributionSelectionSource {
	return &contributionSelectionSource{files: map[string]string{"go.mod": "module example.test/library\n\ngo 1.24\n", "ARCHITECTURE.md": "# Architecture\n\nThe library keeps parsing separate from transport.\n", "SETUP.md": "# Setup\n\nInstall the declared compiler before working locally.\n", "TESTING.md": "# Testing\n\nThe document recommends running the module tests.\n"}}
}

type standaloneTransport struct {
	source           *contributionSelectionSource
	missing, blocked string
	cancel           context.CancelFunc
	deadlines        []time.Time
}

func (f *standaloneTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	d, _ := r.Context().Deadline()
	f.deadlines = append(f.deadlines, d)
	if f.blocked != "" && strings.HasSuffix(r.URL.Path, "/contents/"+f.blocked) {
		f.source.calls = append(f.source.calls, r.URL.Path)
		f.source.requested = append(f.source.requested, f.blocked)
		if f.cancel != nil {
			f.cancel()
		}
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	response, err := f.source.RoundTrip(r)
	if err == nil && f.missing != "" && strings.HasSuffix(r.URL.Path, "/contents/"+f.missing) {
		response.Body.Close()
		response.StatusCode = 404
		response.Body = io.NopCloser(strings.NewReader(`{"message":"not found"}`))
	}
	return response, err
}
func TestStandaloneDocumentsActualBoundedAcquisition(t *testing.T) {
	for _, family := range []string{"ARCHITECTURE.md", "SETUP.md", "TESTING.md"} {
		for _, mode := range []string{"complete", "saturated", "missing", "partial", "total-exhausted", "refused", "api-exhausted"} {
			t.Run(family+"/"+mode, func(t *testing.T) {
				f := standaloneSource()
				for _, name := range []string{"ARCHITECTURE.md", "SETUP.md", "TESTING.md"} {
					if name != family {
						delete(f.files, name)
					}
				}
				tr := &standaloneTransport{source: f}
				limits := DefaultLimits()
				switch mode {
				case "saturated":
					saturated := newContributionSelectionSource()
					delete(saturated.files, "CONTRIBUTING.md")
					saturated.files[family] = f.files[family]
					f = saturated
					tr.source = f
				case "missing":
					tr.missing = family
				case "partial":
					f.files[family] = "A complete retained paragraph.\n\n" + strings.Repeat("More prose. ", 100)
					limits.MaxFileBytes = 64
				case "total-exhausted":
					limits.MaxTotalBytes = 16
				case "refused":
					f.files[family] = "Safe first paragraph.\n\nLater synthetic value: " + "gh" + "p_" + strings.Repeat("A", 30)
				case "api-exhausted":
					limits.MaxAPICalls = 4
				}
				s := NewPublicService(githubclient.WithHTTPClient(&http.Client{Transport: tr}), githubclient.WithMaxRetries(0))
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
				if mode != "api-exhausted" && !slices.Contains(result.Requested, family) || len(result.Requested) > limits.MaxFiles || len(f.requested) > limits.MaxFiles || len(f.calls) > limits.MaxAPICalls {
					t.Fatal("selection/API cap", result.Requested, f.requested, len(f.calls))
				}
				for _, ref := range f.refs {
					if ref != contributionProbeCommit {
						t.Fatal("unpinned read", ref)
					}
				}
				for _, d := range tr.deadlines {
					if d.IsZero() || !d.Equal(tr.deadlines[0]) {
						t.Fatal("renewed/missing acquisition deadline")
					}
				}
				count, total := 0, 0
				for _, path := range f.requested {
					if path == family {
						count++
					}
				}
				if count > 1 {
					t.Fatal("guide retried")
				}
				for _, file := range result.Fetched.Files {
					total += len(file.Content)
					if len(file.Content) > limits.MaxFileBytes {
						t.Fatal("per-file cap")
					}
				}
				if total > limits.MaxTotalBytes {
					t.Fatal("total-byte cap")
				}
				if mode == "api-exhausted" && (result.Outcome != OutcomeIdentityWithheld || len(result.Inspection.Files) != 0) {
					t.Fatal("API exhaustion retained unconfirmed identity")
				}
				section := selectionGuideSection(t, p)
				visible := mode == "complete" || mode == "saturated" || mode == "partial"
				if (len(section.Claims) == 1) != visible {
					t.Fatalf("availability %+v", section)
				}
				if visible {
					c := section.Claims[0]
					if c.Source.Ref != family || !strings.Contains(c.Limit, "not executed or verified") {
						t.Fatal("wrong attribution", c)
					}
					if mode == "partial" && (c.Excerpt != "A complete retained paragraph." || !strings.Contains(c.Limit, "partial read")) {
						t.Fatal("partial overclaim", c)
					}
				} else if section.Body != "Contribution guidance is unavailable in the inspected sources." {
					t.Fatal("unscoped absence")
				}
				snapshot, ok := result.SourceSnapshot()
				if mode == "refused" || mode == "api-exhausted" {
					if ok {
						t.Fatal("unsafe/incomplete canonical snapshot")
					}
				} else {
					if !ok {
						t.Fatal("missing bounded snapshot")
					}
					raw, _ := snapshot.Encode()
					decoded, err := DecodeSourceSnapshot(raw, snapshot.Identity(), snapshot.PolicySHA256())
					if err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(decoded.payload().Requested, result.Requested) {
						t.Fatal("snapshot selection diverged")
					}
				}
				if mode == "saturated" {
					if len(result.Requested) != 16 {
						t.Fatal("saturated cap changed")
					}
					for _, protected := range []string{"app.ts", "index.ts", "main.py", "server.js", "package.json"} {
						if !slices.Contains(result.Requested, protected) {
							t.Fatal("protected source lost", protected)
						}
					}
				}
			})
		}
	}
}

func TestStandaloneDocumentsCombinedAndNoGuideAcquisition(t *testing.T) {
	for _, present := range []bool{true, false} {
		f := standaloneSource()
		want := []string{"go.mod", "ARCHITECTURE.md", "SETUP.md", "TESTING.md"}
		if !present {
			delete(f.files, "ARCHITECTURE.md")
			delete(f.files, "SETUP.md")
			delete(f.files, "TESTING.md")
			want = []string{"go.mod"}
		}
		service := f.service()
		result, err := service.Acquire(context.Background(), "fixture", "project")
		if err != nil {
			t.Fatal(err)
		}
		p, err := service.render(context.Background(), result)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(result.Requested, want) || !reflect.DeepEqual(f.requested, want) {
			t.Fatal("unexpected bounded request set", f.requested)
		}
		section := selectionGuideSection(t, p)
		if present {
			if len(section.Claims) != 2 || section.Claims[0].Source.Ref != "ARCHITECTURE.md" || section.Claims[1].Source.Ref != "SETUP.md" {
				t.Fatal("combined family projection", section)
			}
		} else if len(section.Claims) != 0 || section.Body != "Contribution guidance is unavailable in the inspected sources." {
			t.Fatal("no-guide behavior")
		}
	}
}

func TestStandaloneDocumentsDeadlineAndCancellation(t *testing.T) {
	for _, cancelParent := range []bool{false, true} {
		t.Run(map[bool]string{false: "deadline", true: "cancel"}[cancelParent], func(t *testing.T) {
			f := standaloneSource()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tr := &standaloneTransport{source: f, blocked: "ARCHITECTURE.md"}
			if cancelParent {
				tr.cancel = cancel
			}
			service := NewPublicService(githubclient.WithHTTPClient(&http.Client{Transport: tr}), githubclient.WithMaxRetries(0))
			limits := DefaultLimits()
			limits.Timeout = 50 * time.Millisecond
			if cancelParent {
				limits.Timeout = time.Second
			}
			if err := service.UseLimits(limits); err != nil {
				t.Fatal(err)
			}
			result, err := service.Acquire(ctx, "fixture", "project")
			if cancelParent {
				if !errors.Is(err, context.Canceled) || len(result.Inspection.Files) != 0 {
					t.Fatal("cancelled result survived", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if result.Outcome == OutcomeComplete {
					t.Fatal("deadline became complete")
				}
				p, err := service.render(context.Background(), result)
				if err != nil {
					t.Fatal(err)
				}
				if len(selectionGuideSection(t, p).Claims) != 0 {
					t.Fatal("incomplete source published")
				}
			}
			if !slices.Contains(f.requested, "ARCHITECTURE.md") || len(f.requested) != 2 {
				t.Fatal("deadline/cancel did not stop at actual selected document", f.requested)
			}
		})
	}
}

func TestStandaloneDocumentsRejectLiteralPredecessorCacheAndSnapshot(t *testing.T) {
	raw, err := os.ReadFile("testdata/standalone_documents/cache_builder10.json")
	if err != nil {
		t.Fatal(err)
	}
	var old cacheEnvelope
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	if old.Entry.Version != 10 || len(old.Entry.Source) == 0 || len(selectionGuideSection(t, old.Entry.Preview).Claims) != 0 {
		t.Fatal("not frozen standalone-absent predecessor")
	}
	dir := t.TempDir()
	key := CacheKey{RepoID: 42, Owner: "fixture", Name: "project", version: 10}
	if err := os.WriteFile(filepath.Join(dir, key.file()), raw, 0600); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{old.Entry.CapturedAt.Add(time.Second)}
	cache := openTestCache(t, dir, DefaultCacheLimits(), clock)
	f := standaloneSource()
	service := f.service().UseCache(cache)
	service.afterCacheMiss = func() { clock.t = time.Now() }
	cold, err := service.Preview(context.Background(), "fixture", "project")
	if err != nil {
		t.Fatal(err)
	}
	if len(f.requested) != 4 || len(selectionGuideSection(t, cold).Claims) != 2 {
		t.Fatal("legacy cache reused", f.requested)
	}
	before := len(f.calls)
	warm, err := service.Preview(context.Background(), "fixture", "project")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cold, warm) || len(f.requested) != 4 || len(f.calls) != before+1 || f.calls[before] != "/repos/fixture/project" {
		t.Fatal("warm reuse did not retain visibility gate")
	}
	raw, err = os.ReadFile("testdata/standalone_documents/source_policy3_builder10.json")
	if err != nil {
		t.Fatal(err)
	}
	var oldSource snapshotEnvelope
	if err := json.Unmarshal(raw, &oldSource); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(oldSource.Payload.Requested, []string{"go.mod"}) {
		t.Fatal("not actual old selection")
	}
	current, err := SourceSnapshotPolicySHA256(DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if oldSource.Payload.PolicySHA256 == current {
		t.Fatal("policy unchanged")
	}
	if _, err := DecodeSourceSnapshot(raw, oldSource.Payload.identity(), oldSource.Payload.PolicySHA256); !errors.Is(err, ErrSourceSnapshot) {
		t.Fatal("old snapshot accepted", err)
	}
	oldSource.Payload.PolicySHA256 = current
	oldSource.SHA256, err = snapshotPayloadDigest(oldSource.Payload)
	if err != nil {
		t.Fatal(err)
	}
	retagged, err := json.Marshal(oldSource)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeSourceSnapshot(retagged, oldSource.Payload.identity(), current); !errors.Is(err, ErrSourceSnapshot) {
		t.Fatal("retag fabricated new selection", err)
	}
}
