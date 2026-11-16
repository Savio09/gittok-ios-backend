package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func assertComposedGitHubDiagnostics(t *testing.T, text string, want int64) {
	t.Helper()
	ids := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		var r map[string]any
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		if r["msg"] != "github_http_attempt_observed" {
			continue
		}
		allowed := "|time|level|msg|github_attempt_id|scheduler_wait_ms|transport_ms|body_read_ms|body_bytes_read|status_class|completion|read_failed|close_failed|"
		for k := range r {
			if !strings.Contains(allowed, "|"+k+"|") {
				t.Fatalf("unapproved GitHub field %s", k)
			}
		}
		id, _ := r["github_attempt_id"].(string)
		if _, err := hex.DecodeString(id); err != nil || len(id) != 32 || strings.ToLower(id) != id || ids[id] {
			t.Fatal("invalid/duplicate physical attempt ID")
		}
		ids[id] = true
		for _, key := range []string{"scheduler_wait_ms", "transport_ms", "body_read_ms", "body_bytes_read"} {
			if v, ok := r[key].(float64); !ok || v < 0 {
				t.Fatalf("invalid numeric GitHub field %s", key)
			}
		}
		if r["completion"] != "body_closed" || r["status_class"] != "2xx" || r["read_failed"] != false || r["close_failed"] != false {
			t.Fatalf("wrong composed source outcome %+v", r)
		}
	}
	if int64(len(ids)) != want || want == 0 {
		t.Fatalf("missing/duplicate physical GitHub observations: got%d want%d", len(ids), want)
	}
}

type githubDeadlineRecorder struct{ *httptest.ResponseRecorder }

func (githubDeadlineRecorder) SetReadDeadline(time.Time) error  { return nil }
func (githubDeadlineRecorder) SetWriteDeadline(time.Time) error { return nil }

type composedGitHubHandler struct {
	slog.Handler
	before func(context.Context, slog.Record)
}

func (h composedGitHubHandler) Handle(ctx context.Context, r slog.Record) error {
	h.before(ctx, r)
	return h.Handler.Handle(ctx, r)
}
func (h composedGitHubHandler) WithAttrs(a []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(a)
	return h
}
func (h composedGitHubHandler) WithGroup(g string) slog.Handler {
	h.Handler = h.Handler.WithGroup(g)
	return h
}

func TestComposedGitHubDiagnosticsBlockedSinkRetainsDurableOwner(t *testing.T) {
	cfg := composedConfig(t)
	f := &serverFake{}
	var logs safeLog
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var once sync.Once
	logger := slog.New(composedGitHubHandler{Handler: slog.NewJSONHandler(&logs, nil), before: func(ctx context.Context, r slog.Record) {
		if r.Message == "github_http_attempt_observed" {
			if ctx != context.Background() {
				t.Error("source context reached sink")
			}
			once.Do(func() { close(entered); <-release })
		}
	}})
	app, err := openApplication(context.Background(), cfg, logger, f.options())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		unblock()
		if err := app.close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	req := httptest.NewRequest("POST", "/v1/repos/owner/project/walkthrough", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+cfg.Auth.OperatorToken)
	req.Header.Set("Idempotency-Key", "PRIVATE_SOURCE_ACTION")
	done := make(chan struct{})
	go func() {
		defer close(done)
		app.server.Handler.ServeHTTP(githubDeadlineRecorder{httptest.NewRecorder()}, req)
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("source logger not entered")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if err := app.close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("source logger detached owner: %v", err)
	}
	limits := generation.LedgerLimits{WindowID: cfg.Walkthrough.WindowID, MaxWindowMicros: cfg.Walkthrough.WindowBudgetMicros, MaxReservations: 1024}
	if ledger, err := generation.OpenLedger(cfg.Walkthrough.LedgerPath, limits, time.Now); !errors.Is(err, generation.ErrLedgerLocked) {
		if ledger != nil {
			ledger.Close()
		}
		t.Fatalf("source owner released ledger: %v", err)
	}
	client, err := githubclient.NewPublic("", githubclient.WithScheduler(app.scheduler), githubclient.WithHTTPClient(&http.Client{Transport: serverRoundTrip(f.source)}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GetRepo(context.Background(), "owner", "project"); err != nil {
		t.Fatal("scheduler unavailable before source return", err)
	}
	unblock()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("source handler did not return")
	}
	if err := app.close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.paid.Load() != 0 {
		t.Fatal("shutdown admitted provider work")
	}
	// The independent uninstrumented capacity probe above is intentionally absent.
	assertComposedGitHubDiagnostics(t, logs.text(), f.github.Load()-1)
}

func TestComposedGitHubDiagnosticsDiscoveryPreviewStartupAndNil(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "nil", true: "enabled"}[enabled], func(t *testing.T) {
			cfg := composedConfig(t)
			cfg.PublicToken = "ghp_PRIVATE_CREDENTIAL"
			f := &serverFake{}
			var logs, untrusted safeLog
			var logger *slog.Logger
			if enabled {
				logger = slog.New(slog.NewJSONHandler(&logs, nil))
			}
			opts := f.options()
			opts.github = append(opts.github, githubclient.WithHTTPDiagnostics(slog.New(slog.NewJSONHandler(&untrusted, nil))), githubclient.WithHTTPClient(&http.Client{Transport: serverRoundTrip(func(r *http.Request) (*http.Response, error) {
				var response *http.Response
				var err error
				switch r.URL.Path {
				case "/rate_limit":
					f.github.Add(1)
					response = fakeServerJSON(map[string]any{})
				case "/search/repositories":
					f.github.Add(1)
					response = fakeServerJSON(map[string]any{"total_count": 0, "incomplete_results": false, "items": []any{}})
				default:
					response, err = f.source(r)
				}
				if response != nil {
					response.Header.Set("X-OAuth-Scopes", "")
				}
				return response, err
			})}))
			app, err := openApplication(context.Background(), cfg, logger, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer app.close(context.Background())
			if f.github.Load() != 2 {
				t.Fatalf("startup credential checks changed %d", f.github.Load())
			}
			for _, path := range []string{"/v1/repos/search?q=PRIVATE", "/v1/repos/owner/project/preview"} {
				recorder := httptest.NewRecorder()
				app.server.Handler.ServeHTTP(recorder, httptest.NewRequest("GET", path, nil))
				if recorder.Code != 200 {
					t.Fatalf("source route %s: %d", path, recorder.Code)
				}
			}
			if err := app.close(context.Background()); err != nil {
				t.Fatal(err)
			}
			if untrusted.text() != "" {
				t.Fatal("injected logger replaced server logger")
			}
			if enabled {
				assertComposedGitHubDiagnostics(t, logs.text(), f.github.Load())
			} else if logs.text() != "" {
				t.Fatal("nil server logger enabled telemetry")
			}
			for _, secret := range []string{"PRIVATE", "owner/project", cfg.Auth.OperatorToken} {
				if strings.Contains(logs.text(), secret) {
					t.Fatal("source diagnostics leaked private material")
				}
			}
			if f.paid.Load() != 0 {
				t.Fatal("ordinary source diagnostics invoked provider")
			}
		})
	}
}
