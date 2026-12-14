package main

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/config"
)

func TestDurableReadinessComposition(t *testing.T) {
	cfg := composedConfig(t)
	fake := &serverFake{}
	app, server, logs := startComposedServer(t, cfg, fake)
	github, paid := fake.github.Load(), fake.paid.Load()
	for _, ready := range []bool{true, false} {
		if !ready {
			if err := app.close(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		status, body := http.StatusOK, `{"status":"ready"}`
		if !ready {
			status, body = http.StatusServiceUnavailable, `{"status":"unavailable"}`
		}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			response, raw := composedRequest(t, server, method, "/readyz?private-query", "", "")
			wantBody := body
			if method == http.MethodHead {
				wantBody = ""
			}
			if response.StatusCode != status || string(raw) != wantBody || response.Header.Get("Content-Type") != "application/json" || response.Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("%s ready=%v: status=%d headers=%v body=%q", method, ready, response.StatusCode, response.Header, raw)
			}
			if len(response.Header.Get("X-Request-ID")) != 32 {
				t.Fatal("readiness bypassed request correlation")
			}
		}
		response, raw := composedRequest(t, server, "GET", "/healthz", "", "")
		if response.StatusCode != 200 || string(raw) != `{"status":"ok"}` {
			t.Fatalf("liveness changed: %d %s", response.StatusCode, raw)
		}
	}
	response, _ := composedRequest(t, server, "POST", "/readyz", "", "")
	if response.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST readiness=%d", response.StatusCode)
	}
	for _, route := range []struct{ method, path string }{
		{"POST", "/v1/repos/owner/project/walkthrough"},
		{"GET", "/v1/walkthroughs/private-id"},
		{"POST", "/v1/walkthroughs/private-id/successor-advice"},
	} {
		response, _ := composedRequest(t, server, route.method, route.path, "", "")
		if response.StatusCode != http.StatusUnauthorized {
			t.Fatalf("protected %s=%d", route.path, response.StatusCode)
		}
	}
	if fake.github.Load() != github || fake.paid.Load() != paid {
		t.Fatal("operational reads made a source/provider call")
	}
	counts := map[float64]int{}
	for _, line := range strings.Split(strings.TrimSpace(logs.text()), "\n") {
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		if event["route"] == "GET /readyz" {
			counts[event["status"].(float64)]++
		}
	}
	if counts[200] != 2 || counts[503] != 2 || strings.Contains(logs.text(), "private-") {
		t.Fatalf("readiness diagnostic route/status/privacy mismatch: %v", counts)
	}
}

func TestDurableReadinessAbsentOutsideDurableMode(t *testing.T) {
	for _, mode := range []config.WalkthroughMode{config.WalkthroughDisabled, config.WalkthroughLegacy} {
		t.Run(string(mode), func(t *testing.T) {
			cfg := composedConfig(t)
			cfg.Walkthrough.Mode = mode
			cfg.Walkthrough.ArtifactPath, cfg.Walkthrough.ControlPath, cfg.Walkthrough.OperatorRevision = "", "", ""
			if mode == config.WalkthroughLegacy {
				cfg.Walkthrough.JournalPath = filepath.Join(filepath.Dir(cfg.Walkthrough.LedgerPath), "legacy.json")
			}
			_, server, _ := startComposedServer(t, cfg, &serverFake{})
			for _, method := range []string{"GET", "HEAD"} {
				response, _ := composedRequest(t, server, method, "/readyz", "", "")
				if response.StatusCode != http.StatusNotFound {
					t.Fatalf("%s /readyz=%d", method, response.StatusCode)
				}
			}
		})
	}
}
