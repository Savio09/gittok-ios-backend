package walkthrough

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"testing"
)

// These tests are deliberately serial: the standard logger is process-global.
func captureEngineLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &output
}

func TestEngineDoesNotLogCallerIdentifiersSourcesOrValidationDiagnostics(t *testing.T) {
	for _, scenario := range []string{"source tools", "invalid draft"} {
		t.Run(scenario, func(t *testing.T) {
			output := captureEngineLogs(t)
			inv, _, draft, _ := engineInvestigation(t)
			cfg := engineConfig()
			wantCalls := 1
			wantErr := ErrStoryRejected
			if scenario == "source tools" {
				cfg.MaxCalls = 8
				wantCalls, wantErr = 3, ErrProviderUnavailable
			} else {
				if _, err := inv.Read("src/report.rs"); err != nil {
					t.Fatal(err)
				}
				// Valid acquired citations still reach the ordinary shape validator.
				draft.Scenes[1].StatementIDs = []string{"a", "m", "m", "r"}
			}
			calls := 0
			engine, err := NewEngine(cfg, engineLedger(t), WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				if scenario == "invalid draft" {
					return engineHTTP(t, engineCall(t, "submit_story", draft, "private-draft-call")), nil
				}
				switch calls {
				case 1:
					return engineHTTP(t, engineCall(t, "list_paths", map[string]any{"query": "src/", "limit": 10}, "private-list-call")), nil
				case 2:
					return engineHTTP(t, engineCall(t, "read_file", map[string]any{"path": "src/report.rs", "start_line": 1, "line_count": 4}, "private-read-call")), nil
				case 3:
					var request map[string]any
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Fatal(err)
					}
					// Prove the actual tool ran and its acquired bytes reached the next
					// provider turn; silent early refusal would not prove redaction.
					if !strings.Contains(engineJSON(t, request["input"]), "Report::new(totals)") {
						t.Fatal("source tool did not reach the engine continuation")
					}
					return nil, errors.New("PRIVATE_PROVIDER_ERROR_AND_CREDENTIAL")
				default:
					t.Fatal("unexpected paid retry")
					return nil, ErrProviderUnavailable
				}
			})}))
			if err != nil {
				t.Fatal(err)
			}
			accepted, err := engine.Run(context.Background(), "PRIVATE_CALLER_ID:credential-shaped-value", inv, nil)
			if !errors.Is(err, wantErr) || accepted.ID() != "" || calls != wantCalls {
				t.Fatalf("engine path changed: error=%v calls=%d", err, calls)
			}
			if output.Len() != 0 {
				t.Fatalf("engine bypassed structured diagnostics: %q", output.String())
			}
		})
	}
}
