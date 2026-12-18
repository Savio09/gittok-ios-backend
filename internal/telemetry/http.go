// Package telemetry provides bounded, source-free request diagnostics.
package telemetry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

type requestIDKey struct{}

// RequestID returns the server-generated correlation ID, or an empty string
// outside an instrumented request. It never accepts a client-provided ID.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// HTTP logs one completion event per request using a non-nil injected logger.
// registeredPatterns must be static registration literals from the wrapped mux.
// Request.Pattern alone is not safe: some ServeMux redirects put a raw path in it.
// This wrapper serves the backend's non-streaming handlers, not hijacked sessions.
func HTTP(logger *slog.Logger, next http.Handler, registeredPatterns ...string) http.Handler {
	return HTTPWithMetrics(logger, nil, next, registeredPatterns...)
}

// HTTPWithMetrics logs each completed request and optionally records bounded
// per-route counters in collector.
func HTTPWithMetrics(logger *slog.Logger, collector *Collector, next http.Handler, registeredPatterns ...string) http.Handler {
	patterns := make(map[string]struct{}, len(registeredPatterns))
	for _, pattern := range registeredPatterns {
		patterns[pattern] = struct{}{}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		var randomID [16]byte
		// crypto/rand.Read fills the buffer or terminates the process on Go 1.26.
		rand.Read(randomID[:])
		id := hex.EncodeToString(randomID[:])
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id))
		w.Header().Set("X-Request-ID", id)
		response := &responseWriter{ResponseWriter: w}
		completed := false
		defer func() {
			elapsed := time.Since(started)
			outcome := "panicked"
			if completed {
				outcome = "completed"
				if r.Context().Err() != nil {
					outcome = "cancelled"
				}
				if response.status == 0 {
					response.status = http.StatusOK
				}
			}
			route := "unmatched"
			if _, ok := patterns[r.Pattern]; ok {
				route = r.Pattern
			}
			collector.Record(route, response.status, elapsed)
			if logger != nil {
				logger.InfoContext(r.Context(), "http_request_completed",
					"request_id", id, "method", boundedMethod(r.Method), "route", route,
					"status", response.status, "bytes", response.bytes,
					"duration_ms", float64(elapsed)/float64(time.Millisecond), "outcome", outcome)
			}
		}()
		next.ServeHTTP(response, r)
		completed = true
	})
}

func boundedMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodDelete, http.MethodPatch, http.MethodOptions, http.MethodConnect, http.MethodTrace:
		return method
	default:
		return "other"
	}
}

type responseWriter struct {
	http.ResponseWriter
	status int // Zero means no final response observed, including an early panic.
	bytes  int64
}

func (w *responseWriter) WriteHeader(status int) {
	w.ResponseWriter.WriteHeader(status)
	if w.status == 0 && (status == http.StatusSwitchingProtocols || status >= 200) {
		w.status = status
	}
}

func (w *responseWriter) Write(body []byte) (int, error) {
	// Let the original writer commit implicit headers so content sniffing survives.
	n, err := w.ResponseWriter.Write(body)
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.bytes += int64(n)
	return n, err
}

// Unwrap preserves ResponseController operations supported by the original writer.
func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// FlushError intercepts controller flushing to account for implicit headers.
// Unsupported flushing must not commit an otherwise unwritten response.
func (w *responseWriter) FlushError() error {
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if w.status == 0 && !errors.Is(err, http.ErrNotSupported) {
		w.status = http.StatusOK
	}
	return err
}
