package store

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestSandboxQueueAndObservationStore(t *testing.T) {
	url := os.Getenv("GITTOK_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set GITTOK_TEST_DATABASE_URL to run live PostgreSQL sandbox store tests")
	}
	ctx := context.Background()
	s, err := Open(ctx, url)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	repoID := int64(880000000000) + time.Now().UTC().UnixNano()%1000000
	commit := "cccccccccccccccccccccccccccccccccccccccc"

	t.Cleanup(func() {
		_, _ = s.pool.Exec(context.Background(), `DELETE FROM sandbox_jobs WHERE repo_id = $1`, repoID)
		_, _ = s.pool.Exec(context.Background(), `DELETE FROM runtime_observations WHERE repo_id = $1`, repoID)
	})

	enqueued, err := s.EnqueueSandboxJob(ctx, repoID, commit, "acme/pytool", "python-import-probe-v1")
	if err != nil || !enqueued {
		t.Fatalf("EnqueueSandboxJob: enqueued=%v err=%v", enqueued, err)
	}
	// Idempotent duplicate enqueue
	enqueuedAgain, err := s.EnqueueSandboxJob(ctx, repoID, commit, "acme/pytool", "python-import-probe-v1")
	if err != nil || enqueuedAgain {
		t.Fatalf("expected duplicate enqueue to be no-op: enqueued=%v err=%v", enqueuedAgain, err)
	}

	status, found, err := s.GetSandboxJobStatus(ctx, repoID, commit)
	if err != nil || !found || status != "queued" {
		t.Fatalf("GetSandboxJobStatus: status=%q found=%v err=%v", status, found, err)
	}

	// Claim and complete
	job, claimed, err := s.ClaimNextSandboxJob(ctx, "test-worker-01", 5*time.Minute)
	if err != nil || !claimed {
		t.Fatalf("ClaimNextSandboxJob: claimed=%v err=%v", claimed, err)
	}
	if job.RepoID == repoID {
		obs := &RuntimeObservationRecord{
			RepoID:      repoID,
			CommitSHA:   commit,
			Slug:        "acme/pytool",
			Recipe:      "python-import-probe-v1",
			Status:      "observed_running",
			PayloadJSON: []byte(`{"evidence_mode":"observed_running"}`),
		}
		if err := s.CompleteSandboxJob(ctx, repoID, commit, "completed", "", obs); err != nil {
			t.Fatalf("CompleteSandboxJob: %v", err)
		}
		got, ok, err := s.GetRuntimeObservation(ctx, repoID, commit)
		if err != nil || !ok || got.Recipe != "python-import-probe-v1" {
			t.Fatalf("GetRuntimeObservation: ok=%v err=%v got=%+v", ok, err, got)
		}
	}
}
