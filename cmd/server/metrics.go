package main

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/store"
	"github.com/Savio09/gittok-ios-backend/internal/telemetry"
)

// OperationalMetricsStore is the narrow store interface for GET /v1/internal/metrics.
type OperationalMetricsStore interface {
	GetOperationalMetrics(ctx context.Context, aiWindowID string) (store.OperationalMetrics, error)
}

func handleInternalMetrics(workerAuth *sandboxWorkerHandler, metricsStore OperationalMetricsStore, httpMetrics *telemetry.Collector, aiWindow func() string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if workerAuth == nil || !workerAuth.authorize(r) {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": "Operator authorization required.",
				"code":  "operator_unauthorized",
			})
			return
		}
		resp := struct {
			GeneratedAt string                        `json:"generated_at"`
			HTTP        telemetry.HTTPMetricsSnapshot `json:"http"`
			Database    *store.OperationalMetrics     `json:"database,omitempty"`
		}{
			GeneratedAt: time.Now().UTC().Format(time.RFC3339),
			HTTP:        httpMetrics.Snapshot(),
		}
		if metricsStore != nil {
			win := time.Now().UTC().Format("2006-01")
			if aiWindow != nil {
				win = aiWindow()
			}
			mctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			dbMetrics, err := metricsStore.GetOperationalMetrics(mctx, win)
			cancel()
			if err == nil {
				resp.Database = &dbMetrics
			}
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resp)
	})
}
