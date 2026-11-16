package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/walkthrough"
	"log/slog"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestComposedSuccessorAdviceIsBoundedSourceFreeAndObservationOnly(t *testing.T) {
	cfg := composedConfig(t)
	fake := &serverFake{}
	logs := &safeLog{}
	app, err := openApplication(context.Background(), cfg, slog.New(slog.NewJSONHandler(logs, nil)), fake.options())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	request := func(method, path, body, token, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		app.server.Handler.ServeHTTP(githubDeadlineRecorder{w}, req)
		return w
	}
	created := request("POST", "/v1/repos/owner/project/walkthrough", "{}", cfg.Auth.OperatorToken, "advice-original-action")
	job := composedJob(t, created.Result(), created.Body.Bytes())
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.text(), `"msg":"walkthrough_execution_observed"`) {
		if time.Now().After(deadline) {
			t.Fatal("worker did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	before, err := os.ReadFile(cfg.Walkthrough.LedgerPath)
	if err != nil {
		t.Fatal(err)
	}
	paid, github := fake.paid.Load(), fake.github.Load()
	beforeAssociations := len(composedReceiptRecords(t, logs.text()))
	path := "/v1/walkthroughs/" + job.ID + "/successor-advice"
	denied := request("POST", path, `{"expected_github_id":12}`, "", "")
	if denied.Code != 401 {
		t.Fatalf("advice auth status = %d", denied.Code)
	}
	got := request("POST", path, `{"expected_github_id":12}`, cfg.Auth.OperatorToken, "")
	if got.Code != 200 {
		t.Fatalf("advice status = %d: %s", got.Code, got.Body.String())
	}
	raw := got.Body.Bytes()
	sum := sha256.Sum256(raw)
	if len(raw) > 2048 || got.Header().Get("GitTok-Action-Advice-SHA256") != hex.EncodeToString(sum[:]) || got.Header().Get("Cache-Control") != "no-store" || got.Result().ContentLength != int64(len(raw)) {
		t.Fatalf("advice response bounds: %v", got.Header())
	}
	var advice struct {
		Version     int    `json:"version"`
		Decision    string `json:"decision"`
		Reason      string `json:"reason"`
		ExpectedID  int64  `json:"expected_github_id"`
		Predecessor struct {
			ID           string `json:"id"`
			DurableState string `json:"durable_state"`
			GitHubID     int64  `json:"github_id"`
		} `json:"predecessor"`
	}
	if err := json.Unmarshal(raw, &advice); err != nil {
		t.Fatal(err)
	}
	if advice.Version != 1 || advice.Decision != "refused" || advice.Reason != "use_existing" || advice.ExpectedID != 12 || advice.Predecessor.ID != job.ID || advice.Predecessor.DurableState != "ready" || advice.Predecessor.GitHubID != 12 {
		t.Fatalf("advice facts: %s", raw)
	}
	for _, secret := range []string{"Source description", "Project receives", "preview", "source_context", cfg.Auth.OperatorToken, "advice-original-action"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("private advice field: %s", secret)
		}
	}
	after, err := os.ReadFile(cfg.Walkthrough.LedgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) || fake.paid.Load() != paid || fake.github.Load() != github {
		t.Fatal("same-identity advice performed work or mutated accounting")
	}
	if len(composedReceiptRecords(t, logs.text())) != beforeAssociations {
		t.Fatal("advice emitted receipt association")
	}
	if !strings.Contains(logs.text(), `POST /v1/walkthroughs/{id}/successor-advice`) {
		t.Fatal("advice missing route telemetry")
	}
}

func TestComposedSuccessorAdviceUnavailableOutsideDurableMode(t *testing.T) {
	cfg := composedConfig(t)
	verifier, err := auth.New(cfg.Auth, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, service := range []*walkthrough.Service{nil, {}} {
		handler := newAuthenticatedRouter(nil, nil, verifier, service.Handler())
		req := httptest.NewRequest("POST", "/v1/walkthroughs/"+strings.Repeat("a", 32)+"/successor-advice", strings.NewReader(`{"expected_github_id":43}`))
		req.Header.Set("Authorization", "Bearer "+cfg.Auth.OperatorToken)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != 503 {
			t.Fatalf("unconfigured/legacy advice status %d", w.Code)
		}
	}
}
