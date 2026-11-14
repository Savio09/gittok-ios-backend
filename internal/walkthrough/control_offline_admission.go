package walkthrough

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// This private owner opens its dependencies itself and never lends mutable
// ledger or Engine authority. It is deliberately absent from Service/HTTP.
type offlineAdmissionConfig struct {
	LedgerPath, ArtifactPath, ControlPath string
	LedgerLimits                          generation.LedgerLimits
	Engine                                EngineConfig
	Acquisition                           analysis.Limits
	Admission                             AdmissionLimits
	Visibility                            githubclient.VisibilityLimits
	MaxJobs                               int
	QueueTimeout                          time.Duration
	SourcePolicySHA256, OperatorRevision  string
}
type offlineAdmissionOwner struct {
	workers      *offlineWorkerPool
	accountingMu *sync.Mutex // Acquire only outside gate/control; serializes inventory acknowledgement.

	runtime             *intentRuntime
	adapter             *probeAcquisitionAdapter
	ledger              *generation.Ledger
	artifacts           *artifactStore
	descriptor          contentIdentityDescriptor // Frozen policy; only verified Identity varies.
	queueTimeout        time.Duration
	maxCalls            int
	maxGenerationMicros int64
}

func openOfflineAdmissionOwner(ctx context.Context, cfg offlineAdmissionConfig, client publicProbeClient) (_ *offlineAdmissionOwner, err error) {
	if ctx == nil || ctx.Err() != nil || cfg.QueueTimeout <= 0 || cfg.QueueTimeout > 2*time.Minute || cfg.MaxJobs < 1 || cfg.MaxJobs > 64 || cfg.Acquisition.Validate() != nil || cfg.Admission.Validate() != nil {
		return nil, errIntentRequest
	}
	ledger, err := generation.OpenLedger(cfg.LedgerPath, cfg.LedgerLimits, time.Now)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = ledger.Close()
		}
	}()
	artifacts, err := openArtifactStore(cfg.ArtifactPath, time.Now)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = artifacts.Close()
		}
	}()
	// Construct only to freeze the actual configured policy. No Engine escapes
	// this constructor and no provider method is invoked.
	engine, err := NewEngine(cfg.Engine, ledger)
	if err != nil {
		return nil, err
	}
	descriptor, err := engine.contentDescriptor(Identity{RepoID: 1, Owner: "owner", Name: "repo", Commit: strings.Repeat("0", 40)}, cfg.Acquisition, cfg.SourcePolicySHA256, cfg.OperatorRevision)
	if err != nil {
		return nil, err
	}
	store, err := openReconciledControlStore(cfg.ControlPath, ledger, artifacts, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = store.Close()
		}
	}()
	runtime, err := store.newIntentRuntime(ctx, cfg.Admission, cfg.MaxJobs)
	if err != nil {
		return nil, err
	}
	adapter, err := newProbeAcquisitionAdapter(runtime, client, cfg.Acquisition, cfg.Visibility)
	if err != nil {
		_ = runtime.Close(context.Background())
		return nil, err
	}
	owner := &offlineAdmissionOwner{accountingMu: &sync.Mutex{}, runtime: runtime, adapter: adapter, ledger: ledger, artifacts: artifacts, descriptor: descriptor, queueTimeout: cfg.QueueTimeout, maxCalls: cfg.Engine.MaxCalls, maxGenerationMicros: cfg.Engine.MaxJobMicros}
	store.mu.Lock()
	runtime.offline = owner
	runtime.queues = make(map[string]*queuedExecution, 64)
	runtime.queueCleanup = make(map[*queuedExecution]struct{}, 64)
	runtime.preparationCleanup = make(map[*queuedExecution]struct{}, 64)
	store.unlockControl()
	return owner, nil
}

func (o *offlineAdmissionOwner) Close(ctx context.Context) error {
	if o == nil || o.runtime == nil || o.runtime.owner.store == nil || ctx == nil {
		return errProbeOwner
	}
	s := o.runtime.owner.store
	s.mu.Lock()
	registered := s.runtime == o.runtime && o.runtime.offline == o
	s.unlockControl()
	if !registered {
		return errProbeOwner
	}
	o.adapter.gate.Close()
	err := o.runtime.Close(ctx)
	s.mu.Lock()
	closed := s.closed
	s.unlockControl()
	if !closed {
		return err
	}
	if o.workers != nil {
		<-o.workers.done
	}
	return errors.Join(err, o.artifacts.Close(), o.ledger.Close())
}
