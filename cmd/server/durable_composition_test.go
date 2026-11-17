package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/config"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/walkthrough"
	"github.com/go-jose/go-jose/v4"
	josejwt "github.com/go-jose/go-jose/v4/jwt"
)

type serverRoundTrip func(*http.Request) (*http.Response, error)

func (f serverRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type safeLog struct {
	sync.Mutex
	bytes.Buffer
}

func (l *safeLog) Write(p []byte) (int, error) { l.Lock(); defer l.Unlock(); return l.Buffer.Write(p) }
func (l *safeLog) text() string                { l.Lock(); defer l.Unlock(); return l.Buffer.String() }
func fakeServerJSON(value any) *http.Response {
	b, _ := json.Marshal(value)
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(b))}
}

type serverFake struct {
	providerFailure bool
	providerOffered atomic.Int64
	providerRead    atomic.Int64
	paid            atomic.Int64
	github          atomic.Int64
	beforePaid      func()
	beforeTree      func(context.Context)
}

func (f *serverFake) source(r *http.Request) (*http.Response, error) {
	f.github.Add(1)
	commit := strings.Repeat("a", 40)
	files := map[string]string{"README.md": "Project receives input, transforms it in the browser, and renders a report.\n", "package.json": `{"dependencies":{"react":"19"},"scripts":{"dev":"vite"}}`, "src/index.ts": "export const render = 1;\n", "index.html": "<div id=\"root\"></div>\n", "vite.config.ts": "export default {};\n"}
	switch {
	case r.URL.Path == "/repos/owner/project":
		return fakeServerJSON(map[string]any{"id": 12, "owner": map[string]string{"login": "owner"}, "name": "project", "full_name": "owner/project", "private": false, "default_branch": "main", "language": "TypeScript", "description": "Source description", "stargazers_count": 42}), nil
	case r.URL.Path == "/repos/owner/project/commits/main":
		return fakeServerJSON(map[string]string{"sha": commit}), nil
	case r.URL.Path == "/repos/owner/project/git/trees/"+commit:
		if f.beforeTree != nil {
			f.beforeTree(r.Context())
		}
		var entries []any
		for _, p := range []string{"README.md", "index.html", "package.json", "src/index.ts", "vite.config.ts"} {
			entries = append(entries, map[string]any{"path": p, "type": "blob", "mode": "100644", "sha": strings.Repeat("b", 40), "size": len(files[p])})
		}
		return fakeServerJSON(map[string]any{"tree": entries, "truncated": false}), nil
	case strings.HasPrefix(r.URL.Path, "/repos/owner/project/contents/"):
		if r.URL.Query().Get("ref") != commit {
			return nil, errors.New("unpinned fake source request")
		}
		value, ok := files[strings.TrimPrefix(r.URL.Path, "/repos/owner/project/contents/")]
		if !ok {
			return nil, errors.New("unknown fake source file")
		}
		return fakeServerJSON(map[string]any{"type": "file", "encoding": "base64", "size": len(value), "content": base64.StdEncoding.EncodeToString([]byte(value))}), nil
	default:
		return nil, errors.New("unexpected fake GitHub endpoint")
	}
}
func (f *serverFake) provider(r *http.Request) (response *http.Response, err error) {
	f.providerOffered.Add(r.ContentLength)
	defer func() {
		if response != nil {
			raw, readErr := io.ReadAll(response.Body)
			if readErr != nil {
				panic(readErr)
			}
			response.Body = io.NopCloser(bytes.NewReader(raw))
			f.providerRead.Add(int64(len(raw)))
		}
	}()
	call := f.paid.Add(1)
	if f.providerFailure {
		return nil, errors.New("PRIVATE_PROVIDER_FAILURE")
	}
	if r.URL.String() != "https://api.openai.com/v1/responses" {
		return nil, errors.New("provider identity changed")
	}
	var output any
	if call == 1 {
		if f.beforePaid != nil {
			f.beforePaid()
		}
		var statements []any
		for i, kind := range []string{"purpose", "action", "mechanism", "result", "handoff"} {
			id := []string{"purpose", "action", "mechanism", "result", "handoff"}[i]
			statements = append(statements, map[string]any{"id": id, "kind": kind, "text": "Project " + map[string]string{"purpose": "turns input into a report.", "action": "receives input.", "mechanism": "transforms input in the browser.", "result": "renders a report.", "handoff": "entry is the next place to inspect."}[kind], "limit": "Documentation describes this behavior.", "sources": []any{map[string]any{"file_id": "source-1", "start_line": 1, "line_count": 1}}, "visual": map[string]any{"kind": "concept", "title": "Input to report", "lines": []string{"Input", "Report"}, "cue": "Project", "focus": 0}})
		}
		raw, _ := json.Marshal(map[string]any{"statements": statements, "scenes": []any{map[string]any{"id": "intro", "role": "purpose", "statement_ids": []string{"purpose"}}, map[string]any{"id": "flow", "role": "workflow", "statement_ids": []string{"action", "mechanism", "result"}}, map[string]any{"id": "next", "role": "handoff", "statement_ids": []string{"handoff"}}}})
		output = map[string]any{"type": "function_call", "name": "submit_story", "call_id": "server-story", "status": "completed", "arguments": string(raw)}
	} else {
		decisions := []any{}
		for _, id := range []string{"purpose", "action", "mechanism", "result", "handoff"} {
			decisions = append(decisions, map[string]any{"statement_id": id, "accepted": true, "reason": "The documentation supports this statement."})
		}
		raw, _ := json.Marshal(map[string]any{"accepted": true, "reason": "The documented workflow is supported.", "decisions": decisions})
		output = map[string]any{"type": "message", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": string(raw)}}}
	}
	return fakeServerJSON(map[string]any{"status": "completed", "model": "test-model", "usage": map[string]int{"input_tokens": 100, "output_tokens": 10, "total_tokens": 110}, "output": []any{output}}), nil
}
func (f *serverFake) options() walkthroughOptions {
	return walkthroughOptions{github: []githubclient.Option{githubclient.WithHTTPClient(&http.Client{Transport: serverRoundTrip(f.source)}), githubclient.WithMaxRetries(0)}, engine: []walkthrough.EngineOption{walkthrough.WithHTTPClient(&http.Client{Transport: serverRoundTrip(f.provider)})}}
}

func composedConfig(t *testing.T) config.Config {
	t.Helper()
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	artifacts := filepath.Join(root, "artifacts")
	if err := os.Mkdir(artifacts, 0700); err != nil {
		t.Fatal(err)
	}
	c := config.Config{PreviewCacheDir: filepath.Join(root, "cache"), PreviewCacheTTL: time.Minute, AnalysisLimits: analysis.DefaultLimits(), Auth: auth.Config{OperatorToken: strings.Repeat("test-operator-capability-", 2)}, Walkthrough: config.Walkthrough{Mode: config.WalkthroughDurable, LedgerPath: filepath.Join(root, "ledger.json"), ArtifactPath: artifacts, ControlPath: filepath.Join(root, "control.json"), OperatorRevision: "server-integration", WindowID: "server-test", WindowBudgetMicros: 1000000, AdmissionLimits: walkthrough.DefaultAdmissionLimits(), Engine: walkthrough.EngineConfig{APIKey: "test-provider-key", Model: "test-model", InputMicrosPerMillion: 1000, OutputMicrosPerMillion: 2000, MaxCalls: 2, MaxInputBytes: 512 << 10, MaxOutputTokens: 12000, MaxJobMicros: 100000}}}
	lim := generation.LedgerLimits{WindowID: c.Walkthrough.WindowID, MaxWindowMicros: c.Walkthrough.WindowBudgetMicros, MaxReservations: 1024}
	if err := generation.InitializeLedger(c.Walkthrough.LedgerPath, lim, lim.WindowID); err != nil {
		t.Fatal(err)
	}
	ledger, err := generation.OpenLedger(c.Walkthrough.LedgerPath, lim, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Close(); err != nil {
		t.Fatal(err)
	}
	a := walkthrough.StoreAdminOptions{Operation: walkthrough.StoreAdminInitArtifacts, LedgerPath: c.Walkthrough.LedgerPath, ArtifactDirectory: artifacts, ExpectedLedgerID: inv.LedgerID(), WindowID: lim.WindowID, MaxWindowMicros: lim.MaxWindowMicros, MaxReservations: lim.MaxReservations, DeclareNew: true}
	initialized, err := walkthrough.AdministerStore(a)
	if err != nil {
		t.Fatal(err)
	}
	a.Operation = walkthrough.StoreAdminInitControl
	a.ControlPath = c.Walkthrough.ControlPath
	a.ExpectedArtifactID = initialized.ArtifactID
	if _, err := walkthrough.AdministerStore(a); err != nil {
		t.Fatal(err)
	}
	return c
}
func startComposedServer(t *testing.T, cfg config.Config, f *serverFake) (*serverApplication, *httptest.Server, *safeLog) {
	t.Helper()
	logs := &safeLog{}
	app, err := openApplication(context.Background(), cfg, slog.New(slog.NewJSONHandler(logs, nil)), f.options())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(app.server.Handler)
	t.Cleanup(func() {
		server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := app.close(ctx); err != nil {
			t.Error(err)
		}
	})
	return app, server, logs
}
func composedRequest(t *testing.T, s *httptest.Server, method, path, token, key string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, s.URL+path, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := s.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, raw
}
func composedJob(t *testing.T, r *http.Response, raw []byte) walkthrough.Job {
	t.Helper()
	if r.StatusCode != 200 && r.StatusCode != 202 {
		t.Fatalf("receipt status %d: %s", r.StatusCode, raw)
	}
	sum := sha256.Sum256(raw)
	if r.Header.Get("GitTok-Receipt-SHA256") != hex.EncodeToString(sum[:]) {
		t.Fatalf("receipt missing complete hash: %v", r.Header)
	}
	if r.ContentLength != int64(len(raw)) || r.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("receipt boundaries changed")
	}
	var job walkthrough.Job
	if err := json.Unmarshal(raw, &job); err != nil {
		t.Fatal(err)
	}
	return job
}
func awaitComposedReady(t *testing.T, s *httptest.Server, token string, job walkthrough.Job) (walkthrough.Job, []byte) {
	t.Helper()
	for n := 0; n < 20; n++ {
		time.Sleep(500 * time.Millisecond)
		r, raw := composedRequest(t, s, "GET", "/v1/walkthroughs/"+job.ID, token, "")
		job = composedJob(t, r, raw)
		if job.State == "ready" {
			return job, raw
		}
		if job.State != "queued" && job.State != "reading" && job.State != "writing" && job.State != "reviewing" {
			t.Fatalf("terminal %s: %s", job.State, raw)
		}
	}
	t.Fatal("ready deadline exceeded")
	return walkthrough.Job{}, nil
}
func TestComposedDurableAuthTelemetryCacheAndRestart(t *testing.T) {
	for _, selected := range []bool{false, true} {
		t.Run(map[bool]string{false: "absent", true: "selected"}[selected], func(t *testing.T) {
			cfg := composedConfig(t)
			if selected {
				cfg.AnalysisLimits = analysis.Limits{} // Exercise effective default-source policy binding.
			}
			f := &serverFake{}
			app, s, logs := startComposedServer(t, cfg, f)
			for _, token := range []string{"", "bad-credential"} {
				r, _ := composedRequest(t, s, "POST", "/v1/repos/owner/project/walkthrough", token, "auth-rejected-key")
				if r.StatusCode != 401 || f.paid.Load() != 0 || f.github.Load() != 0 {
					t.Fatal("auth did not precede admission")
				}
			}
			if selected {
				r, raw := composedRequest(t, s, "GET", "/v1/repos/owner/project/preview", "", "")
				if r.StatusCode != 200 {
					t.Fatalf("preview %d %s", r.StatusCode, raw)
				}
			}
			r, raw := composedRequest(t, s, "POST", "/v1/repos/owner/project/walkthrough", cfg.Auth.OperatorToken, "stable-server-action-0001")
			job := composedJob(t, r, raw)
			job, ready := awaitComposedReady(t, s, cfg.Auth.OperatorToken, job)
			scope := apimodel.SourceScopeStory
			if selected {
				scope = apimodel.SourceScopeSelected
			}
			if job.Preview == nil || job.Preview.SourceContext == nil || job.Preview.SourceContext.Scope != scope || len(job.Preview.Sections) == 0 || f.paid.Load() != 2 {
				t.Fatalf("source selection lost: %+v paid%d", job, f.paid.Load())
			}
			if selected && (job.Preview.Kind != apimodel.KindFrontend || job.Preview.SourceContext.CapturedAt == nil) {
				t.Fatal("canonical source proof lost")
			}
			legacy := cfg
			legacy.Walkthrough.Mode = config.WalkthroughLegacy
			legacy.Walkthrough.ArtifactPath, legacy.Walkthrough.ControlPath, legacy.Walkthrough.OperatorRevision = "", "", ""
			legacy.Walkthrough.JournalPath = filepath.Join(filepath.Dir(cfg.Walkthrough.LedgerPath), "unused-legacy.json")
			if other, err := openApplication(context.Background(), legacy, nil, f.options()); err == nil {
				other.close(context.Background())
				t.Fatal("legacy acquired live durable ledger")
			}
			if _, err := os.Stat(legacy.Walkthrough.JournalPath); !os.IsNotExist(err) {
				t.Fatal("legacy constructor ran after durable ownership refusal")
			}
			for _, secret := range []string{cfg.Auth.OperatorToken, "stable-server-action", "owner/project", "test-provider-key", "Project receives"} {
				if strings.Contains(logs.text(), secret) {
					t.Fatal("request logs disclosed protected value")
				}
			}
			if !strings.Contains(logs.text(), "POST /v1/repos/{owner}/{name}/walkthrough") || !strings.Contains(logs.text(), "GET /v1/walkthroughs/{id}") {
				t.Fatal("actual observed routes not logged")
			}
			s.Close()
			if err := app.close(context.Background()); err != nil {
				t.Fatal(err)
			}
			assertComposedWorkerDiagnostics(t, logs.text(), "published", f)
			if err := os.RemoveAll(cfg.PreviewCacheDir); err != nil {
				t.Fatal(err)
			}
			_, restart, restartLogs := startComposedServer(t, cfg, f)
			for _, method := range []string{"POST", "GET"} {
				path, key := "/v1/walkthroughs/"+job.ID, ""
				if method == "POST" {
					path, key = "/v1/repos/owner/project/walkthrough", "stable-server-action-0001"
				}
				r, raw := composedRequest(t, restart, method, path, cfg.Auth.OperatorToken, key)
				composedJob(t, r, raw)
				if !bytes.Equal(ready, raw) || f.paid.Load() != 2 {
					t.Fatal("restart regenerated or changed frozen response")
				}
			}
			if len(composedReceiptRecords(t, restartLogs.text())) != 2 {
				t.Fatal("restart missing authorized receipt observations")
			}
			if strings.Contains(restartLogs.text(), `"msg":"walkthrough_queued"`) || strings.Contains(restartLogs.text(), `"msg":"walkthrough_worker_started"`) {
				t.Fatal("ready replay invented a new execution lifecycle")
			}
		})
	}
}

// The main composition above uses the production operator verifier. This uses
// the same router and selected endpoint with real signed sessions and a local
// JWKS transport to establish two distinct authenticated principals.
func TestComposedAuthenticatedPrincipalCannotReadAnotherReceipt(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keys := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/jwks.json" {
			t.Error("unexpected JWKS path")
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "local", Algorithm: "RS256", Use: "sig"}}})
	}))
	defer keys.Close()
	cfg := composedConfig(t)
	cfg.Auth = auth.Config{Issuer: keys.URL, AllowMissingAuthorizedParty: true}
	verifier, err := auth.New(cfg.Auth, keys.Client())
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "local"))
	if err != nil {
		t.Fatal(err)
	}
	token := func(subject string) string {
		token, err := josejwt.Signed(signer).Claims(map[string]any{"iss": keys.URL, "sub": subject, "sid": "session", "exp": time.Now().Add(time.Minute).Unix(), "nbf": time.Now().Add(-time.Minute).Unix(), "iat": time.Now().Add(-time.Minute).Unix(), "v": 2}).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	f := &serverFake{}
	preview, err := previewService(context.Background(), cfg, f.options().github...)
	if err != nil {
		t.Fatal(err)
	}
	logs := &safeLog{}
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	opts := f.options()
	opts.logger = logger
	endpoint, err := walkthroughService(context.Background(), cfg, preview, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := endpoint.close(ctx); err != nil {
			t.Error(err)
		}
	}()
	server := httptest.NewServer(newObservedRouter(logger, nil, preview.service, verifier, endpoint.isReady, endpoint.handler))
	defer server.Close()
	owner, other := token("owner"), token("other")
	r, raw := composedRequest(t, server, "POST", "/v1/repos/owner/project/walkthrough", owner, "principal-owned-action")
	job, _ := awaitComposedReady(t, server, owner, composedJob(t, r, raw))
	beforeAssociations := len(composedReceiptRecords(t, logs.text()))
	r, raw = composedRequest(t, server, "GET", "/v1/walkthroughs/"+job.ID, other, "")
	if len(composedReceiptRecords(t, logs.text())) != beforeAssociations {
		t.Fatal("foreign receipt produced association")
	}
	if r.StatusCode != http.StatusNotFound || r.Header.Get("GitTok-Receipt-SHA256") != "" || strings.Contains(string(raw), "preview") || f.paid.Load() != 2 {
		t.Fatalf("another principal received a receipt: %d %s", r.StatusCode, raw)
	}
}
func TestComposedShutdownRetainsBlockedPaidOwner(t *testing.T) {
	cfg := composedConfig(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	f := &serverFake{beforePaid: func() { close(entered); <-release }}
	app, s, _ := startComposedServer(t, cfg, f)
	r, raw := composedRequest(t, s, "POST", "/v1/repos/owner/project/walkthrough", cfg.Auth.OperatorToken, "blocked-server-action")
	composedJob(t, r, raw)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("provider did not enter")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if err := app.close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("physical call falsely drained", err)
	}
	if second, err := openApplication(context.Background(), cfg, nil, f.options()); err == nil {
		second.close(context.Background())
		t.Fatal("live stores reopened")
	}
	// Scheduler remains usable while the walkthrough still physically owns it.
	client, err := githubclient.NewPublic("", githubclient.WithScheduler(app.scheduler), githubclient.WithHTTPClient(&http.Client{Transport: serverRoundTrip(f.source)}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetRepo(context.Background(), "owner", "project"); err != nil {
		t.Fatal("scheduler closed before walkthrough physical return", err)
	}
	once.Do(func() { close(release) })
	if err := app.close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetRepo(context.Background(), "owner", "project"); !errors.Is(err, githubclient.ErrScheduledBusy) {
		t.Fatal("scheduler remained open after owner close", err)
	}
}
func TestComposedMissingAuthAndStartupFailureReleaseOwnership(t *testing.T) {
	for _, failure := range []string{"auth", "artifact", "control", "engine-origin", "nil-context", "cancelled-context"} {
		t.Run(failure, func(t *testing.T) {
			cfg := composedConfig(t)
			f := &serverFake{}
			opts := f.options()
			original := cfg
			ctx := context.Background()
			switch failure {
			case "nil-context":
				ctx = nil
			case "cancelled-context":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case "auth":
				cfg.Auth = auth.Config{}
			case "artifact":
				cfg.Walkthrough.ArtifactPath = filepath.Join(filepath.Dir(cfg.Walkthrough.ArtifactPath), "missing-artifacts")
			case "control":
				cfg.Walkthrough.ControlPath = filepath.Join(filepath.Dir(cfg.Walkthrough.ControlPath), "missing-control")
			case "engine-origin":
				opts.engine = append(opts.engine, walkthrough.WithBaseURL("https://other.invalid"))
			}
			if app, err := openApplication(ctx, cfg, nil, opts); err == nil {
				app.close(context.Background())
				t.Fatal("unsafe startup accepted")
			}
			if f.paid.Load() != 0 {
				t.Fatal("startup dispatched")
			}
			if failure == "auth" || strings.HasSuffix(failure, "context") {
				if _, err := os.Stat(cfg.PreviewCacheDir); !os.IsNotExist(err) {
					t.Fatal("auth missing created preview cache")
				}
			}
			app, err := openApplication(context.Background(), original, nil, f.options())
			if err != nil {
				t.Fatal("partial startup leaked owner", err)
			}
			if err := app.close(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestComposedListenFailureRunsOwnedCleanup(t *testing.T) {
	cfg := composedConfig(t)
	f := &serverFake{}
	app, err := openApplication(context.Background(), cfg, nil, f.options())
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	app.server.Addr = listener.Addr().String()
	if err := app.serve(); err == nil {
		t.Fatal("occupied listener accepted")
	}
	reopened, err := openApplication(context.Background(), cfg, nil, f.options())
	if err != nil {
		t.Fatal("listen failure retained owner", err)
	}
	reopened.close(context.Background())
}

func TestComposedStartupNeverInitializesOrRepairsStores(t *testing.T) {
	for _, failure := range []string{"missing-ledger", "missing-marker", "empty-control", "ledger-pending", "control-pending", "foreign-control"} {
		t.Run(failure, func(t *testing.T) {
			cfg := composedConfig(t)
			path := cfg.Walkthrough.ControlPath
			switch failure {
			case "missing-ledger", "ledger-pending":
				path = cfg.Walkthrough.LedgerPath
			case "missing-marker":
				path = filepath.Join(cfg.Walkthrough.ArtifactPath, "store.lock")
			}
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case strings.HasPrefix(failure, "missing-"):
				err = os.Remove(path)
			case strings.HasSuffix(failure, "-pending"):
				path += ".pending"
				err = os.WriteFile(path, []byte("uncertain operation"), 0600)
			case failure == "empty-control":
				err = os.WriteFile(path, nil, 0600)
			case failure == "foreign-control":
				other := composedConfig(t)
				var foreign []byte
				foreign, err = os.ReadFile(other.Walkthrough.ControlPath)
				if err == nil {
					err = os.WriteFile(path, foreign, 0600)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			before, beforeErr := os.ReadFile(path)
			f := &serverFake{}
			if app, err := openApplication(context.Background(), cfg, nil, f.options()); err == nil {
				app.close(context.Background())
				t.Fatal("unavailable stores silently initialized or repaired")
			}
			after, afterErr := os.ReadFile(path)
			if !bytes.Equal(before, after) || os.IsNotExist(beforeErr) != os.IsNotExist(afterErr) || f.paid.Load() != 0 || f.github.Load() != 0 {
				t.Fatal("failed startup changed persistent evidence or dispatched")
			}
			// Restore only this temporary fixture, then prove all partially acquired
			// owners were released by opening the original configured stores.
			if strings.HasSuffix(failure, "-pending") {
				err = os.Remove(path)
			} else {
				err = os.WriteFile(path, original, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			app, err := openApplication(context.Background(), cfg, nil, f.options())
			if err != nil {
				t.Fatal("startup retained partial ownership", err)
			}
			if err := app.close(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestComposedDisabledAndLegacyRemainExplicit(t *testing.T) {
	for _, mode := range []config.WalkthroughMode{config.WalkthroughDisabled, config.WalkthroughLegacy} {
		t.Run(string(mode), func(t *testing.T) {
			cfg := composedConfig(t)
			original := cfg
			cfg.Walkthrough.Mode = mode
			if mode == config.WalkthroughLegacy {
				cfg.Walkthrough.ControlPath = ""
				cfg.Walkthrough.ArtifactPath = ""
				cfg.Walkthrough.OperatorRevision = ""
				cfg.Walkthrough.JournalPath = filepath.Join(filepath.Dir(cfg.Walkthrough.LedgerPath), "legacy.json")
			}
			f := &serverFake{}
			app, s, _ := startComposedServer(t, cfg, f)
			r, raw := composedRequest(t, s, "POST", "/v1/repos/owner/project/walkthrough", cfg.Auth.OperatorToken, "")
			if mode == config.WalkthroughDisabled {
				if r.StatusCode != 503 || f.paid.Load() != 0 || f.github.Load() != 0 {
					t.Fatal("disabled mode executed")
				}
				return
			}
			job := composedJob(t, r, raw)
			job, _ = awaitComposedReady(t, s, cfg.Auth.OperatorToken, job)
			if job.Preview == nil || job.Preview.SourceContext != nil || f.paid.Load() != 2 {
				t.Fatal("legacy contract changed")
			}
			if other, err := openApplication(context.Background(), original, nil, f.options()); err == nil {
				other.close(context.Background())
				t.Fatal("legacy and durable shared accounting ownership")
			}
			if err := app.close(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestComposedCancelledPreviewMayReturnAfterSchedulerCloses(t *testing.T) {
	cfg := composedConfig(t)
	entered, cancelled, release, returned := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	f := &serverFake{beforeTree: func(ctx context.Context) { close(entered); <-ctx.Done(); close(cancelled); <-release; close(returned) }}
	app, s, _ := startComposedServer(t, cfg, f)
	done := make(chan struct{})
	go func() {
		defer close(done)
		res, err := s.Client().Get(s.URL + "/v1/repos/owner/project/preview")
		if err == nil {
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("preview transport did not enter")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := shutdownHTTP(ctx, s.Config); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("blocked connection shutdown was not bounded", err)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("preview background context not cancelled")
	}
	if err := app.close(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-returned:
		t.Fatal("transport falsely joined")
	default:
	}
	client, err := githubclient.NewPublic("", githubclient.WithScheduler(app.scheduler), githubclient.WithHTTPClient(&http.Client{Transport: serverRoundTrip(f.source)}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetRepo(context.Background(), "owner", "project"); !errors.Is(err, githubclient.ErrScheduledBusy) {
		t.Fatal("new request survived closed scheduler", err)
	}
	once.Do(func() { close(release) })
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("fixture transport did not physically return")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("HTTP caller did not return")
	}
	entries, err := os.ReadDir(cfg.PreviewCacheDir)
	if err != nil || len(entries) != 0 {
		t.Fatal("cancelled preview populated cache")
	}
	if f.paid.Load() != 0 {
		t.Fatal("preview shutdown dispatched paid work")
	}
}
