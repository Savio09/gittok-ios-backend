package walkthrough

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func diagnosticRecords(t *testing.T, text string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		out = append(out, record)
	}
	return out
}

func TestWorkerDiagnosticTimerBoundsAndAllowlist(t *testing.T) {
	var output bytes.Buffer
	d := &workerDiagnostics{logger: slog.New(slog.NewJSONHandler(&output, nil)), id: strings.Repeat("a", 32)}
	now := time.Unix(100, 0)
	clock := func() time.Time { return now }
	stages := workerStageTimer{diagnostics: d, now: clock, stage: "preparing", since: now}
	now = now.Add(2 * time.Second)
	stages.change("writing")
	stages.change("PRIVATE_UNTRUSTED_STAGE")
	stages.change("writing")
	now = now.Add(time.Second)
	stages.change("reviewing")
	now = now.Add(-time.Second)
	stages.change("writing")
	now = now.Add(3 * time.Second)
	stages.change("reviewing")
	stages.change("publishing")
	stages.finish()
	stages.finish()
	records := diagnosticRecords(t, output.String())
	if len(records) != 6 {
		t.Fatalf("intervals=%d", len(records))
	}
	wantStages := []string{"preparing", "writing", "reviewing", "writing", "reviewing", "publishing"}
	wantMS := []float64{2000, 1000, 0, 3000, 0, 0}
	for n, r := range records {
		if r["stage"] != wantStages[n] || r["interval"] != float64(n+1) || r["duration_ms"] != wantMS[n] || r["execution_id"] != d.id || r["msg"] != "walkthrough_stage_completed" {
			t.Fatalf("bad interval %+v", r)
		}
		for key := range r {
			if !strings.Contains("|time|level|msg|execution_id|stage|interval|duration_ms|", "|"+key+"|") {
				t.Fatalf("unexpected field %s", key)
			}
		}
	}
	before := output.Len()
	d.id = "PRIVATE_CALLER_ID"
	d.queued()
	if output.Len() != before {
		t.Fatal("logged untrusted identifier")
	}
	var disabled *workerDiagnostics
	disabled.queued()
}

func TestWorkerDiagnosticCommittedOutcomePrecedesWorkerErrors(t *testing.T) {
	for _, row := range []struct {
		name                  string
		known                 bool
		state                 executionState
		reason                string
		err                   error
		wantState, wantReason string
	}{
		{"ready", true, executionReady, "", nil, "ready", "published"},
		{"revoked-cancelled", true, executionUnavailable, "source_unavailable", context.Canceled, "unavailable", "source_unavailable"},
		{"revoked-after-publish", true, executionUnavailable, "source_unavailable", nil, "unavailable", "source_unavailable"},
		{"poisoned", false, executionReady, "", nil, "unavailable", "control_unavailable"},
		{"active", true, executionReading, "", nil, "unavailable", "control_unavailable"},
		{"unknown-reason", true, executionUnavailable, "PRIVATE_REASON", errors.New("PRIVATE_ERROR"), "unavailable", "control_unavailable"},
		{"expired", true, executionExpired, "queue_expired", context.Canceled, "expired", "queue_expired"},
		{"cancelled", true, executionCancelled, "cancelled", ErrProviderUnavailable, "cancelled", "cancelled"},
		{"interrupted", true, executionInterrupted, "interrupted", ErrProviderUnavailable, "interrupted", "interrupted"},
		{"accounting", true, executionFailed, "generation_failed", accountingFailure(ErrProviderUnavailable, context.Canceled), "failed", "accounting_failure"},
		{"committed-budget", true, executionFailed, "budget_exhausted", accountingFailure(ErrProviderUnavailable, context.Canceled), "failed", "budget_exhausted"},
		{"deadline", true, executionFailed, "generation_failed", context.DeadlineExceeded, "failed", "deadline"},
		{"cancel", true, executionFailed, "generation_failed", context.Canceled, "failed", "cancelled"},
		{"budget", true, executionFailed, "generation_failed", ErrGenerationBudget, "failed", "generation_limit"},
		{"rejected", true, executionFailed, "generation_failed", ErrStoryRejected, "failed", "story_rejected"},
		{"source", true, executionFailed, "generation_failed", ErrSourceUnavailable, "failed", "source_unavailable"},
		{"response", true, executionFailed, "generation_failed", ErrProviderResponse, "failed", "provider_response"},
		{"provider", true, executionFailed, "generation_failed", ErrProviderUnavailable, "failed", "provider_unavailable"},
		{"other", true, executionFailed, "generation_failed", errors.New("PRIVATE_ERROR"), "failed", "other_failure"},
	} {
		t.Run(row.name, func(t *testing.T) {
			s, r := workerDiagnosticOutcome(row.known, row.state, row.reason, row.err)
			if s != row.wantState || r != row.wantReason {
				t.Fatalf("%s/%s", s, r)
			}
		})
	}
}
