package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/sandbox"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

type memSandboxWorkerStore struct {
	job       *store.SandboxJobRecord
	completed bool
	savedObs  *store.RuntimeObservationRecord
}

func (m *memSandboxWorkerStore) ClaimNextSandboxJob(context.Context, string, time.Duration) (store.SandboxJobRecord, bool, error) {
	if m.job == nil {
		return store.SandboxJobRecord{}, false, nil
	}
	j := *m.job
	m.job = nil
	return j, true, nil
}

func (m *memSandboxWorkerStore) CompleteSandboxJob(_ context.Context, _ int64, _, status, _ string, obs *store.RuntimeObservationRecord) error {
	m.completed = status == "completed"
	m.savedObs = obs
	return nil
}

func TestSandboxWorkerPullAPI(t *testing.T) {
	const token = "sandbox-worker-secret-token-32-chars"
	commit := "841634ed2a0da5d5ac2d867db533da8131266cb2"
	mem := &memSandboxWorkerStore{
		job: &store.SandboxJobRecord{
			RepoID:    18892209,
			CommitSHA: commit,
			Slug:      "tartley/colorama",
			Recipe:    "python-import-probe-v1",
			Status:    "claimed",
		},
	}
	h := newSandboxWorkerHandler(token, mem)

	// 1. Unauthorized caller rejected
	rec := httptest.NewRecorder()
	h.handleClaim().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/internal/sandbox/claim", bytes.NewBufferString(`{"worker_id":"w1"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized claim status = %d, want 401", rec.Code)
	}

	// 2. Authorized claim returns job
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/internal/sandbox/claim", bytes.NewBufferString(`{"worker_id":"gittok-reader-01"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	h.handleClaim().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	// 3. Empty queue returns 204
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/internal/sandbox/claim", bytes.NewBufferString(`{"worker_id":"gittok-reader-01"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	h.handleClaim().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("empty claim status = %d, want 204", rec.Code)
	}

	// 4. Complete with validated observation persists cleanly
	payload, _ := json.Marshal(map[string]any{
		"repo_id":    18892209,
		"commit_sha": commit,
		"status":     "completed",
		"observation": apimodel.RuntimeObservation{
			ObservationID: "0123456789abcdef0123456789abcdef",
			RepoID:        18892209,
			Slug:          "tartley/colorama",
			Commit:        commit,
			Recipe:        "python-import-probe-v1",
			Command:       "python3 -c '<import-probe>'",
			ExitCode:      0,
			Stdout:        "imported: colorama",
			DurationMS:    120,
			Isolation:     sandbox.HardenedIsolationLabel,
			ObservedAt:    time.Now().UTC().Format(time.RFC3339),
			EvidenceMode:  apimodel.ObservedRunning,
		},
	})
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/internal/sandbox/complete", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+token)
	h.handleComplete().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !mem.completed || mem.savedObs == nil {
		t.Fatalf("complete failed: status=%d completed=%v body=%s", rec.Code, mem.completed, rec.Body.String())
	}
}
