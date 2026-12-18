package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/sandbox"
	"github.com/Savio09/gittok-ios-backend/internal/store"
)

// SandboxWorkerStore is the narrow queue & observation persistence interface
// used by the authenticated outbound worker endpoints.
type SandboxWorkerStore interface {
	ClaimNextSandboxJob(ctx context.Context, workerID string, staleLease time.Duration) (store.SandboxJobRecord, bool, error)
	CompleteSandboxJob(ctx context.Context, repoID int64, commitSHA, status, errorMsg string, obs *store.RuntimeObservationRecord) error
}

type sandboxWorkerHandler struct {
	tokenHash [32]byte
	hasToken  bool
	store     SandboxWorkerStore
}

func newSandboxWorkerHandler(fallbackOperatorToken string, st SandboxWorkerStore) *sandboxWorkerHandler {
	token := strings.TrimSpace(os.Getenv("SANDBOX_WORKER_TOKEN"))
	if token == "" {
		token = strings.TrimSpace(fallbackOperatorToken)
	}
	h := &sandboxWorkerHandler{store: st}
	if len(token) >= 32 {
		h.tokenHash = sha256.Sum256([]byte(token))
		h.hasToken = true
	}
	return h
}

func (h *sandboxWorkerHandler) authorize(r *http.Request) bool {
	if !h.hasToken {
		return false
	}
	raw := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(raw, "Bearer ") {
		return false
	}
	supplied := strings.TrimSpace(strings.TrimPrefix(raw, "Bearer "))
	if len(supplied) < 32 || len(supplied) > 1024 {
		return false
	}
	sum := sha256.Sum256([]byte(supplied))
	return subtle.ConstantTimeCompare(sum[:], h.tokenHash[:]) == 1
}

func (h *sandboxWorkerHandler) handleClaim() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !h.authorize(r) {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Worker authorization required.", "code": "worker_unauthorized"})
			return
		}
		if h.store == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Sandbox queue storage unavailable.", "code": "storage_unavailable"})
			return
		}
		var req struct {
			WorkerID string `json:"worker_id"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil || strings.TrimSpace(req.WorkerID) == "" || len(req.WorkerID) > 128 {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Valid worker_id is required.", "code": "invalid_request"})
			return
		}
		job, found, err := h.store.ClaimNextSandboxJob(r.Context(), strings.TrimSpace(req.WorkerID), 5*time.Minute)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Could not claim sandbox job.", "code": "storage_unavailable"})
			return
		}
		if !found {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(job)
	})
}

func (h *sandboxWorkerHandler) handleComplete() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !h.authorize(r) {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Worker authorization required.", "code": "worker_unauthorized"})
			return
		}
		if h.store == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Sandbox queue storage unavailable.", "code": "storage_unavailable"})
			return
		}
		var req struct {
			RepoID      int64                        `json:"repo_id"`
			CommitSHA   string                       `json:"commit_sha"`
			Status      string                       `json:"status"`
			Error       string                       `json:"error,omitempty"`
			Observation *apimodel.RuntimeObservation `json:"observation,omitempty"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Invalid completion payload.", "code": "invalid_request"})
			return
		}
		if req.RepoID <= 0 || !githubclient.ValidCommitID(req.CommitSHA) || (req.Status != "completed" && req.Status != "failed") {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Valid repo_id, commit_sha, and status are required.", "code": "invalid_request"})
			return
		}

		var obsRec *store.RuntimeObservationRecord
		if req.Status == "completed" {
			if req.Observation == nil {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "Completed job requires a validated observation.", "code": "missing_observation"})
				return
			}
			obs := *req.Observation
			obs.Stdout = sandbox.ScrubOutput(obs.Stdout, sandbox.MaxObservationOutputBytes)
			obs.Stderr = sandbox.ScrubOutput(obs.Stderr, sandbox.MaxObservationOutputBytes)
			if obs.RepoID != req.RepoID || obs.Commit != req.CommitSHA || sandbox.ValidateObservation(obs) != nil {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "Observation failed provenance or safety validation.", "code": "invalid_observation"})
				return
			}
			encoded, err := json.Marshal(obs)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "Could not encode observation.", "code": "encode_error"})
				return
			}
			obsRec = &store.RuntimeObservationRecord{
				RepoID:      obs.RepoID,
				CommitSHA:   obs.Commit,
				Slug:        obs.Slug,
				Recipe:      obs.Recipe,
				Status:      "observed_running",
				PayloadJSON: encoded,
			}
		}

		if err := h.store.CompleteSandboxJob(r.Context(), req.RepoID, req.CommitSHA, req.Status, req.Error, obsRec); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "Could not save sandbox completion.", "code": "storage_unavailable"})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]bool{"stored": true})
	})
}
