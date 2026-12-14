package walkthrough

import (
	"context"
	"log/slog"
	"net/http"
)

// Immutable scalars from the authorized read, never from a submitted receipt ID
// or decoded response. A ready artifact is eligible only after Publish returns.
type receiptAssociation struct {
	receiptID, state, executionID, artifactID string
}

func encodeObservedReceipt(job Job, intent controlIntent) (durableReceiptResponse, error) {
	response, err := encodeDurableReceipt(job)
	if err == nil {
		response.association = receiptAssociation{receiptID: intent.ID, state: job.State, executionID: intent.ExecutionID}
	}
	return response, err
}

func (a receiptAssociation) emit(logger *slog.Logger, requestID, method string) {
	if logger == nil || !validArtifactID(requestID) || !validArtifactID(a.receiptID) || (a.executionID != "" && !validArtifactID(a.executionID)) {
		return
	}
	switch a.state {
	case "queued", "reading", "writing", "reviewing", "ready", "failed", "cancelled", "unavailable", "interrupted":
	default:
		return
	}
	if a.artifactID != "" && (!validArtifactID(a.artifactID) || a.state != "ready" || a.executionID == "") {
		return
	}
	kind := "poll"
	switch method {
	case http.MethodPost:
		kind = "start"
	case http.MethodGet:
	default:
		return
	}
	attrs := []slog.Attr{slog.String("request_id", requestID), slog.String("request_kind", kind), slog.String("receipt_id", a.receiptID), slog.String("receipt_state", a.state)}
	if a.executionID != "" {
		attrs = append(attrs, slog.String("execution_id", a.executionID))
	}
	if a.artifactID != "" {
		attrs = append(attrs, slog.String("artifact_id", a.artifactID))
	}
	logger.LogAttrs(context.Background(), slog.LevelInfo, "walkthrough_receipt_observed", attrs...)
}

// Called after readReceipt has released its permits and detached cleanup, but
// before the actual request task returns its physical slot. Consume eligibility
// before the optional trusted sink; it never receives the caller's context.
func (s *DurableService) receiptResult(task *runtimeRequest, input durableRequestInput, receipt durableReceiptResponse, err error) durableRequestResult {
	association := receipt.association
	receipt.association = receiptAssociation{}
	if err != nil {
		return durableRequestResult{err: err}
	}
	cancelled := func() error {
		if err := task.ctx.Err(); err != nil {
			return err
		}
		// Runtime cancellation propagates to task.ctx asynchronously via AfterFunc.
		return s.owner.runtime.ctx.Err()
	}
	if err := cancelled(); err != nil {
		return durableRequestResult{err: err}
	}
	association.emit(s.owner.workers.logger, input.requestID, input.method)
	// This observes cancellation at this decision point, not every later race
	// with HTTP delivery. Sink errors do not change the business result.
	if err := cancelled(); err != nil {
		return durableRequestResult{err: err}
	}
	return durableRequestResult{receipt: receipt}
}
