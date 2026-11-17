package walkthrough

import (
	"context"
	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"log/slog"
	"net/http"
	"time"
)

// DurableService shares the sole worker owner; it owns no extra job registry.
// Opening it requires existing stores and never initializes or migrates history.
type DurableService struct{ owner *offlineAdmissionOwner }

func newDurableService(owner *offlineAdmissionOwner) (*DurableService, error) {
	if !owner.registeredLifecycle() || owner.workers == nil {
		return nil, errProbeOwner
	}
	return &DurableService{owner: owner}, nil
}

// IsReady observes the existing owner's terminal lifecycle state without probes
// or admission work. It does not guarantee capacity, dependency health, or that
// a later request will be admitted. A stopped owner may still be draining.
func (s *DurableService) IsReady() bool {
	if s == nil || !s.owner.registeredLifecycle() {
		return false
	}
	r := s.owner.runtime
	return !r.lifecycle.stopped.Load() && r.ctx.Err() == nil
}

func (s *DurableService) Close(ctx context.Context) error {
	if s == nil || !s.owner.registeredLifecycle() {
		return errProbeOwner
	}
	return s.owner.Close(ctx)
}
func (s *DurableService) Handler() http.Handler { return http.HandlerFunc(s.serveHTTP) }

// DurableConfig binds one execution policy and one set of existing stores.
// SourcePolicySHA256 is the raw digest of the configured source service's policy.
type DurableConfig struct {
	// Logger is optional trusted, concurrent-safe infrastructure whose writes must
	// return promptly. Calls are synchronous and receive no domain context.
	// The service does not close it; a blocked handler can delay physical drain.
	Logger                                *slog.Logger
	LedgerPath, ArtifactPath, ControlPath string
	LedgerLimits                          generation.LedgerLimits
	Engine                                EngineConfig
	Acquisition                           analysis.Limits
	Admission                             AdmissionLimits
	Visibility                            githubclient.VisibilityLimits
	MaxJobs, Workers                      int
	QueueTimeout                          time.Duration
	SourcePolicySHA256, OperatorRevision  string
}

// OpenDurableService opens exactly one owner. Configure source before sharing
// it; neither cache misses nor startup failures authorize alternate stores.
func OpenDurableService(ctx context.Context, cfg DurableConfig, client *githubclient.Client, source *analysis.Service, opts ...EngineOption) (*DurableService, error) {
	if ctx == nil || ctx.Err() != nil || client == nil || source == nil || (client.Mode() != "anonymous" && client.Mode() != "public-token") || !validSHA256Digest(cfg.SourcePolicySHA256) || !idPattern.MatchString(cfg.OperatorRevision) {
		return nil, errIntentRequest
	}
	// Canonical existing parents and collision checks precede opening any owner.
	ledger, err := adminFilePath(cfg.LedgerPath)
	if err != nil {
		return nil, errIntentRequest
	}
	control, err := adminFilePath(cfg.ControlPath)
	if err != nil {
		return nil, errIntentRequest
	}
	artifacts, err := adminDirectory(cfg.ArtifactPath)
	if err != nil {
		return nil, errIntentRequest
	}
	names := map[string]bool{}
	for _, base := range []string{ledger, control} {
		if withinControlDirectory(base, artifacts) {
			return nil, errIntentRequest
		}
		for _, suffix := range []string{"", ".lock", ".pending"} {
			if names[base+suffix] {
				return nil, errIntentRequest
			}
			names[base+suffix] = true
		}
	}
	owner, err := openOfflineWorkerOwner(ctx, offlineWorkerConfig{Source: source, Logger: cfg.Logger, Workers: cfg.Workers, Admission: offlineAdmissionConfig{LedgerPath: ledger, ArtifactPath: artifacts, ControlPath: control, LedgerLimits: cfg.LedgerLimits, Engine: cfg.Engine, Acquisition: cfg.Acquisition, Admission: cfg.Admission, Visibility: cfg.Visibility, MaxJobs: cfg.MaxJobs, QueueTimeout: cfg.QueueTimeout, SourcePolicySHA256: cfg.SourcePolicySHA256, OperatorRevision: cfg.OperatorRevision}}, client, opts...)
	if err != nil {
		return nil, err
	}
	return &DurableService{owner: owner}, nil
}
