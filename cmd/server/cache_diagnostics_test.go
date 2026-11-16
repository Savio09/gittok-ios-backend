package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func cacheLookupEvent(t *testing.T, record map[string]any) string {
	t.Helper()
	if record["msg"] != "preview_cache_lookup" {
		return ""
	}
	for k := range record {
		if k != "time" && k != "level" && k != "msg" && k != "phase" && k != "result" {
			t.Fatalf("unapproved cache field %s", k)
		}
	}
	phase, ok := record["phase"].(string)
	if !ok || phase != "request" && phase != "work" {
		t.Fatal("invalid cache phase")
	}
	result, ok := record["result"].(string)
	if !ok || result != "hit" && result != "miss" {
		t.Fatal("invalid cache result")
	}
	return phase + "/" + result
}

func TestComposedPreviewCacheDiagnostics(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "nil", true: "enabled"}[enabled], func(t *testing.T) {
			var logs safeLog
			var logger *slog.Logger
			if enabled {
				logger = slog.New(slog.NewJSONHandler(&logs, nil))
			}
			fake := &serverFake{}
			app, err := openApplication(context.Background(), composedConfig(t), logger, fake.options())
			if err != nil {
				t.Fatal(err)
			}
			defer app.close(context.Background())
			var bodies []string
			for range 2 {
				response := httptest.NewRecorder()
				app.server.Handler.ServeHTTP(response, httptest.NewRequest("GET", "/v1/repos/owner/project/preview", nil))
				if response.Code != 200 {
					t.Fatalf("preview status %d", response.Code)
				}
				bodies = append(bodies, response.Body.String())
			}
			if bodies[0] != bodies[1] || fake.paid.Load() != 0 {
				t.Fatal("diagnostics changed preview or spent provider budget")
			}
			var events []string
			for _, line := range strings.Split(strings.TrimSpace(logs.text()), "\n") {
				if line == "" {
					continue
				}
				var record map[string]any
				if err := json.Unmarshal([]byte(line), &record); err != nil {
					t.Fatal(err)
				}
				if event := cacheLookupEvent(t, record); event != "" {
					events = append(events, event)
				}
			}
			if enabled && !reflect.DeepEqual(events, []string{"request/miss", "work/miss", "request/hit"}) {
				t.Fatalf("missing composed lookup observations %v", events)
			}
			if !enabled && logs.text() != "" {
				t.Fatal("nil server logger enabled diagnostics")
			}
		})
	}
}
