package walkthrough

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type frozenOtherCommit struct{ PublicGitHub }

func (s frozenOtherCommit) ResolveRef(context.Context, string, string, string) (string, error) {
	return strings.Repeat("b", 40), nil
}

type frozenPartialSource struct{ *investigationFake }

func (s frozenPartialSource) GetFileContents(ctx context.Context, o, n, ref string, paths []string, l githubclient.ContentLimits) (githubclient.FetchedContents, error) {
	if len(paths) == 1 && paths[0] == "package.json" {
		return githubclient.FetchedContents{Skipped: []githubclient.SkippedFile{{Path: paths[0], Reason: "fixture omitted file"}}}, nil
	}
	return s.investigationFake.GetFileContents(ctx, o, n, ref, paths, l)
}

type frozenHTTPFixture struct {
	owner      *offlineAdmissionOwner
	server     *httptest.Server
	cfg        offlineWorkerConfig
	github     PublicGitHub
	paid       atomic.Int64
	ready      Job
	body       []byte
	snapshot   analysis.SourceSnapshot
	cache      *analysis.Service
	cacheClock atomic.Int64
	cacheDir   string
	firstPaid  func()
}

// The exported-by-overlay fixture uses actual analysis Preview/cache acquisition,
// owned worker/fake paid transport, durable artifact, and real receipt HTTP.
func openFrozenHTTPFixture(t *testing.T, selected, partial bool, configure ...func(*frozenHTTPFixture)) *frozenHTTPFixture {
	t.Helper()
	f := &frozenHTTPFixture{}
	g := composeRepository()
	transport := &composeTransport{g: g, commit: strings.Repeat("a", 40)}
	f.cache = analysis.NewPublicService(githubclient.WithHTTPClient(&http.Client{Transport: transport}), githubclient.WithMaxRetries(0))
	policy, err := analysis.SourceSnapshotPolicySHA256(analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	f.cacheDir = filepath.Join(t.TempDir(), "source-cache")
	cache, err := analysis.OpenPreviewCache(f.cacheDir, analysis.DefaultCacheLimits(), func() time.Time { return time.Now().Add(time.Duration(f.cacheClock.Load())) })
	if err != nil {
		t.Fatal(err)
	}
	f.cache.UseCache(cache)
	if selected {
		mux := http.NewServeMux()
		mux.Handle("GET /v1/repos/{owner}/{name}/preview", f.cache.Handler())
		sourceServer := httptest.NewServer(mux)
		res, raw := durableHTTPRequest(t, sourceServer.Client(), sourceServer.URL+"/v1/repos/owner/project/preview", "GET", "", nil)
		sourceServer.Close()
		if res.StatusCode != 200 {
			t.Fatalf("cache-producing preview: %d %s", res.StatusCode, raw)
		}
		var ok bool
		f.snapshot, ok = f.cache.CachedSource(g.repo.ID, g.repo.Owner, g.repo.Name, strings.Repeat("a", 40), policy)
		if !ok {
			t.Fatal("actual preview did not populate source snapshot")
		}
	}
	template, err := BeginInvestigation(context.Background(), g, "owner", "project", analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	_, _, draft, review := engineInvestigation(t)
	for i := range draft.Statements {
		draft.Statements[i].Sources = []Citation{{FileID: template.sourceIDs["README.md"], StartLine: 1, EndLine: 1, Quote: "# Project"}}
	}
	template.Close()
	stores := reconciledOpenFixture(t)
	if err := stores.ledger.Close(); err != nil {
		t.Fatal(err)
	}
	if err := stores.artifacts.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := offlineAdmissionConfig{LedgerPath: stores.ledgerPath, ArtifactPath: stores.artifactPath, ControlPath: stores.path, LedgerLimits: generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, Engine: engineConfig(), Acquisition: analysis.DefaultLimits(), Admission: DefaultAdmissionLimits(), Visibility: githubclient.DefaultVisibilityLimits(), MaxJobs: 8, QueueTimeout: 30 * time.Second, SourcePolicySHA256: policy, OperatorRevision: "frozen-context"}
	f.cfg = offlineWorkerConfig{Admission: cfg, Workers: 1, Source: f.cache}
	f.github = g
	if partial {
		f.github = frozenPartialSource{g}
	}
	for _, change := range configure {
		change(f)
	}
	f.owner, err = openOfflineWorkerOwner(context.Background(), f.cfg, f.github, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
		if f.paid.Add(1) == 1 {
			if f.firstPaid != nil {
				f.firstPaid()
			}
			// Expiry after selection must not replace/erase the winner's evidence.
			f.cacheClock.Store(int64(time.Hour))
			return engineHTTP(t, engineCall(t, "submit_story", draft, "frozen-story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := f.owner.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	return f
}
func newFrozenHTTPFixture(t *testing.T, selected, partial bool, configure ...func(*frozenHTTPFixture)) *frozenHTTPFixture {
	t.Helper()
	f := openFrozenHTTPFixture(t, selected, partial, configure...)
	f.server = durableHTTPServer(t, f.owner, "operator:test", 0)
	res, raw := durableHTTPRequest(t, f.server.Client(), f.server.URL+"/v1/repos/owner/project/walkthrough", "POST", "{}", []string{"frozen-context-action-0001"})
	job := checkDurableHTTPProof(t, res, raw)
	deadline := time.Now().Add(5 * time.Second)
	for job.State != "ready" {
		if job.State != "queued" && job.State != "reading" && job.State != "writing" && job.State != "reviewing" {
			t.Fatalf("worker terminal: %+v", job)
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not finish")
		}
		// At most 50 polls in this bounded fixture, below the real endpoint quota.
		time.Sleep(100 * time.Millisecond)
		res, raw = durableHTTPRequest(t, f.server.Client(), f.server.URL+"/v1/walkthroughs/"+job.ID, "GET", "", nil)
		job = checkDurableHTTPProof(t, res, raw)
	}
	f.ready, f.body = job, raw
	return f
}

func TestFrozenContextRealCacheHTTPAndRestart(t *testing.T) {
	for _, selected := range []bool{false, true} {
		for _, partial := range []bool{false, true} {
			name := "absent"
			if selected {
				name = "selected"
			}
			if partial {
				name += "-partial"
			}
			t.Run(name, func(t *testing.T) {
				f := newFrozenHTTPFixture(t, selected, partial)
				p := f.ready.Preview
				want := apimodel.SourceScopeStory
				if selected {
					want = apimodel.SourceScopeSelected
				}
				if p == nil || p.SourceContext == nil || p.SourceContext.Scope != want || len(p.Sections) == 0 || len(p.SourceContext.Sections) == 0 {
					t.Fatal("context/narrative scope lost")
				}
				if selected {
					input, _ := f.snapshot.PreviewInput()
					if !p.SourceContext.CapturedAt.Equal(input.CapturedAt) || !p.SourceContext.MetadataObservedAt.Equal(input.MetadataObservedAt) {
						t.Fatal("selected observation retimestamped")
					}
					encoded, _ := json.Marshal(p.SourceContext)
					if p.Kind != apimodel.KindFrontend || !bytes.Contains(encoded, []byte("vite")) {
						t.Fatal("canonical setup context lost")
					}
				}
				s := f.owner.runtime.owner.store
				s.mu.Lock()
				intent := *f.owner.runtime.intentLocked(f.ready.ID)
				e := *executionIn(&s.snapshot, intent.ExecutionID)
				s.unlockControl()
				if partial && e.Reusable {
					t.Fatal("canonical context erased partial narrative disposition")
				}
				ref := artifactReference{Publication: artifactPublication{ArtifactID: e.ArtifactID, ExecutionID: e.ID, Generation: e.Generation, Deadline: e.Publication.Deadline, VisibilityGeneration: e.Publication.VisibilityGeneration}, ContentKey: e.ContentKey, PayloadSHA256: e.ArtifactSHA256}
				restored, err := f.owner.artifacts.Read(ref, e.Descriptor)
				if err != nil {
					t.Fatal(err)
				}
				if (restored.SourceSnapshot != nil) != selected {
					t.Fatal("artifact changed selected absence/presence")
				}
				if selected {
					before, _ := f.snapshot.Encode()
					after, _ := restored.SourceSnapshot.Encode()
					if !bytes.Equal(before, after) {
						t.Fatal("selected snapshot changed")
					}
				}
				f.server.Close()
				if err := f.owner.Close(context.Background()); err != nil {
					t.Fatal(err)
				}
				// Restart deliberately has no source-cache service: GET/retry must use artifact.
				f.cfg.Source = nil
				reopened, err := openOfflineWorkerOwner(context.Background(), f.cfg, f.github, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
					f.paid.Add(1)
					return nil, errors.New("unexpected replay")
				})}))
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close(context.Background())
				after := durableHTTPServer(t, reopened, "operator:test", 0)
				for _, method := range []string{"POST", "GET"} {
					url := after.URL + "/v1/walkthroughs/" + f.ready.ID
					var keys []string
					if method == "POST" {
						url = after.URL + "/v1/repos/owner/project/walkthrough"
						keys = []string{"frozen-context-action-0001"}
					}
					res, raw := durableHTTPRequest(t, after.Client(), url, method, "{}", keys)
					checkDurableHTTPProof(t, res, raw)
					if res.StatusCode != 200 || !bytes.Equal(raw, f.body) || f.paid.Load() != 2 {
						t.Fatal("restart lost frozen response or replayed")
					}
				}
			})
		}
	}
}

func TestFrozenContextRejectedCacheEntriesAreAbsent(t *testing.T) {
	for _, kind := range []string{"expired", "wrong policy", "wrong ID", "wrong commit", "corrupt"} {
		t.Run(kind, func(t *testing.T) {
			f := newFrozenHTTPFixture(t, true, false, func(f *frozenHTTPFixture) {
				switch kind {
				case "expired":
					f.cacheClock.Store(int64(time.Hour))
				case "wrong policy":
					f.cfg.Admission.SourcePolicySHA256 = strings.Repeat("a", 64)
				case "wrong commit":
					f.github = frozenOtherCommit{f.github}
				case "wrong ID":
					f.github.(*investigationFake).repo.ID++
				case "corrupt":
					entries, err := os.ReadDir(f.cacheDir)
					if err != nil {
						t.Fatal(err)
					}
					changed := false
					for _, e := range entries {
						if strings.HasSuffix(e.Name(), ".json") {
							if err := os.WriteFile(filepath.Join(f.cacheDir, e.Name()), []byte("broken"), 0600); err != nil {
								t.Fatal(err)
							}
							changed = true
						}
					}
					if !changed {
						t.Fatal("no real cache file to corrupt")
					}
				}
			})
			if f.ready.Preview.SourceContext.Scope != apimodel.SourceScopeStory || f.paid.Load() != 2 {
				t.Fatal("cache miss was not honest story-source fallback")
			}
		})
	}
}

func TestFrozenContextAttachmentsKeepWinnerSelection(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	f := openFrozenHTTPFixture(t, true, false, func(f *frozenHTTPFixture) { f.firstPaid = func() { close(entered); <-release } })
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	first := workerAdmit(t, f.owner, 1)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("provider did not enter")
	}
	f.cacheClock.Store(int64(time.Hour))
	second := workerAdmit(t, f.owner, 2)
	if second != first {
		t.Fatal("attachment replaced winner")
	}
	close(release)
	released = true
	if e := waitWorkerClean(t, first); e.State != executionReady {
		t.Fatal(e.State)
	}
	s := f.owner.runtime.owner.store
	s.mu.Lock()
	intents := cloneControlSnapshot(s.snapshot).Intents
	s.unlockControl()
	if len(intents) != 2 || f.paid.Load() != 2 {
		t.Fatal("attachment repeated work")
	}
	for _, i := range intents {
		response, err := f.owner.readReceipt(intentCaller(i.Principal), i.ID)
		if err != nil {
			t.Fatal(err)
		}
		job := decodeDurableReceipt(t, response)
		if job.Preview == nil || job.Preview.SourceContext.Scope != apimodel.SourceScopeSelected {
			t.Fatal("attachment dropped winner's selected context")
		}
	}
}
