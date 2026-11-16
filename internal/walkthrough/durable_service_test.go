package walkthrough

import (
	"context"
	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"net/http"
	"strings"
	"testing"
	"time"
)

func durableServiceFixture(t *testing.T) (DurableConfig, *githubclient.Client, *analysis.Service) {
	t.Helper()
	a := adminFixture(t)
	if _, err := AdministerStore(a); err != nil {
		t.Fatal(err)
	}
	client, err := githubclient.NewPublic("", githubclient.WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
		t.Error("constructor made request")
		return nil, ErrProviderUnavailable
	})}))
	if err != nil {
		t.Fatal(err)
	}
	source, err := analysis.NewPublicServiceFromClient(client)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := analysis.SourceSnapshotPolicySHA256(analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	return DurableConfig{LedgerPath: a.LedgerPath, ArtifactPath: a.ArtifactDirectory, ControlPath: a.ControlPath, LedgerLimits: generation.LedgerLimits{WindowID: a.WindowID, MaxWindowMicros: a.MaxWindowMicros, MaxReservations: a.MaxReservations}, Engine: engineConfig(), Acquisition: analysis.DefaultLimits(), Admission: DefaultAdmissionLimits(), Visibility: githubclient.DefaultVisibilityLimits(), MaxJobs: 8, Workers: 1, QueueTimeout: 30 * time.Second, SourcePolicySHA256: policy, OperatorRevision: "server-test"}, client, source
}
func TestDurableServiceOwnsExistingStoresAndRejectsDescriptorChangingOptions(t *testing.T) {
	cfg, client, source := durableServiceFixture(t)
	if svc, err := OpenDurableService(context.Background(), cfg, client, source, WithBaseURL("https://other.invalid")); err == nil {
		svc.Close(context.Background())
		t.Fatal("engine origin differs from frozen descriptor")
	}
	svc, err := OpenDurableService(context.Background(), cfg, client, source)
	if err != nil {
		t.Fatal(err)
	}
	if svc.owner.workers.source != source || svc.owner.workers.sourcePolicySHA256 != cfg.SourcePolicySHA256 {
		t.Fatal("source binding changed")
	}
	if _, err := OpenDurableService(context.Background(), cfg, client, source); err == nil {
		t.Fatal("second owner opened")
	}
	if err := svc.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	again, err := OpenDurableService(context.Background(), cfg, client, source)
	if err != nil {
		t.Fatal(err)
	}
	if err := again.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}
func TestDurableServiceRejectsMissingDependenciesBeforeOpening(t *testing.T) {
	cfg, client, source := durableServiceFixture(t)
	for _, kind := range []string{"client", "source", "context", "policy"} {
		t.Run(kind, func(t *testing.T) {
			c, s, ctx, local := client, source, context.Background(), cfg
			switch kind {
			case "client":
				c = nil
			case "source":
				s = nil
			case "context":
				ctx = nil
			case "policy":
				local.SourcePolicySHA256 = strings.Repeat("z", 64)
			}
			if svc, err := OpenDurableService(ctx, local, c, s); err == nil {
				svc.Close(context.Background())
				t.Fatal("invalid constructor accepted")
			}
		})
	}
	svc, err := OpenDurableService(context.Background(), cfg, client, source)
	if err != nil {
		t.Fatal("failed constructor leaked owner", err)
	}
	svc.Close(context.Background())
}
