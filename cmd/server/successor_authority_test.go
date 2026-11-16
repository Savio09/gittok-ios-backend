package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/walkthrough"
)

func TestComposedSuccessorAuthorityBindsNewNumericRepositoryAndReplays(t *testing.T) {
	cfg := composedConfig(t)
	first, second := &serverFake{}, &serverFake{}
	var repoID atomic.Int64
	repoID.Store(42)
	opts := first.options()
	opts.github = append(opts.github, githubclient.WithHTTPClient(&http.Client{Transport: serverRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/repos/owner/project" {
			first.github.Add(1)
			return fakeServerJSON(map[string]any{"id": repoID.Load(), "owner": map[string]string{"login": "owner"}, "name": "project", "full_name": "owner/project", "private": false, "default_branch": "main", "description": "Source description"}), nil
		}
		return first.source(r)
	})}))
	opts.engine = []walkthrough.EngineOption{walkthrough.WithHTTPClient(&http.Client{Transport: serverRoundTrip(func(r *http.Request) (*http.Response, error) {
		if repoID.Load() == 42 {
			return first.provider(r)
		}
		return second.provider(r)
	})})}
	logs := &safeLog{}
	var app *serverApplication
	open := func() {
		var err error
		app, err = openApplication(context.Background(), cfg, slog.New(slog.NewJSONHandler(logs, nil)), opts)
		if err != nil {
			t.Fatal(err)
		}
	}
	closeApp := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := app.close(ctx); err != nil {
			t.Fatal(err)
		}
	}
	open()
	defer func() {
		if app != nil {
			closeApp()
		}
	}()
	request := func(method, path, body, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+cfg.Auth.OperatorToken)
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		app.server.Handler.ServeHTTP(githubDeadlineRecorder{w}, req)
		return w
	}
	waitReady := func(id string) walkthrough.Job {
		deadline := time.Now().Add(5 * time.Second)
		for {
			w := request("GET", "/v1/walkthroughs/"+id, "", "")
			job := composedJob(t, w.Result(), w.Body.Bytes())
			if job.State == "ready" {
				return job
			}
			if time.Now().After(deadline) {
				t.Fatalf("worker did not become ready: %s", job.State)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	aResponse := request("POST", "/v1/repos/owner/project/walkthrough", "{}", "successor-original-key")
	a := composedJob(t, aResponse.Result(), aResponse.Body.Bytes())
	a = waitReady(a.ID)
	if a.GitHubID != 42 {
		t.Fatal("first numeric identity")
	}
	closeApp()
	app = nil
	repoID.Store(43)
	open()
	priorLedger, err := os.ReadFile(cfg.Walkthrough.LedgerPath)
	if err != nil {
		t.Fatal(err)
	}
	advice := request("POST", "/v1/walkthroughs/"+a.ID+"/successor-advice", `{"expected_github_id":43}`, "")
	var eligibility struct {
		Decision string `json:"decision"`
	}
	if advice.Code != 200 || json.Unmarshal(advice.Body.Bytes(), &eligibility) != nil || eligibility.Decision != "eligible" {
		t.Fatalf("conclusive changed-source advice: %d %s", advice.Code, advice.Body.String())
	}
	if now, err := os.ReadFile(cfg.Walkthrough.LedgerPath); err != nil || !bytes.Equal(priorLedger, now) {
		t.Fatal("advice changed accounting")
	}
	body := fmt.Sprintf(`{"request_version":2,"predecessor_receipt_id":%q,"expected_github_id":43}`, a.ID)
	created := request("POST", "/v1/repos/owner/project/walkthrough", body, "successor-new-key-43")
	if created.Code != 200 && created.Code != 202 {
		t.Fatalf("versioned explicit child was not accepted: %d %s", created.Code, created.Body.String())
	}
	b := composedJob(t, created.Result(), created.Body.Bytes())
	association := composedReceiptRecords(t, logs.text())[created.Header().Get("X-Request-ID")]
	if association["receipt_id"] != b.ID || association["request_kind"] != "start" || association["receipt_state"] != b.State {
		t.Fatal("v2 generation lost association")
	}
	b = waitReady(b.ID)
	if b.ID == a.ID || b.GitHubID != 43 || b.Preview == nil || b.Preview.GitHubID != 43 || first.paid.Load() != 2 || second.paid.Load() != 2 {
		t.Fatal("child did not bind distinct43 publication")
	}
	closeApp()
	app = nil
	open()
	ledger, err := os.ReadFile(cfg.Walkthrough.LedgerPath)
	if err != nil {
		t.Fatal(err)
	}
	sourceCalls := first.github.Load()
	for _, tc := range []struct {
		key, body, id string
		repo          int64
	}{{"successor-original-key", "{}", a.ID, 42}, {"successor-new-key-43", body, b.ID, 43}} {
		w := request("POST", "/v1/repos/owner/project/walkthrough", tc.body, tc.key)
		job := composedJob(t, w.Result(), w.Body.Bytes())
		if job.ID != tc.id || job.GitHubID != tc.repo {
			t.Fatal("replay changed action history")
		}
	}
	// Ready B may recheck current visibility; old A must not reacquire or regenerate.
	if first.paid.Load() != 2 || second.paid.Load() != 2 || first.github.Load() > sourceCalls+1 {
		t.Fatal("replay caused replacement work")
	}
	if now, err := os.ReadFile(cfg.Walkthrough.LedgerPath); err != nil || !bytes.Equal(ledger, now) {
		t.Fatal("replay changed ledger")
	}
	conflict := request("POST", "/v1/repos/owner/project/walkthrough", body, "successor-competing-key")
	if conflict.Code != 409 || !strings.Contains(conflict.Body.String(), `"successor_exists"`) {
		t.Fatal("parent fork was not a typed conflict", conflict.Code)
	}
}
