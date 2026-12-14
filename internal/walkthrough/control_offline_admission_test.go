package walkthrough

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func offlineAdmissionFixture(t *testing.T) (*offlineAdmissionOwner, controlOwnersFixture) {
	return offlineAdmissionCustom(t, nil, nil, nil)
}
func offlineAdmissionCustom(t *testing.T, configure func(*offlineAdmissionConfig), seed func(*controlSnapshot), client publicProbeClient) (*offlineAdmissionOwner, controlOwnersFixture) {
	t.Helper()
	f := reconciledOpenFixture(t)
	if seed != nil {
		snapshot := reconciledFixtureSnapshot(t, f)
		seed(&snapshot)
		writeReconciledFixture(t, f, snapshot)
	}
	if err := f.ledger.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.artifacts.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := offlineAdmissionConfig{LedgerPath: f.ledgerPath, ArtifactPath: f.artifactPath, ControlPath: f.path, LedgerLimits: generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, Engine: engineConfig(), Acquisition: analysis.DefaultLimits(), Admission: DefaultAdmissionLimits(), Visibility: githubclient.DefaultVisibilityLimits(), MaxJobs: 64, QueueTimeout: 30 * time.Second, SourcePolicySHA256: strings.Repeat("a", 64), OperatorRevision: "offline-v1"}
	cfg.Admission.CallerStarts = 60
	cfg.Admission.GlobalStarts = 1000
	cfg.Admission.ActivePerCaller = 16
	if configure != nil {
		configure(&cfg)
	}
	if client == nil {
		client = probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) { return metadataRepo(), nil }, resolve: func(context.Context, string, string, string) (string, error) { return strings.Repeat("a", 40), nil }}
	}
	owner, err := openOfflineAdmissionOwner(context.Background(), cfg, client)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := owner.Close(ctx); err != nil && !errors.Is(err, errControlStoreUnavailable) {
			t.Error(err)
		}
	})
	return owner, f
}
func TestOfflineAdmissionOwnerExclusivelyOwnsDependencies(t *testing.T) {
	o, f := offlineAdmissionFixture(t)
	before := controlLedgerBytes(t, f.ledgerPath)
	if _, err := generation.OpenLedger(f.ledgerPath, generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, time.Now); !errors.Is(err, generation.ErrLedgerLocked) {
		t.Fatalf("ledger not exclusively owned: %v", err)
	}
	copied := *o
	if err := copied.Close(context.Background()); err == nil {
		t.Fatal("copied lifetime owner closed dependencies")
	}
	if _, err := o.runtime.owner.store.Snapshot(); err != nil {
		t.Fatal(err)
	}
	if err := o.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("offline ownership changed ledger")
	}
	reopened, err := generation.OpenLedger(f.ledgerPath, generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	reopened.Close()
}
