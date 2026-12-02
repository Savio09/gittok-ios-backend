package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func assertComposedWorkerDiagnostics(t *testing.T, text, reason string, fake *serverFake) {
	t.Helper()
	id := ""
	queued, started, observed, accounting := 0, 0, 0, 0
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if cacheLookupEvent(t, record) != "" || composedReceiptRecord(t, record) {
			continue
		}
		event, _ := record["msg"].(string)
		if event == "http_request_completed" || event == "github_http_attempt_observed" {
			continue
		}
		allowed := "|time|level|msg|execution_id|"
		switch event {
		case "walkthrough_queued":
			queued++
		case "walkthrough_worker_started":
			started++
			allowed += "queue_wait_ms|"
		case "walkthrough_stage_completed":
			allowed += "stage|interval|duration_ms|"
		case "walkthrough_accounting_observed":
			accounting++
			allowed += "call_ordinal|role|control_revision|row_state|disposition|"
			ordinal, ordinalOK := record["call_ordinal"].(float64)
			revision, revisionOK := record["control_revision"].(float64)
			if !ordinalOK || ordinal < 1 || ordinal > 16 || !revisionOK || revision < 1 || (record["role"] != "writer" && record["role"] != "reviewer") {
				t.Fatalf("invalid acknowledged call: %+v", record)
			}
			switch record["row_state"] {
			case "held":
				allowed += "held_maximum_micros|review_required|global_review_required|"
				amount, ok := record["held_maximum_micros"].(float64)
				if !ok || amount <= 0 || (record["disposition"] != "reserved" && record["disposition"] != "unknown") {
					t.Fatalf("invalid hold: %+v", record)
				}
			case "settled":
				allowed += "recorded_micros|review_required|global_review_required|"
				amount, ok := record["recorded_micros"].(float64)
				if !ok || amount < 0 || (record["disposition"] != "settled" && record["disposition"] != "unknown") {
					t.Fatalf("invalid settlement: %+v", record)
				}
			case "not_reserved":
				if record["disposition"] != "not_reserved" {
					t.Fatalf("invalid absence: %+v", record)
				}
			default:
				t.Fatalf("unknown accounting state: %+v", record)
			}
			if record["row_state"] != "not_reserved" {
				if _, ok := record["review_required"].(bool); !ok {
					t.Fatal("missing review flag")
				}
				if _, ok := record["global_review_required"].(bool); !ok {
					t.Fatal("missing global review flag")
				}
			}
		case "walkthrough_accounting_unavailable":
			allowed += "reason|"
			if record["reason"] != "acknowledgement_failed" && record["reason"] != "projection_unavailable" {
				t.Fatalf("unbounded accounting failure: %+v", record)
			}
		case "walkthrough_execution_observed":
			observed++
			allowed += "control_state|reason|worker_started|provider_error_http_status|provider_http_attempts|provider_http_ms|provider_request_body_bytes|provider_body_bytes_read|"
			// The success and transport-error fixtures both lack a provider
			// HTTP error response. Only its bounded numeric sentinel is valid.
			if record["provider_error_http_status"] != float64(0) {
				t.Fatal("unexpected provider error HTTP status")
			}
			for _, key := range []string{"provider_http_attempts", "provider_http_ms", "provider_request_body_bytes", "provider_body_bytes_read"} {
				if value, ok := record[key].(float64); !ok || value < 0 {
					t.Fatalf("missing or invalid consumed provider aggregate %s", key)
				}
			}
			if record["provider_request_body_bytes"] != float64(fake.providerOffered.Load()) || record["provider_body_bytes_read"] != float64(fake.providerRead.Load()) {
				t.Fatalf("wrong composed byte totals: %+v", record)
			}
			wantAttempts := float64(2)
			if reason == "provider_unavailable" {
				wantAttempts = 1
			}
			if record["provider_http_attempts"] != wantAttempts || record["provider_request_body_bytes"].(float64) <= 0 {
				t.Fatalf("wrong actual provider attempts %+v", record)
			}
			if reason == "provider_unavailable" && record["provider_body_bytes_read"] != float64(0) {
				t.Fatal("transport failure invented response bytes")
			}
			if record["reason"] != reason {
				t.Fatalf("unexpected outcome %+v", record)
			}
		default:
			t.Fatalf("unrecognized diagnostic %s", event)
		}
		current, _ := record["execution_id"].(string)
		if _, err := hex.DecodeString(current); err != nil || len(current) != 32 {
			t.Fatal("not a generated execution ID")
		}
		if id == "" {
			id = current
		} else if id != current {
			t.Fatal("one execution lost correlation")
		}
		for key := range record {
			if !strings.Contains(allowed, "|"+key+"|") {
				t.Fatalf("unapproved field %s", key)
			}
		}
	}
	wantAccounting := 4
	if reason == "provider_unavailable" {
		wantAccounting = 2
	}
	if accounting != wantAccounting {
		t.Fatalf("accounting observations=%d want=%d", accounting, wantAccounting)
	}
	assertComposedGitHubDiagnostics(t, text, fake.github.Load())
	if queued != 1 || started != 1 || observed != 1 {
		t.Fatalf("missing/duplicate lifecycle %d/%d/%d", queued, started, observed)
	}
}

func TestComposedWorkerDiagnosticsProviderFailure(t *testing.T) {
	cfg := composedConfig(t)
	f := &serverFake{providerFailure: true}
	app, s, logs := startComposedServer(t, cfg, f)
	r, raw := composedRequest(t, s, "POST", "/v1/repos/owner/project/walkthrough", cfg.Auth.OperatorToken, "PRIVATE_CLIENT_ACTION")
	job := composedJob(t, r, raw)
	deadline := time.Now().Add(5 * time.Second)
	for job.State != "failed" {
		if time.Now().After(deadline) {
			t.Fatalf("failure not reached: %s", job.State)
		}
		time.Sleep(20 * time.Millisecond)
		r, raw = composedRequest(t, s, "GET", "/v1/walkthroughs/"+job.ID, cfg.Auth.OperatorToken, "")
		job = composedJob(t, r, raw)
	}
	s.Close()
	if err := app.close(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertComposedWorkerDiagnostics(t, logs.text(), "provider_unavailable", f)
	if f.paid.Load() != 1 {
		t.Fatal("provider failure was retried")
	}
	for _, secret := range []string{"PRIVATE_", cfg.Auth.OperatorToken, "test-provider-key", "owner/project"} {
		if strings.Contains(logs.text(), secret) {
			t.Fatalf("private value logged: %s", secret)
		}
	}
}
