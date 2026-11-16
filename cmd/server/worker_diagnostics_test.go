package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func assertComposedWorkerDiagnostics(t *testing.T, text, reason string) {
	t.Helper()
	id := ""
	queued, started, observed := 0, 0, 0
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		event, _ := record["msg"].(string)
		if event == "http_request_completed" {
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
		case "walkthrough_execution_observed":
			observed++
			allowed += "control_state|reason|worker_started|"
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
	assertComposedWorkerDiagnostics(t, logs.text(), "provider_unavailable")
	if f.paid.Load() != 1 {
		t.Fatal("provider failure was retried")
	}
	for _, secret := range []string{"PRIVATE_", cfg.Auth.OperatorToken, "test-provider-key", "owner/project"} {
		if strings.Contains(logs.text(), secret) {
			t.Fatalf("private value logged: %s", secret)
		}
	}
}
