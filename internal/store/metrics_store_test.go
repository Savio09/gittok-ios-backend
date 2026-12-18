package store

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestOperationalMetrics(t *testing.T) {
	url := os.Getenv("GITTOK_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set GITTOK_TEST_DATABASE_URL to run live PostgreSQL metrics tests")
	}
	ctx := context.Background()
	s, err := Open(ctx, url)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	m, err := s.GetOperationalMetrics(ctx, time.Now().UTC().Format("2006-01"))
	if err != nil {
		t.Fatalf("GetOperationalMetrics: %v", err)
	}
	if m.TriageActions == nil || m.TopSkipReasons == nil || m.WalkthroughArtifacts == nil || m.SandboxJobs == nil {
		t.Fatalf("expected initialized maps in OperationalMetrics: %+v", m)
	}
}
