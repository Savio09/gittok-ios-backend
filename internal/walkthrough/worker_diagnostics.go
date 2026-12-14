package walkthrough

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// The acknowledged queue's existing runner owns diagnostics. The trusted logger
// must return promptly; calls are synchronous, outside domain locks, and remain
// inside queue drain ownership. No logger flush/Close or delivery is promised.
type workerDiagnostics struct {
	provider providerHTTPStats
	logger   *slog.Logger
	id       string // Generated admission ID, never a caller's Engine.Run identifier.
	admitted time.Time
	started  bool
}

func (d *workerDiagnostics) emit(event string, attrs ...slog.Attr) {
	if d == nil || d.logger == nil || !validArtifactID(d.id) {
		return
	}
	attrs = append([]slog.Attr{slog.String("execution_id", d.id)}, attrs...)
	// Do not expose the worker/request context to an injected handler.
	d.logger.LogAttrs(context.Background(), slog.LevelInfo, event, attrs...)
}
func (d *workerDiagnostics) queued() { d.emit("walkthrough_queued") }
func (d *workerDiagnostics) workerStarted(entered time.Time) {
	if d == nil {
		return
	}
	d.started = true
	d.emit("walkthrough_worker_started", slog.Float64("queue_wait_ms", diagnosticMillis(entered.Sub(d.admitted))))
}
func diagnosticMillis(elapsed time.Duration) float64 {
	return float64(max(elapsed, 0)) / float64(time.Millisecond)
}

type workerStageTimer struct {
	diagnostics *workerDiagnostics
	now         func() time.Time
	stage       string
	since       time.Time
	interval    int
}

func (s *workerStageTimer) change(stage string) {
	switch stage {
	case "writing", "reviewing", "publishing":
	default:
		return
	}
	if stage == s.stage {
		return
	}
	now := s.now()
	s.complete(now)
	s.stage, s.since = stage, now
}
func (s *workerStageTimer) complete(now time.Time) {
	if s.stage == "" {
		return
	}
	s.interval++
	s.diagnostics.emit("walkthrough_stage_completed", slog.String("stage", s.stage), slog.Int("interval", s.interval), slog.Float64("duration_ms", diagnosticMillis(now.Sub(s.since))))
	s.stage = ""
}
func (s *workerStageTimer) finish() { s.complete(s.now()) }

// Only a bounded numeric status is exposed; provider bodies and error strings stay private.
func providerErrorStatus(err error) int {
	var response *ProviderStatusError
	if errors.As(err, &response) && response != nil && response.Status >= 100 && response.Status <= 599 {
		return response.Status
	}
	return 0
}

func workerDiagnosticOutcome(known bool, state executionState, reason string, err error) (string, string) {
	if known {
		switch {
		case state == executionReady:
			return "ready", "published"
		case state == executionUnavailable && reason == "source_unavailable":
			return "unavailable", "source_unavailable"
		case state == executionExpired && reason == "queue_expired":
			return "expired", "queue_expired"
		case state == executionCancelled && reason == "cancelled":
			return "cancelled", "cancelled"
		case state == executionInterrupted && reason == "interrupted":
			return "interrupted", "interrupted"
		case state == executionFailed && reason == "budget_exhausted":
			return "failed", "budget_exhausted"
		case state == executionFailed && reason == "generation_failed":
			var accounting *engineAccountingError
			switch {
			case errors.As(err, &accounting), errors.Is(err, errControlAccountingUnreconciled):
				return "failed", "accounting_failure"
			case errors.Is(err, context.DeadlineExceeded):
				return "failed", "deadline"
			case errors.Is(err, context.Canceled):
				return "failed", "cancelled"
			case errors.Is(err, ErrGenerationBudget):
				return "failed", "generation_limit"
			case errors.Is(err, ErrStoryRejected):
				return "failed", "story_rejected"
			case errors.Is(err, ErrSourceUnavailable):
				return "failed", "source_unavailable"
			case errors.Is(err, ErrProviderResponse):
				return "failed", "provider_response"
			case errors.Is(err, ErrProviderUnavailable):
				return "failed", "provider_unavailable"
			default:
				return "failed", "other_failure"
			}
		}
	}
	return "unavailable", "control_unavailable"
}

// Observe acknowledged state before queue removal. Snapshot only scalar values
// under control; error classification and handler calls happen after unlocking.
func (q *queuedExecution) observeExecution(completed bool) {
	d := q.diagnostics
	if d == nil {
		return
	}
	s := q.runtime.owner.store
	s.mu.Lock()
	e := executionIn(&s.snapshot, q.id)
	known := completed && !s.failed && e != nil
	var state executionState
	var reason string
	if known {
		state, reason = e.State, e.Reason
	}
	err := q.workerErr
	s.unlockControl()
	status, category := workerDiagnosticOutcome(known, state, reason, err)
	d.emit("walkthrough_execution_observed", slog.String("control_state", status), slog.String("reason", category), slog.Bool("worker_started", d.started),
		slog.Int("provider_error_http_status", providerErrorStatus(err)), slog.Int64("provider_http_attempts", d.provider.attempts), slog.Float64("provider_http_ms", diagnosticMillis(d.provider.elapsed)),
		slog.Int64("provider_request_body_bytes", d.provider.requestBytes), slog.Int64("provider_body_bytes_read", d.provider.readBytes))
}
