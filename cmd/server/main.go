// Command server is the entry point for the GitTok backend.
//
// It wires together the independent packages that each own one concern
// (GitHub ingestion, crawling, preview building, selection, storage, and
// serving the feed) and exposes them over HTTP to the SwiftUI app.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/config"
	"github.com/Savio09/gittok-ios-backend/internal/feed"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/recording"
	"github.com/Savio09/gittok-ios-backend/internal/store"
	"github.com/Savio09/gittok-ios-backend/internal/telemetry"
	"github.com/Savio09/gittok-ios-backend/internal/walkthrough"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("gittok: invalid configuration: %v", err)
	}
	if err := serveApplication(cfg); err != nil {
		log.Fatalf("gittok: %v", err)
	}
}

// Cleanup runs before main can exit. Close's deadline bounds the caller, not
// the physical work; an unresolved owner retains its dependencies.
type serverApplication struct {
	server           *http.Server
	scheduler        *githubclient.Scheduler
	closeWalkthrough func(context.Context) error
	db               *store.PostgresStore
}

func (a *serverApplication) close(ctx context.Context) error {
	if err := a.closeWalkthrough(ctx); err != nil {
		if a.db != nil {
			a.db.Close()
		}
		return err
	}
	// This refuses new scheduling; it is not a join of cancelled preview I/O.
	a.scheduler.Close()
	if a.db != nil {
		a.db.Close()
	}
	return nil
}
func serveApplication(cfg config.Config) error {
	app, err := openApplication(context.Background(), cfg, slog.New(slog.NewJSONHandler(os.Stdout, nil)), walkthroughOptions{})
	if err != nil {
		return err
	}
	return app.serve()
}

func (a *serverApplication) serve() error {
	runErr := run(a.server)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return errors.Join(runErr, a.close(ctx))
}
func openApplication(ctx context.Context, cfg config.Config, logger *slog.Logger, opts walkthroughOptions) (_ *serverApplication, err error) {
	if ctx == nil || ctx.Err() != nil {
		return nil, errors.New("server startup context is not active")
	}
	if err = cfg.Walkthrough.ValidatePaths(); err != nil {
		return nil, err
	}
	mode, err := cfg.Walkthrough.SelectedMode()
	if err != nil {
		return nil, err
	}
	if mode != config.WalkthroughDisabled && !cfg.Auth.Enabled() {
		return nil, errors.New("walkthrough caller verification is not configured")
	}
	verifier, err := auth.New(cfg.Auth, nil)
	if err != nil {
		return nil, errors.New("authentication configuration rejected")
	}
	scheduler, err := githubclient.NewScheduler(githubclient.DefaultScheduleLimits())
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			scheduler.Close()
		}
	}()
	var db *store.PostgresStore
	if cfg.DatabaseURL != "" {
		db, err = store.Open(ctx, cfg.DatabaseURL)
		if err != nil {
			return nil, fmt.Errorf("database startup: %w", err)
		}
		defer func() {
			if err != nil {
				db.Close()
			}
		}()
	}
	// The scheduler is bound last so injected clients cannot replace ownership.
	opts.github = append(append([]githubclient.Option(nil), opts.github...), githubclient.WithScheduler(scheduler), githubclient.WithHTTPDiagnostics(logger))
	preview, err := previewServiceWithStore(ctx, cfg, db, opts.github...)
	if err != nil {
		return nil, err
	}
	preview.service.UseCacheDiagnostics(logger)
	discovery, err := githubclient.NewPublic(cfg.PublicToken, append([]githubclient.Option{githubclient.WithUserAgent("gittok-discovery")}, opts.github...)...)
	if err != nil {
		return nil, errors.New("public discovery credential rejected")
	}
	opts.logger = logger
	stories, err := walkthroughService(ctx, cfg, preview, opts)
	if err != nil {
		return nil, err
	}
	var accounts AccountStore
	var personalization PersonalizationStore
	var aiStore AIWalkthroughStore
	var githubStore GitHubConnectionStore
	var sandboxWorkerStore SandboxWorkerStore
	var metricsStore OperationalMetricsStore
	var dbPing func(context.Context) error
	persistence := "disk"
	if db != nil {
		accounts = db
		personalization = db
		aiStore = db
		githubStore = db
		sandboxWorkerStore = db
		metricsStore = db
		dbPing = db.Ping
		persistence = "postgres"
	}
	aiEnabled := cfg.AI.Enabled() && aiStore != nil
	var aiBudgetCheck func(context.Context) bool
	if aiEnabled {
		aiBudgetCheck = func(ctx context.Context) bool {
			avail, err := aiStore.AIBudgetAvailable(ctx, cfg.AI.WindowID(time.Now().UTC()), cfg.AI.BudgetMicros, cfg.AI.MaxRepoMicros)
			return err == nil && avail
		}
	}
	githubOAuthEnabled := cfg.GitHubOAuth.Enabled() && githubStore != nil
	caps := capabilitiesConfig{
		AuthEnabled:             cfg.Auth.Enabled(),
		Persistence:             persistence,
		WalkthroughsEnabled:     mode != config.WalkthroughDisabled,
		CodeWalkthroughsEnabled: true,
		AIWalkthroughsEnabled:   aiEnabled,
		AIBudgetAvailable:       aiBudgetCheck,
		GitHubOAuthEnabled:      githubOAuthEnabled,
	}
	feedSvc := feed.NewPublicDiscoveryService(discovery, 10*time.Minute)
	feedSvc.UseCuratedCatalog(discovery, db, preview.service)
	if db != nil {
		feedSvc.UsePersonalization(db)
	}
	enhanceHandler := handleEnhanceWalkthrough(preview.service, cfg.AI, aiStore, nil)
	githubOAuth := newGitHubOAuthService(cfg.GitHubOAuth, githubStore)
	sandboxWorker := newSandboxWorkerHandler(cfg.Auth.OperatorToken, sandboxWorkerStore)
	httpMetrics := telemetry.NewCollector()
	metricsHandler := handleInternalMetrics(sandboxWorker, metricsStore, httpMetrics, func() string { return cfg.AI.WindowID(time.Now().UTC()) })
	server := &http.Server{Addr: net.JoinHostPort(os.Getenv("BIND_HOST"), strconv.Itoa(cfg.Port)), Handler: newObservedRouterFull(logger, httpMetrics, feedSvc, preview.service, verifier, stories.isReady, dbPing, accounts, personalization, caps, enhanceHandler, githubOAuth, sandboxWorker, metricsHandler, stories.handler), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second}
	log.Printf("gittok: previews: %s; persistence: %s; walkthrough mode: %s", preview.description, persistence, mode)
	return &serverApplication{server: server, scheduler: scheduler, closeWalkthrough: stories.close, db: db}, nil
}

// run starts srv and blocks until an interrupt or terminate signal arrives,
// then shuts it down gracefully so in-flight requests can finish. It returns
// a non-nil error only for an actual failure, not for a clean shutdown.
func run(srv *http.Server) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	serverErr := make(chan error, 1)
	go func() {
		log.Printf("gittok: listening on %s", srv.Addr)
		serverErr <- srv.ListenAndServe()
	}()

	select {
	case err := <-serverErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		log.Print("gittok: shutdown signal received")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := shutdownHTTP(shutdownCtx, srv); err != nil {
			return err
		}
		log.Print("gittok: HTTP acceptance stopped")
		return nil
	}
}

// Shutdown closes acceptance/connections, not arbitrary background work.
func shutdownHTTP(ctx context.Context, srv *http.Server) error {
	if err := srv.Shutdown(ctx); err != nil {
		return errors.Join(err, srv.Close())
	}
	return nil
}

// newRouter builds the HTTP handler for the backend: the operational health
// check, v1 feed and on-demand preview. Further v1 endpoints (profile, events) are
// added in later tickets.
func newRouter(feedSvc interface{ Handler() http.HandlerFunc }, previewSvc *analysis.Service, storyHandlers ...http.Handler) http.Handler {
	return newAuthenticatedRouter(feedSvc, previewSvc, nil, storyHandlers...)
}

func newAuthenticatedRouter(feedSvc interface{ Handler() http.HandlerFunc }, previewSvc *analysis.Service, verifier *auth.Verifier, storyHandlers ...http.Handler) http.Handler {
	return newObservedRouter(nil, feedSvc, previewSvc, verifier, nil, storyHandlers...)
}

// newObservedRouter keeps the diagnostic route allowlist tied to registrations.
// A nil logger leaves diagnostics off for callers using the plain test router.
func newObservedRouter(logger *slog.Logger, feedSvc interface{ Handler() http.HandlerFunc }, previewSvc *analysis.Service, verifier *auth.Verifier, isReady func() bool, storyHandlers ...http.Handler) http.Handler {
	return newObservedRouterWithAccounts(logger, feedSvc, previewSvc, verifier, isReady, nil, nil, capabilitiesConfig{Persistence: "disk"}, storyHandlers...)
}

func newObservedRouterWithAccounts(logger *slog.Logger, feedSvc interface{ Handler() http.HandlerFunc }, previewSvc *analysis.Service, verifier *auth.Verifier, isReady func() bool, dbPing func(context.Context) error, accounts AccountStore, caps capabilitiesConfig, storyHandlers ...http.Handler) http.Handler {
	return newObservedRouterWithPersonalization(logger, feedSvc, previewSvc, verifier, isReady, dbPing, accounts, nil, caps, storyHandlers...)
}

func newObservedRouterWithPersonalization(logger *slog.Logger, feedSvc interface{ Handler() http.HandlerFunc }, previewSvc *analysis.Service, verifier *auth.Verifier, isReady func() bool, dbPing func(context.Context) error, accounts AccountStore, personalization PersonalizationStore, caps capabilitiesConfig, storyHandlers ...http.Handler) http.Handler {
	return newObservedRouterWithAI(logger, feedSvc, previewSvc, verifier, isReady, dbPing, accounts, personalization, caps, nil, storyHandlers...)
}

func newObservedRouterWithAI(logger *slog.Logger, feedSvc interface{ Handler() http.HandlerFunc }, previewSvc *analysis.Service, verifier *auth.Verifier, isReady func() bool, dbPing func(context.Context) error, accounts AccountStore, personalization PersonalizationStore, caps capabilitiesConfig, enhanceHandler http.Handler, storyHandlers ...http.Handler) http.Handler {
	return newObservedRouterWithFeatures(logger, feedSvc, previewSvc, verifier, isReady, dbPing, accounts, personalization, caps, enhanceHandler, nil, storyHandlers...)
}

func newObservedRouterWithFeatures(logger *slog.Logger, feedSvc interface{ Handler() http.HandlerFunc }, previewSvc *analysis.Service, verifier *auth.Verifier, isReady func() bool, dbPing func(context.Context) error, accounts AccountStore, personalization PersonalizationStore, caps capabilitiesConfig, enhanceHandler http.Handler, githubOAuth *githubOAuthService, storyHandlers ...http.Handler) http.Handler {
	return newObservedRouterWithSandbox(logger, feedSvc, previewSvc, verifier, isReady, dbPing, accounts, personalization, caps, enhanceHandler, githubOAuth, nil, storyHandlers...)
}

func newObservedRouterWithSandbox(logger *slog.Logger, feedSvc interface{ Handler() http.HandlerFunc }, previewSvc *analysis.Service, verifier *auth.Verifier, isReady func() bool, dbPing func(context.Context) error, accounts AccountStore, personalization PersonalizationStore, caps capabilitiesConfig, enhanceHandler http.Handler, githubOAuth *githubOAuthService, sandboxWorker *sandboxWorkerHandler, storyHandlers ...http.Handler) http.Handler {
	return newObservedRouterFull(logger, nil, feedSvc, previewSvc, verifier, isReady, dbPing, accounts, personalization, caps, enhanceHandler, githubOAuth, sandboxWorker, nil, storyHandlers...)
}

func newObservedRouterFull(logger *slog.Logger, httpMetrics *telemetry.Collector, feedSvc interface{ Handler() http.HandlerFunc }, previewSvc *analysis.Service, verifier *auth.Verifier, isReady func() bool, dbPing func(context.Context) error, accounts AccountStore, personalization PersonalizationStore, caps capabilitiesConfig, enhanceHandler http.Handler, githubOAuth *githubOAuthService, sandboxWorker *sandboxWorkerHandler, metricsHandler http.Handler, storyHandlers ...http.Handler) http.Handler {
	mux := http.NewServeMux()
	var patterns []string
	handle := func(pattern string, handler http.Handler) {
		mux.Handle(pattern, handler)
		patterns = append(patterns, pattern)
	}
	handle("GET /healthz", http.HandlerFunc(handleHealthz))
	if isReady != nil || dbPing != nil {
		handle("GET /readyz", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			ready := isReady == nil || isReady()
			dbState := "disabled"
			if dbPing != nil {
				pingCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
				err := dbPing(pingCtx)
				cancel()
				if err != nil {
					ready = false
					dbState = "down"
				} else {
					dbState = "ok"
				}
			}
			status := http.StatusOK
			state := "ready"
			if !ready {
				status = http.StatusServiceUnavailable
				state = "unavailable"
			}
			w.WriteHeader(status)
			if r.Method != http.MethodHead {
				if dbPing == nil {
					_, _ = w.Write([]byte(`{"status":"` + state + `"}`))
				} else {
					_ = json.NewEncoder(w).Encode(map[string]string{"status": state, "db": dbState})
				}
			}
		}))
	}
	handle("GET /v1/capabilities", verifier.Optional(handleCapabilities(caps)))
	handle("GET /v1/me", verifier.Require(handleMe(accounts)))
	handle("GET /v1/profile", verifier.Require(handleGetProfile(personalization)))
	handle("PUT /v1/profile", verifier.Require(handlePutProfile(personalization)))
	handle("GET /v1/saved", verifier.Require(handleGetSaved(personalization)))
	handle("PUT /v1/saved/{owner}/{name}", verifier.Require(handlePutSaved(personalization)))
	handle("DELETE /v1/saved/{owner}/{name}", verifier.Require(handleDeleteSaved(personalization)))
	handle("POST /v1/events", verifier.Require(handlePostEvents(personalization)))
	if githubOAuth != nil {
		handle("GET /v1/github/connection", verifier.Require(githubOAuth.handleGetConnection()))
		handle("DELETE /v1/github/connection", verifier.Require(githubOAuth.handleDeleteConnection()))
		handle("POST /v1/github/oauth/start", verifier.Require(githubOAuth.handleOAuthStart()))
		handle("GET /v1/github/oauth/callback", githubOAuth.handleOAuthCallback())
	}
	if sandboxWorker != nil {
		handle("POST /v1/internal/sandbox/claim", sandboxWorker.handleClaim())
		handle("POST /v1/internal/sandbox/complete", sandboxWorker.handleComplete())
	}
	if metricsHandler != nil {
		handle("GET /v1/internal/metrics", metricsHandler)
	}
	if feedSvc != nil {
		handle("GET /v1/feed", verifier.Optional(feedSvc.Handler()))
		if searchSvc, ok := feedSvc.(interface{ SearchHandler() http.HandlerFunc }); ok {
			handle("GET /v1/repos/search", verifier.Optional(searchSvc.SearchHandler()))
		}
	}
	if previewSvc.RecordingsEnabled() {
		media := previewSvc.RecordingHandler()
		if !previewSvc.LocalRecordingReview() {
			media = verifier.Require(media)
		}
		handle("GET /v1/repos/{owner}/{name}/recordings/{id}", media)
	}
	if previewSvc.IndexEnabled() {
		handle("POST /v1/repos/{owner}/{name}/source-index", previewSvc.IndexHandler())
		handle("GET /v1/repos/{owner}/{name}/source-index", previewSvc.IndexHandler())
	}
	handle("GET /v1/repos/{id}/preview", previewSvc.Handler())
	handle("GET /v1/repos/{owner}/{name}/preview", previewSvc.Handler())
	stories := (*walkthrough.Service)(nil).Handler()
	if len(storyHandlers) > 0 && storyHandlers[0] != nil {
		stories = storyHandlers[0]
	}
	handle("POST /v1/repos/{owner}/{name}/walkthrough", verifier.Require(stories))
	if enhanceHandler != nil {
		handle("POST /v1/repos/{owner}/{name}/walkthrough/enhance", verifier.Require(enhanceHandler))
	}
	handle("GET /v1/walkthroughs/{id}", verifier.Require(stories))
	handle("POST /v1/walkthroughs/{id}/successor-advice", verifier.Require(stories))
	if logger != nil || httpMetrics != nil {
		return telemetry.HTTPWithMetrics(logger, httpMetrics, mux, patterns...)
	}
	return mux
}

type configuredPreview struct {
	service      *analysis.Service
	sourcePolicy string
	limits       analysis.Limits
	description  string
}

// previewService builds the public preview service from its own credential
// and cache settings, independently of the feed's token. A configured public
// credential is checked for family and verified once at startup; an unsafe or
// rejected one is an error, never a fallback to anonymous access. The returned
// description of the operating mode never contains the credential.
func previewService(ctx context.Context, cfg config.Config, opts ...githubclient.Option) (configuredPreview, error) {
	return previewServiceWithStore(ctx, cfg, nil, opts...)
}

func previewServiceWithStore(ctx context.Context, cfg config.Config, db *store.PostgresStore, opts ...githubclient.Option) (configuredPreview, error) {
	dir, err := cfg.ValidatedPreviewCacheDir()
	if err != nil {
		return configuredPreview{}, err
	}
	opts = append([]githubclient.Option{githubclient.WithUserAgent("gittok-preview")}, opts...)
	client, err := githubclient.NewPublic(cfg.PublicToken, opts...)
	if err != nil {
		return configuredPreview{}, fmt.Errorf("GITHUB_PUBLIC_TOKEN rejected: %w", err)
	}
	vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := client.VerifyCredential(vctx); err != nil {
		return configuredPreview{}, fmt.Errorf("GITHUB_PUBLIC_TOKEN could not be verified as a no-scope public credential: %w", err)
	}
	svc, err := analysis.NewPublicServiceFromClient(client)
	if err != nil {
		return configuredPreview{}, err
	}
	analysisLimits := cfg.AnalysisLimits
	if analysisLimits == (analysis.Limits{}) {
		analysisLimits = analysis.DefaultLimits()
	}
	if err := svc.UseLimits(analysisLimits); err != nil {
		return configuredPreview{}, fmt.Errorf("analysis limits: %w", err)
	}
	limits := analysis.DefaultCacheLimits()
	limits.TTL = cfg.PreviewCacheTTL
	cacheDesc := ""
	if db != nil {
		if err := svc.UsePersistentCache(db, limits, time.Now); err != nil {
			return configuredPreview{}, fmt.Errorf("persistent preview cache: %w", err)
		}
		svc.UseWalkthroughArtifacts(db)
		svc.UseSandboxStore(db)
		cacheDesc = fmt.Sprintf("postgres, TTL %s", limits.TTL)
	} else {
		cache, err := analysis.OpenPreviewCache(dir, limits, time.Now)
		if err != nil {
			return configuredPreview{}, fmt.Errorf("preview cache: %w", err)
		}
		svc.UseCache(cache)
		cacheDesc = fmt.Sprintf("%s, TTL %s, %d entries / %d MiB", dir, limits.TTL, limits.MaxEntries, limits.MaxBytes>>20)
	}
	svc.UseSourceTraces(os.Getenv("SOURCE_TRACE_DIR"))
	if dir := os.Getenv("GITTOK_READER_DIR"); dir != "" {
		if !net.ParseIP(os.Getenv("BIND_HOST")).IsLoopback() {
			return configuredPreview{}, errors.New("repository reader requires a loopback bind")
		}
		svc.UseRepositoryReader(dir)
	}
	dirCapture, reviewer := os.Getenv("RUNTIME_CAPTURE_DIR"), os.Getenv("RUNTIME_REVIEW_PUBLIC_KEY")
	if dirCapture != "" || reviewer != "" {
		localReview := os.Getenv("RUNTIME_LOCAL_REVIEW") == "true"
		if dirCapture == "" || reviewer == "" || (localReview && !net.ParseIP(os.Getenv("BIND_HOST")).IsLoopback()) {
			return configuredPreview{}, errors.New("runtime playback requires a capture directory and review key; local review requires a loopback bind")
		}
		captures, err := recording.Open(dirCapture, reviewer)
		if err != nil {
			return configuredPreview{}, fmt.Errorf("runtime capture store: %w", err)
		}
		svc.UseRecordings(captures, localReview)
	}
	if socket := os.Getenv("SOURCE_INDEX_SOCKET"); socket != "" {
		if !net.ParseIP(os.Getenv("BIND_HOST")).IsLoopback() || os.Getenv("SOURCE_TRACE_DIR") == "" {
			return configuredPreview{}, errors.New("source indexing requires a loopback bind and source trace directory")
		}
		svc.UseIndexSocket(socket)
	}
	policy, err := analysis.SourceSnapshotPolicySHA256(analysisLimits)
	if err != nil {
		return configuredPreview{}, err
	}
	access := "public-only token (classic PAT, no OAuth scopes) verified"
	if client.Mode() == "anonymous" {
		access = "anonymous GitHub access (60 requests/hour per outbound IP, shared on hosted platforms; set GITHUB_PUBLIC_TOKEN before a demo)"
	}
	return configuredPreview{service: svc, sourcePolicy: policy, limits: analysisLimits, description: fmt.Sprintf("%s; analysis %s, %d files / %d API attempts; cache %s", access, analysisLimits.Timeout, analysisLimits.MaxFiles, analysisLimits.MaxAPICalls, cacheDesc)}, nil
}

// handleHealthz reports that the process is up and able to serve requests.
// It is intended for load balancers and deployment platforms, not the app.
func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}
