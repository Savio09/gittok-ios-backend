package walkthrough

import (
	"log/slog"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// A call-local, as-of acknowledgement; never an additive charge, current
// balance, invoice, or authority to settle. Only scalars survive the lock.
type accountingObservation struct {
	ordinal                     int
	role, disposition, rowState string
	revision                    uint64
	amount                      int64
	review, globalReview        bool
}

// Rewrite calls belong to the fixed writer diagnostic role.
func accountingRole(role string) string {
	if role == "rewrite" {
		return "writer"
	}
	return role
}

func projectAccountingObservation(call controlCall, inventory generation.AccountingInventory, checkpoint *controlAccountingCheckpoint, id string, revision uint64) (accountingObservation, bool) {
	if checkpoint == nil || revision == 0 || validateControlCall(call) != nil {
		return accountingObservation{}, false
	}
	switch call.Disposition {
	case "reserved", "settled", "unknown":
	default:
		return accountingObservation{}, false
	}
	row, found, err := inventory.Find(id, call.ID)
	if err != nil || !found || row.MaximumMicros != call.MaximumMicros ||
		call.Disposition == "reserved" && row.Settled ||
		call.Disposition == "settled" && (!row.Settled || row.ActualMicros != *call.ActualMicros) {
		return accountingObservation{}, false
	}
	for _, entry := range checkpoint.Entries {
		if entry.Key != row.Key {
			continue
		}
		if entry.MaximumMicros != row.MaximumMicros || entry.ActualMicros != row.ActualMicros || entry.Settled != row.Settled {
			return accountingObservation{}, false
		}
		observation := accountingObservation{ordinal: call.Ordinal, role: accountingRole(call.Role), disposition: call.Disposition, revision: revision, rowState: "held", amount: row.MaximumMicros, review: entry.ReviewRequired, globalReview: entry.GlobalReviewRequired}
		if row.Settled {
			observation.rowState, observation.amount = "settled", row.ActualMicros
		}
		return observation, true
	}
	return accountingObservation{}, false
}

// Both ordinary inventory acknowledgement and budget refusal use the same
// outer success boundary. Commit releases accounting/control/visibility locks;
// synchronous delivery still belongs to the physical worker's queue/drain.
func (d *workerEngineCalls) ackAccounting() error {
	d.pendingObservations = nil
	err := d.worker.lease.Commit(githubclient.WorkerAccounting, nil)
	observations := d.pendingObservations
	d.pendingObservations = nil // Also clear on outer uncertainty and before handlers.
	diagnostics := d.worker.queue.diagnostics
	if err != nil {
		d.poison()
		diagnostics.emit("walkthrough_accounting_unavailable", slog.String("reason", "acknowledgement_failed"))
		return err
	}
	if len(observations) == 0 {
		diagnostics.emit("walkthrough_accounting_unavailable", slog.String("reason", "projection_unavailable"))
	}
	for _, observation := range observations {
		diagnostics.accountingObserved(observation)
	}
	return nil
}

func (d *workerDiagnostics) accountingObserved(o accountingObservation) {
	attrs := []slog.Attr{slog.Int("call_ordinal", o.ordinal), slog.String("role", o.role), slog.Uint64("control_revision", o.revision), slog.String("row_state", o.rowState), slog.String("disposition", o.disposition)}
	if o.rowState != "not_reserved" {
		attrs = append(attrs, slog.Bool("review_required", o.review), slog.Bool("global_review_required", o.globalReview))
		if o.rowState == "settled" {
			attrs = append(attrs, slog.Int64("recorded_micros", o.amount))
		} else {
			attrs = append(attrs, slog.Int64("held_maximum_micros", o.amount))
		}
	}
	d.emit("walkthrough_accounting_observed", attrs...)
}
