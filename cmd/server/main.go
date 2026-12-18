// Command server is the entry point for the GitTok backend.
//
// It wires together the independent packages that each own one concern
// (GitHub ingestion, crawling, preview building, selection, storage, and
// serving the feed) and exposes them over HTTP to the SwiftUI app.
package main

import (
	"context"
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
}

func (a *serverApplication) close(ctx context.Context) error {
	if err := a.closeWalkthrough(ctx); err != nil {
		return err
	}
	// This refuses new scheduling; it is not a join of cancelled preview I/O.
	a.scheduler.Close()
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
	// The scheduler is bound last so injected clients cannot replace ownership.
	opts.github = append(append([]githubclient.Option(nil), opts.github...), githubclient.WithScheduler(scheduler), githubclient.WithHTTPDiagnostics(logger))
	preview, err := previewService(ctx, cfg, opts.github...)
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
	server := &http.Server{Addr: net.JoinHostPort(os.Getenv("BIND_HOST"), strconv.Itoa(cfg.Port)), Handler: newObservedRouter(logger, feed.NewPublicDiscoveryService(discovery, 10*time.Minute), preview.service, verifier, stories.isReady, stories.handler), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second}
	log.Printf("gittok: previews: %s; walkthrough mode: %s", preview.description, mode)
	return &serverApplication{server: server, scheduler: scheduler, closeWalkthrough: stories.close}, nil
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
	mux := http.NewServeMux()
	var patterns []string
	handle := func(pattern string, handler http.Handler) {
		mux.Handle(pattern, handler)
		patterns = append(patterns, pattern)
	}
	handle("GET /healthz", http.HandlerFunc(handleHealthz))
	if isReady != nil {
		handle("GET /readyz", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			status, body := http.StatusOK, `{"status":"ready"}`
			if !isReady() {
				status, body = http.StatusServiceUnavailable, `{"status":"unavailable"}`
			}
			w.WriteHeader(status)
			if r.Method != http.MethodHead {
				_, _ = w.Write([]byte(body))
			}
		}))
	}
	if feedSvc != nil {
		handle("GET /v1/feed", feedSvc.Handler())
		if searchSvc, ok := feedSvc.(interface{ SearchHandler() http.HandlerFunc }); ok {
			handle("GET /v1/repos/search", searchSvc.SearchHandler())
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
	handle("GET /v1/walkthroughs/{id}", verifier.Require(stories))
	handle("POST /v1/walkthroughs/{id}/successor-advice", verifier.Require(stories))
	if logger != nil {
		return telemetry.HTTP(logger, mux, patterns...)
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
	cache, err := analysis.OpenPreviewCache(dir, limits, time.Now)
	if err != nil {
		return configuredPreview{}, fmt.Errorf("preview cache: %w", err)
	}
	svc.UseCache(cache)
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
	return configuredPreview{service: svc, sourcePolicy: policy, limits: analysisLimits, description: fmt.Sprintf("%s; analysis %s, %d files / %d API attempts; cache %s, TTL %s, %d entries / %d MiB", access, analysisLimits.Timeout, analysisLimits.MaxFiles, analysisLimits.MaxAPICalls, dir, limits.TTL, limits.MaxEntries, limits.MaxBytes>>20)}, nil
}

// handleHealthz reports that the process is up and able to serve requests.
// It is intended for load balancers and deployment platforms, not the app.
func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}
