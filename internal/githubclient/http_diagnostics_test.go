package githubclient

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type httpDiagnosticLog struct {
	sync.Mutex
	bytes.Buffer
}

func (b *httpDiagnosticLog) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.Write(p)
}
func (b *httpDiagnosticLog) text() string { b.Lock(); defer b.Unlock(); return b.Buffer.String() }
func httpDiagnosticRecords(t *testing.T, b *httpDiagnosticLog) []map[string]any {
	t.Helper()
	var records []map[string]any
	ids := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(b.text()), "\n") {
		if line == "" {
			continue
		}
		var r map[string]any
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		allowed := "|time|level|msg|github_attempt_id|scheduler_wait_ms|transport_ms|body_read_ms|body_bytes_read|status_class|completion|read_failed|close_failed|"
		for k := range r {
			if !strings.Contains(allowed, "|"+k+"|") {
				t.Fatalf("unapproved field %s", k)
			}
		}
		if r["msg"] != "github_http_attempt_observed" {
			t.Fatal("wrong event")
		}
		id, _ := r["github_attempt_id"].(string)
		if _, err := hex.DecodeString(id); err != nil || len(id) != 32 || id != strings.ToLower(id) || ids[id] {
			t.Fatal("invalid/reused ID")
		}
		ids[id] = true
		for _, key := range []string{"scheduler_wait_ms", "transport_ms", "body_read_ms", "body_bytes_read"} {
			if v, ok := r[key].(float64); !ok || v < 0 {
				t.Fatalf("invalid %s", key)
			}
		}
		records = append(records, r)
	}
	if strings.Contains(b.text(), "PRIVATE") {
		t.Fatal("private HTTP material logged")
	}
	return records
}

type diagnosticTestBody struct {
	data                 []byte
	now                  *time.Time
	reads, bytes, closes int
	partial, closeError  bool
}

func (b *diagnosticTestBody) Read(p []byte) (int, error) {
	b.reads++
	*b.now = b.now.Add(3 * time.Millisecond)
	n := copy(p, b.data)
	b.data = b.data[n:]
	b.bytes += n
	if b.partial {
		return n, errors.New("PRIVATE_READ")
	}
	if len(b.data) == 0 {
		return n, io.EOF
	}
	return n, nil
}
func (b *diagnosticTestBody) Close() error {
	b.closes++
	*b.now = b.now.Add(19 * time.Second)
	if b.closeError {
		return errors.New("PRIVATE_CLOSE")
	}
	return nil
}

type diagnosticDecode struct{ now *time.Time }

func (d *diagnosticDecode) UnmarshalJSON([]byte) error {
	*d.now = d.now.Add(29 * time.Second)
	return nil
}

func TestHTTPDiagnosticsActualClientBoundariesAndInvariance(t *testing.T) {
	for _, scenario := range []string{"valid", "transport", "nil-response", "nil-body", "partial", "oversized", "malformed", "404", "429", "500", "policy", "redirect", "refused-redirect", "close-error"} {
		t.Run(scenario, func(t *testing.T) {
			var baseline []int
			var baselineError string
			for _, enabled := range []bool{false, true} {
				now := time.Unix(100, 0)
				var logs httpDiagnosticLog
				var logger *slog.Logger
				if enabled {
					logger = slog.New(slog.NewJSONHandler(&logs, nil))
				}
				var bodies []*diagnosticTestBody
				calls := 0
				c, err := NewPublic("ghp_PRIVATE_CREDENTIAL", WithHTTPDiagnostics(logger), WithMaxRetries(0), WithHTTPClient(&http.Client{Transport: testBudgetTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					now = now.Add(7 * time.Millisecond)
					if scenario == "transport" {
						return nil, errors.New("PRIVATE_TRANSPORT")
					}
					if scenario == "nil-response" {
						return nil, nil
					}
					status, payload := 200, `{"message":"PRIVATE_é"}`
					headers := http.Header{"X-Oauth-Scopes": {""}, "Private-Header": {"PRIVATE_VALUE"}}
					switch scenario {
					case "oversized":
						payload = strings.Repeat(" ", 100)
					case "malformed":
						payload = "PRIVATE_INVALID_JSON"
					case "partial":
						payload = `{"unfinished":`
					case "404":
						status = 404
					case "429":
						status = 429
					case "500":
						status = 500
					case "policy":
						headers.Set("X-OAuth-Scopes", "PRIVATE_SCOPE")
					case "redirect", "refused-redirect":
						if calls == 1 {
							status = 302
							headers.Set("Location", "/PRIVATE_REDIRECT")
							if scenario == "refused-redirect" {
								headers.Set("Location", "https://PRIVATE.invalid/PRIVATE_PATH")
							}
						}
					}
					body := &diagnosticTestBody{data: []byte(payload), now: &now, partial: scenario == "partial", closeError: scenario == "close-error"}
					bodies = append(bodies, body)
					response := &http.Response{StatusCode: status, Header: headers, Body: body, ContentLength: 987654321, Request: r}
					if status == 302 {
						response.ContentLength = -1
					}
					if scenario == "nil-body" {
						response.Body = nil
						response.ContentLength = 0
					}
					return response, nil
				})}))
				if err != nil {
					t.Fatal(err)
				}
				if c.diagnostics != nil {
					c.diagnostics.now = func() time.Time { return now }
				}
				budget := NewRequestBudget(4, 64)
				err = c.get(budget.Context(context.WithValue(context.Background(), struct{}{}, "PRIVATE_CONTEXT")), "/PRIVATE_OWNER/PRIVATE_REPO?PRIVATE_QUERY", &diagnosticDecode{now: &now})
				errText := ""
				if err != nil {
					errText = err.Error()
				}
				observations := []int{calls, budget.AttemptsUsed()}
				for _, b := range bodies {
					observations = append(observations, b.reads, b.bytes, b.closes)
				}
				if !enabled {
					baseline = observations
					baselineError = errText
					if logs.text() != "" {
						t.Fatal("disabled diagnostic")
					}
					continue
				}
				if !reflect.DeepEqual(baseline, observations) || baselineError != errText {
					t.Fatal("diagnostics changed HTTP/budget/outcome")
				}
				records := httpDiagnosticRecords(t, &logs)
				if len(records) != calls {
					t.Fatalf("physical events %d calls%d", len(records), calls)
				}
				for n, r := range records {
					status := "2xx"
					switch scenario {
					case "transport", "nil-response":
						status = "none"
					case "404", "429":
						status = "4xx"
					case "500":
						status = "5xx"
					case "redirect", "refused-redirect":
						if n == 0 {
							status = "3xx"
						}
					}
					if r["status_class"] != status {
						t.Fatalf("wrong status class %+v", r)
					}
					wantRead, wantBytes := float64(0), float64(0)
					completion := "body_closed"
					if scenario == "transport" {
						completion = "transport_error"
					} else if scenario == "nil-response" || scenario == "nil-body" {
						completion = "no_body"
					} else {
						wantRead = float64(bodies[n].reads * 3)
						wantBytes = float64(bodies[n].bytes)
					}
					if r["transport_ms"] != float64(7) || r["scheduler_wait_ms"] != float64(0) || r["body_read_ms"] != wantRead || r["body_bytes_read"] != wantBytes || r["completion"] != completion || r["read_failed"] != (scenario == "partial") || r["close_failed"] != (scenario == "close-error") {
						t.Fatalf("wrong measured boundary %s: %+v", scenario, r)
					}
				}
				if scenario == "oversized" && records[0]["body_bytes_read"] != float64(65) {
					t.Fatal("lost oversize detection byte")
				}
				if scenario == "404" || scenario == "429" || scenario == "policy" {
					if records[0]["body_bytes_read"] != float64(0) {
						t.Fatal("read rejected/unread body")
					}
				}
			}
		})
	}
}

func TestHTTPDiagnosticsSeparatesSchedulerBackoffAndParsing(t *testing.T) {
	var logs httpDiagnosticLog
	now := time.Unix(100, 0)
	s := testScheduler(t)
	s.now = func() time.Time { now = now.Add(11 * time.Millisecond); return now }
	calls := 0
	var before []time.Time
	var bodies []*diagnosticTestBody
	c := New("", WithHTTPDiagnostics(slog.New(slog.NewJSONHandler(&logs, nil))), WithScheduler(s), WithMaxRetries(1), WithHTTPClient(&http.Client{Transport: testBudgetTransport(func(*http.Request) (*http.Response, error) {
		before = append(before, now)
		calls++
		now = now.Add(7 * time.Millisecond)
		status := 200
		if calls == 1 {
			status = 500
		}
		b := &diagnosticTestBody{data: []byte(`{"message":"PRIVATE_MESSAGE"}`), now: &now}
		bodies = append(bodies, b)
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: b}, nil
	})}))
	c.diagnostics.now = func() time.Time { return now }
	var afterBackoff time.Time
	c.sleep = func(time.Duration) { now = now.Add(47 * time.Second); afterBackoff = now }
	start := now
	if err := c.get(NewRequestBudget(2, 1024).Context(context.Background()), "/PRIVATE_PATH", &diagnosticDecode{now: &now}); err != nil {
		t.Fatal(err)
	}
	records := httpDiagnosticRecords(t, &logs)
	if len(records) != 2 {
		t.Fatal("retry not physical")
	}
	for n, r := range records {
		since := start
		if n == 1 {
			since = afterBackoff
		}
		if r["scheduler_wait_ms"] != float64(before[n].Sub(since))/float64(time.Millisecond) || r["transport_ms"] != float64(7) || r["body_read_ms"] != float64(bodies[n].reads*3) {
			t.Fatalf("scheduler/backoff/parsing leaked: %+v", r)
		}
	}
}

func TestHTTPDiagnosticsBackwardClockClampsActualBoundaries(t *testing.T) {
	var logs httpDiagnosticLog
	c := New("", WithHTTPDiagnostics(slog.New(slog.NewJSONHandler(&logs, nil))), WithHTTPClient(&http.Client{Transport: testBudgetTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}))
	now := time.Unix(100, 0)
	c.diagnostics.now = func() time.Time { now = now.Add(-time.Second); return now }
	var v any
	if err := c.get(context.Background(), "/PRIVATE_PATH", &v); err != nil {
		t.Fatal(err)
	}
	records := httpDiagnosticRecords(t, &logs)
	if len(records) != 1 || records[0]["transport_ms"] != float64(0) || records[0]["body_read_ms"] != float64(0) {
		t.Fatalf("negative interval exposed: %+v", records)
	}
}
