package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/config"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/walkthrough"
)

// Concrete dependencies used by composition tests; production supplies only
// its shared GitHub scheduler. No environment setting overrides transports.
type walkthroughOptions struct {
	logger *slog.Logger
	github []githubclient.Option
	engine []walkthrough.EngineOption
}
type walkthroughEndpoint struct {
	handler http.Handler
	isReady func() bool // Present only for the successfully opened durable owner.
	close   func(context.Context) error
}

func walkthroughService(ctx context.Context, cfg config.Config, preview configuredPreview, opts walkthroughOptions) (walkthroughEndpoint, error) {
	c := cfg.Walkthrough
	mode, err := c.SelectedMode()
	if err != nil {
		return walkthroughEndpoint{}, err
	}
	if mode == config.WalkthroughDisabled {
		return walkthroughEndpoint{handler: (*walkthrough.Service)(nil).Handler(), close: func(context.Context) error { return nil }}, nil
	}
	if err := c.ValidatePaths(); err != nil {
		return walkthroughEndpoint{}, err
	}
	if !cfg.Auth.Enabled() || cfg.Auth.Validate() != nil {
		return walkthroughEndpoint{}, errors.New("walkthrough caller verification is not configured")
	}
	if ctx == nil || ctx.Err() != nil || preview.service == nil || preview.limits.Validate() != nil {
		return walkthroughEndpoint{}, errors.New("walkthrough source configuration unavailable")
	}
	options := append([]githubclient.Option{githubclient.WithUserAgent("gittok-walkthrough")}, opts.github...)
	client, err := githubclient.NewPublic(cfg.PublicToken, options...)
	if err != nil {
		return walkthroughEndpoint{}, errors.New("walkthrough public GitHub credential rejected")
	}
	verify, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = client.VerifyCredential(verify)
	cancel()
	if err != nil {
		return walkthroughEndpoint{}, errors.New("walkthrough public GitHub credential verification failed")
	}
	limits := preview.limits
	limits.Timeout = 2 * time.Minute
	ledgerLimits := generation.LedgerLimits{MaxWindowMicros: c.WindowBudgetMicros, WindowID: c.WindowID, MaxReservations: 1024}
	if mode == config.WalkthroughDurable {
		service, err := walkthrough.OpenDurableService(ctx, walkthrough.DurableConfig{Logger: opts.logger, LedgerPath: c.LedgerPath, ArtifactPath: c.ArtifactPath, ControlPath: c.ControlPath, LedgerLimits: ledgerLimits, Engine: c.Engine, Acquisition: limits, Admission: c.AdmissionLimits, Visibility: githubclient.DefaultVisibilityLimits(), MaxJobs: 64, Workers: 1, QueueTimeout: 30 * time.Second, SourcePolicySHA256: preview.sourcePolicy, OperatorRevision: c.OperatorRevision}, client, preview.service, opts.engine...)
		if err != nil {
			return walkthroughEndpoint{}, errors.New("durable walkthrough stores or policy unavailable; offline administration may be required")
		}
		return walkthroughEndpoint{handler: service.Handler(), isReady: service.IsReady, close: service.Close}, nil
	}
	ledger, err := generation.OpenLedger(c.LedgerPath, ledgerLimits, time.Now)
	if err != nil {
		return walkthroughEndpoint{}, errors.New("spending ledger unavailable; explicit initialization or reconciliation is required")
	}
	fail := func(message string) (walkthroughEndpoint, error) {
		_ = ledger.Close()
		return walkthroughEndpoint{}, errors.New(message)
	}
	engine, err := walkthrough.NewEngine(c.Engine, ledger, opts.engine...)
	if err != nil {
		return fail("model generation settings are invalid")
	}
	service, err := walkthrough.NewService(client, engine, walkthrough.ServiceConfig{RequireIdentity: true, AdmissionLimits: c.AdmissionLimits, Limits: limits, JournalPath: c.JournalPath, MaxJobs: 64, TTL: 30 * time.Minute})
	if err != nil {
		return fail("walkthrough journal unavailable")
	}
	// Only physical legacy completion can advance to ledger close. A timed-out
	// caller leaves this one cleanup running and may wait again later.
	var once sync.Once
	done := make(chan struct{})
	var closeErr error
	closeOwned := func(ctx context.Context) error {
		if ctx == nil {
			return errors.New("walkthrough shutdown context required")
		}
		once.Do(func() {
			go func() { closeErr = service.Close(); closeErr = errors.Join(closeErr, ledger.Close()); close(done) }()
		})
		select {
		case <-done:
			return closeErr
		default:
		}
		select {
		case <-done:
			return closeErr
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return walkthroughEndpoint{handler: service.Handler(), close: closeOwned}, nil
}
