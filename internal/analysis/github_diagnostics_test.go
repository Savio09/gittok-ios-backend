package analysis

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type diagnosticSourceTransport func(*http.Request) (*http.Response, error)

func (f diagnosticSourceTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type diagnosticSourceLog struct {
	sync.Mutex
	bytes.Buffer
}

func (b *diagnosticSourceLog) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.Write(p)
}

func TestPreviewSharedAcquisitionEmitsPhysicalGitHubObservations(t *testing.T) {
	var logs diagnosticSourceLog
	var calls, trees atomic.Int32
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	commit := strings.Repeat("a", 40)
	client, err := githubclient.NewPublic("", githubclient.WithMaxRetries(0), githubclient.WithHTTPDiagnostics(slog.New(slog.NewJSONHandler(&logs, nil))), githubclient.WithHTTPClient(&http.Client{Transport: diagnosticSourceTransport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		var data any
		switch {
		case r.URL.Path == "/repos/owner/project":
			data = map[string]any{"id": 12, "owner": map[string]string{"login": "owner"}, "name": "project", "full_name": "owner/project", "private": false, "default_branch": "main"}
		case r.URL.Path == "/repos/owner/project/commits/main":
			data = map[string]string{"sha": commit}
		case r.URL.Path == "/repos/owner/project/git/trees/"+commit:
			trees.Add(1)
			<-release
			data = map[string]any{"tree": []any{map[string]any{"path": "package.json", "type": "blob", "mode": "100644"}}, "truncated": false}
		case r.URL.Path == "/repos/owner/project/contents/package.json":
			content := `{"name":"PRIVATE_SOURCE","exports":"./index.js"}`
			data = map[string]any{"type": "file", "encoding": "base64", "size": len(content), "content": base64.StdEncoding.EncodeToString([]byte(content))}
		default:
			t.Errorf("unexpected source path %s", r.URL.Path)
			data = map[string]any{}
		}
		raw, _ := json.Marshal(data)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewPublicServiceFromClient(client)
	if err != nil {
		t.Fatal(err)
	}
	service.UseCache(openTestCache(t, t.TempDir(), testLimits(), &fakeClock{time.Now()}))
	service.UseAdmission(wideLimits())
	joined := make(chan CacheKey, 5)
	service.flights.onJoin = func(key CacheKey) { joined <- key }
	done := make(chan error, 5)
	for range 5 {
		go func() {
			_, err := service.Preview(context.WithValue(context.Background(), struct{}{}, "PRIVATE_LEADER"), "owner", "project")
			done <- err
		}()
	}
	for range 5 {
		select {
		case <-joined:
		case <-time.After(3 * time.Second):
			t.Fatal("preview callers did not coalesce")
		}
	}
	unblock()
	for range 5 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if trees.Load() != 1 {
		t.Fatalf("shared tree acquired%d times", trees.Load())
	}
	logs.Lock()
	text := logs.String()
	logs.Unlock()
	var count int
	ids := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if record["msg"] != "github_http_attempt_observed" || record["request_id"] != nil || record["execution_id"] != nil {
			t.Fatal("physical work acquired caller attribution")
		}
		id, _ := record["github_attempt_id"].(string)
		if len(id) != 32 || ids[id] {
			t.Fatal("physical IDs duplicated")
		}
		ids[id] = true
		count++
	}
	if count != int(calls.Load()) || count <= 5 || strings.Contains(text, "PRIVATE") || strings.Contains(text, "owner/project") {
		t.Fatalf("shared observations not physical/private: events%d calls%d", count, calls.Load())
	}
}
