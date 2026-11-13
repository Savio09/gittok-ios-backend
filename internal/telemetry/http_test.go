package telemetry

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func readEvent(t *testing.T, logs *bytes.Buffer) map[string]any {
	t.Helper()
	var event map[string]any
	decoder := json.NewDecoder(logs)
	if err := decoder.Decode(&event); err != nil {
		t.Fatalf("completion event: %v", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		t.Fatalf("expected one event, got %v (%v)", extra, err)
	}
	for _, key := range []string{"time", "level", "msg", "request_id", "method", "route", "status", "bytes", "duration_ms", "outcome"} {
		if _, ok := event[key]; !ok {
			t.Errorf("missing %s", key)
		}
	}
	if len(event) != 10 {
		t.Errorf("unexpected event fields: %v", event)
	}
	if event["msg"] != "http_request_completed" {
		t.Errorf("event = %v", event)
	}
	if elapsed, ok := event["duration_ms"].(float64); !ok || elapsed < 0 {
		t.Errorf("duration = %v", event["duration_ms"])
	}
	return event
}

func TestHTTPGeneratedCorrelationAndSafeRoute(t *testing.T) {
	var logs bytes.Buffer
	var contextIDs []string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/{owner}/{name}", func(w http.ResponseWriter, r *http.Request) {
		contextIDs = append(contextIDs, RequestID(r.Context()))
		if r.PathValue("owner") != "private-owner" {
			t.Error("route parameters lost")
		}
		w.Write([]byte("response-source-secret"))
	})
	h := HTTP(slog.New(slog.NewJSONHandler(&logs, nil)), mux, "GET /repos/{owner}/{name}")
	var previous string
	for range 2 {
		req := httptest.NewRequest("GET", "http://private-host/repos/private-owner/private-repo?token=query-secret", strings.NewReader("body-secret"))
		req.Header.Set("Authorization", "Bearer auth-secret")
		req.Header.Set("Cookie", "cookie-secret")
		req.Header.Set("X-Request-ID", "forged-id-secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		raw := logs.String()
		for _, secret := range []string{"private-host", "private-owner", "private-repo", "query-secret", "body-secret", "auth-secret", "cookie-secret", "forged-id-secret", "response-source-secret"} {
			if strings.Contains(raw, secret) {
				t.Errorf("logged sensitive value %q", secret)
			}
		}
		event := readEvent(t, &logs)
		id := w.Header().Get("X-Request-ID")
		decoded, err := hex.DecodeString(id)
		if err != nil || len(decoded) != 16 || id == previous || id != contextIDs[len(contextIDs)-1] || id != event["request_id"] {
			t.Fatalf("invalid correlation %q, %v", id, event)
		}
		previous = id
		if event["route"] != "GET /repos/{owner}/{name}" || event["method"] != "GET" || event["status"] != float64(200) || event["bytes"] != float64(len("response-source-secret")) || event["outcome"] != "completed" {
			t.Errorf("event = %v", event)
		}
	}
	if RequestID(context.Background()) != "" {
		t.Error("unrelated context has request ID")
	}
}

func TestHTTPUnsafePatternsAndMethodsCollapse(t *testing.T) {
	for _, tc := range []struct{ name, method, path, pattern, route, loggedMethod string }{
		{"missing", "GET", "/path-secret", "GET /known", "unmatched", "GET"},
		{"unknown method", "METHOD-SECRET", "/known", "/known", "/known", "other"},
		// ServeMux CONNECT redirects can put raw URL.Path into Request.Pattern.
		{"connect redirect", "CONNECT", "/private-owner", "/{owner}/", "unmatched", "CONNECT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			mux := http.NewServeMux()
			mux.HandleFunc(tc.pattern, func(w http.ResponseWriter, r *http.Request) {})
			h := HTTP(slog.New(slog.NewJSONHandler(&logs, nil)), mux, tc.pattern)
			req := httptest.NewRequest(tc.method, "http://private-host"+tc.path+"?query-secret", nil)
			// Construct a CONNECT URL explicitly: its usual request target is an authority.
			if tc.method == http.MethodConnect {
				req.URL.Host = "private-host"
				req.URL.Path = tc.path
				req.URL.RawQuery = "query-secret"
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if tc.method == http.MethodConnect && w.Code != http.StatusTemporaryRedirect {
				t.Fatalf("expected CONNECT redirect, got %d", w.Code)
			}
			raw := logs.String()
			for _, value := range []string{"path-secret", "METHOD-SECRET", "private-owner", "private-host", "query-secret"} {
				if strings.Contains(raw, value) {
					t.Errorf("unsafe log: %s", raw)
				}
			}
			event := readEvent(t, &logs)
			if event["route"] != tc.route || event["method"] != tc.loggedMethod {
				t.Errorf("event = %v", event)
			}
		})
	}
}

func TestHTTPWireParity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"implicit sniffed content type", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("<html>hello</html>")) }},
		{"empty", func(w http.ResponseWriter, r *http.Request) {}},
		{"no content", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }},
		{"first final status", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(418)
			w.WriteHeader(500)
			w.Write([]byte("error-secret"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			plain, wrapped := httptest.NewRecorder(), httptest.NewRecorder()
			tc.handler.ServeHTTP(plain, httptest.NewRequest("GET", "/", nil))
			HTTP(slog.New(slog.NewJSONHandler(&logs, nil)), tc.handler).ServeHTTP(wrapped, httptest.NewRequest("GET", "/", nil))
			before, after := plain.Result(), wrapped.Result()
			after.Header.Del("X-Request-ID")
			if before.StatusCode != after.StatusCode || !reflect.DeepEqual(before.Header, after.Header) || plain.Body.String() != wrapped.Body.String() {
				t.Fatalf("wire changed: before %v %q, after %v %q", before, plain.Body.String(), after, wrapped.Body.String())
			}
			event := readEvent(t, &logs)
			if event["status"] != float64(before.StatusCode) || event["bytes"] != float64(plain.Body.Len()) {
				t.Errorf("event = %v", event)
			}
		})
	}
}

type partialWriter struct {
	header   http.Header
	statuses []int
}

func (w *partialWriter) Header() http.Header         { return w.header }
func (w *partialWriter) WriteHeader(status int)      { w.statuses = append(w.statuses, status) }
func (w *partialWriter) Write(p []byte) (int, error) { return 2, errors.New("write-secret") }

func TestHTTPInterimStatusAndActualWrittenBytes(t *testing.T) {
	for _, statuses := range [][]int{{103, 100, 201, 500}, {101, 500}, {103}} {
		var logs bytes.Buffer
		writer := &partialWriter{header: make(http.Header)}
		h := HTTP(slog.New(slog.NewJSONHandler(&logs, nil)), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for _, status := range statuses {
				w.WriteHeader(status)
			}
			n, err := w.Write([]byte("body-secret"))
			if n != 2 || err == nil || err.Error() != "write-secret" {
				t.Fatalf("write result changed: %d %v", n, err)
			}
		}))
		h.ServeHTTP(writer, httptest.NewRequest("GET", "/", nil))
		if !reflect.DeepEqual(writer.statuses, statuses) {
			t.Errorf("header writes changed: %v", writer.statuses)
		}
		if strings.Contains(logs.String(), "secret") {
			t.Error("sensitive write data logged")
		}
		event := readEvent(t, &logs)
		wantStatus := 200
		for _, status := range statuses {
			if status == 101 || status >= 200 {
				wantStatus = status
				break
			}
		}
		if event["status"] != float64(wantStatus) || event["bytes"] != float64(2) {
			t.Errorf("event = %v", event)
		}
	}
}

func TestHTTPCancellationAndPanic(t *testing.T) {
	for _, tc := range []struct {
		name           string
		panics, writes bool
		status         int
		outcome        string
	}{
		{"cancelled", false, false, 200, "cancelled"},
		{"panic before response", true, false, 0, "panicked"},
		{"panic after response", true, true, 202, "panicked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			writer := httptest.NewRecorder()
			sentinel := errors.New("panic-secret")
			h := HTTP(slog.New(slog.NewJSONHandler(&logs, nil)), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.writes {
					w.WriteHeader(202)
					w.Write([]byte("partial"))
				}
				if tc.panics {
					panic(sentinel)
				}
			}))
			func() {
				defer func() {
					got := recover()
					if tc.panics && got != sentinel {
						t.Errorf("panic changed: %v", got)
					}
					if !tc.panics && got != nil {
						t.Errorf("unexpected panic: %v", got)
					}
				}()
				h.ServeHTTP(writer, httptest.NewRequest("GET", "/", nil).WithContext(ctx))
			}()
			if strings.Contains(logs.String(), "panic-secret") {
				t.Error("panic value logged")
			}
			event := readEvent(t, &logs)
			if event["status"] != float64(tc.status) || event["outcome"] != tc.outcome {
				t.Errorf("event = %v", event)
			}
			if !tc.writes && writer.Body.Len() != 0 {
				t.Error("fabricated error response")
			}
		})
	}
}

func TestHTTPResponseControllerFlush(t *testing.T) {
	for _, supported := range []bool{false, true} {
		var logs bytes.Buffer
		var writer http.ResponseWriter = &partialWriter{header: make(http.Header)}
		if supported {
			writer = httptest.NewRecorder()
		}
		h := HTTP(slog.New(slog.NewJSONHandler(&logs, nil)), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			err := http.NewResponseController(w).Flush()
			if supported && err != nil || !supported && !errors.Is(err, http.ErrNotSupported) {
				t.Fatalf("flush = %v", err)
			}
			w.WriteHeader(202)
		}))
		h.ServeHTTP(writer, httptest.NewRequest("GET", "/", nil))
		event := readEvent(t, &logs)
		want := 202
		if supported {
			want = 200
		}
		if event["status"] != float64(want) {
			t.Errorf("flush support %v: %v", supported, event)
		}
	}
}

func TestHTTPConcurrentCorrelationIsolation(t *testing.T) {
	var logs bytes.Buffer
	h := HTTP(slog.New(slog.NewJSONHandler(&logs, nil)), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if RequestID(r.Context()) != w.Header().Get("X-Request-ID") {
			t.Error("cross-request correlation")
		}
		w.WriteHeader(204)
	}))
	const requests = 32
	var group sync.WaitGroup
	for range requests {
		group.Go(func() { h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil)) })
	}
	group.Wait()
	decoder := json.NewDecoder(&logs)
	ids := make(map[string]bool)
	for range requests {
		var event struct {
			ID     string `json:"request_id"`
			Status int    `json:"status"`
		}
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if len(event.ID) != 32 || ids[event.ID] || event.Status != 204 {
			t.Fatalf("invalid or repeated event: %+v", event)
		}
		ids[event.ID] = true
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		t.Fatalf("unexpected extra event: %v", err)
	}
}

type deadlineWriter struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (w *deadlineWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func TestHTTPResponseControllerUnwrap(t *testing.T) {
	var logs bytes.Buffer
	writer := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	deadline := time.Now().Add(time.Second)
	h := HTTP(slog.New(slog.NewJSONHandler(&logs, nil)), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := http.NewResponseController(w).SetWriteDeadline(deadline); err != nil {
			t.Fatal(err)
		}
	}))
	h.ServeHTTP(writer, httptest.NewRequest("GET", "/", nil))
	if !writer.deadline.Equal(deadline) {
		t.Error("controller did not reach underlying writer")
	}
}
