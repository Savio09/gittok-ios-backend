package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/walkthrough"
)

// Validate the entire receipt schema even when interleaved with worker events.
func composedReceiptRecord(t *testing.T, r map[string]any) bool {
	t.Helper()
	if r["msg"] != "walkthrough_receipt_observed" {
		return false
	}
	allowed := "|time|level|msg|request_id|request_kind|receipt_id|receipt_state|execution_id|artifact_id|"
	for k := range r {
		if !strings.Contains(allowed, "|"+k+"|") {
			t.Fatalf("unexpected receipt field %s", k)
		}
	}
	for _, k := range []string{"request_id", "receipt_id", "execution_id", "artifact_id"} {
		v, exists := r[k]
		if !exists && (k == "execution_id" || k == "artifact_id") {
			continue
		}
		id, ok := v.(string)
		if _, err := hex.DecodeString(id); !ok || err != nil || len(id) != 32 || strings.ToLower(id) != id {
			t.Fatalf("invalid %s: %+v", k, r)
		}
	}
	if r["level"] != "INFO" || (r["request_kind"] != "start" && r["request_kind"] != "poll") {
		t.Fatalf("invalid receipt event %+v", r)
	}
	switch r["receipt_state"] {
	case "queued", "reading", "writing", "reviewing", "ready", "failed", "cancelled", "unavailable", "interrupted":
	default:
		t.Fatalf("invalid receipt state %+v", r)
	}
	if _, ok := r["artifact_id"]; ok && (r["receipt_state"] != "ready" || r["execution_id"] == nil) {
		t.Fatalf("artifact without release %+v", r)
	}
	return true
}
func composedReceiptRecords(t *testing.T, text string) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		if line == "" {
			continue
		}
		var r map[string]any
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		if composedReceiptRecord(t, r) {
			id := r["request_id"].(string)
			if out[id] != nil {
				t.Fatal("duplicate receipt observation")
			}
			out[id] = r
		}
	}
	return out
}
func TestComposedReceiptDiagnosticsAssociationReuseAndRestart(t *testing.T) {
	cfg := composedConfig(t)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	fake := &serverFake{beforePaid: func() { close(entered); <-release }}
	app, server, logs := startComposedServer(t, cfg, fake)
	expected := map[string]walkthrough.Job{}
	kinds := map[string]string{}
	request := func(method, path, key string) walkthrough.Job {
		r, raw := composedRequest(t, server, method, path, cfg.Auth.OperatorToken, key)
		job := composedJob(t, r, raw)
		expected[r.Header.Get("X-Request-ID")] = job
		kind := "poll"
		if method == "POST" {
			kind = "start"
		}
		kinds[r.Header.Get("X-Request-ID")] = kind
		return job
	}
	path := "/v1/repos/owner/project/walkthrough"
	first := request("POST", path, "PRIVATE_FIRST_ACTION")
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not enter")
	}
	retry := request("POST", path, "PRIVATE_FIRST_ACTION")
	joined := request("POST", path, "PRIVATE_JOIN_ACTION")
	active := request("GET", "/v1/walkthroughs/"+first.ID, "")
	if retry.ID != first.ID || joined.ID == first.ID || active.State == "ready" || fake.paid.Load() != 1 {
		t.Fatal("active reuse changed work")
	}
	unblock()
	deadline := time.Now().Add(5 * time.Second)
	for {
		first = request("GET", "/v1/walkthroughs/"+first.ID, "")
		if first.State == "ready" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not ready")
		}
		time.Sleep(100 * time.Millisecond)
	}
	request("GET", "/v1/walkthroughs/"+first.ID, "")
	request("POST", path, "PRIVATE_FIRST_ACTION")
	reused := request("POST", path, "PRIVATE_REUSE_ACTION")
	if reused.ID == first.ID || reused.State != "ready" || fake.paid.Load() != 2 {
		t.Fatal("ready reuse changed work")
	}
	server.Close()
	if err := app.close(context.Background()); err != nil {
		t.Fatal(err)
	}
	records := composedReceiptRecords(t, logs.text())
	if len(records) != len(expected) {
		t.Fatalf("associations=%d want=%d", len(records), len(expected))
	}
	execution, artifact := "", ""
	for id, job := range expected {
		r := records[id]
		if r["receipt_id"] != job.ID || r["receipt_state"] != job.State || r["request_kind"] != kinds[id] {
			t.Fatalf("response association mismatch: %+v job=%+v", r, job)
		}
		e, _ := r["execution_id"].(string)
		if e == "" || e == job.ID {
			t.Fatal("receipt/execution identities conflated")
		}
		if execution == "" {
			execution = e
		}
		if execution != e {
			t.Fatal("reuse lost execution association")
		}
		if job.State == "ready" {
			a, _ := r["artifact_id"].(string)
			if a == "" {
				t.Fatal("released artifact missing")
			}
			if artifact == "" {
				artifact = a
			}
			if artifact != a {
				t.Fatal("reuse lost artifact association")
			}
		} else if r["artifact_id"] != nil {
			t.Fatal("active receipt claimed artifact")
		}
	}
	completions := 0
	for _, line := range strings.Split(strings.TrimSpace(logs.text()), "\n") {
		var r map[string]any
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		if r["msg"] == "http_request_completed" && expected[r["request_id"].(string)].ID != "" {
			completions++
		}
	}
	if completions != len(expected) {
		t.Fatal("HTTP correlation missing")
	}
	for _, marker := range []string{"PRIVATE_", cfg.Auth.OperatorToken, "owner/project", "Source description", "test-provider-key"} {
		if strings.Contains(logs.text(), marker) {
			t.Fatal("private marker in logs")
		}
	}
	_, restarted, restartLogs := startComposedServer(t, cfg, fake)
	r, raw := composedRequest(t, restarted, "POST", path, cfg.Auth.OperatorToken, "PRIVATE_FIRST_ACTION")
	restored := composedJob(t, r, raw)
	record := composedReceiptRecords(t, restartLogs.text())[r.Header.Get("X-Request-ID")]
	if restored.ID != first.ID || record["execution_id"] != execution || record["artifact_id"] != artifact || fake.paid.Load() != 2 {
		t.Fatal("restart correlation changed")
	}
}
