package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type previewFileRefusalTransport struct {
	mu      sync.Mutex
	counts  map[string]int
	private bool
	id      int64
	pinned  bool
}

func (f *previewFileRefusalTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	const commit = "0123456789abcdef0123456789abcdef01234567"
	files := map[string]string{"package.json": `{"name":"fixture","exports":"./lib.js"}`, "CONTRIBUTING.md": "A safe first paragraph.\n\nSynthetic later credential: " + "gh" + "p_" + strings.Repeat("A", 30) + ".\n"}
	var value any
	switch {
	case r.URL.Path == "/repos/o/r":
		f.counts["metadata"]++
		value = map[string]any{"id": f.id, "owner": map[string]string{"login": "o"}, "name": "r", "full_name": "o/r", "private": f.private, "default_branch": "main"}
	case r.URL.Path == "/repos/o/r/commits/main":
		f.counts["ref"]++
		value = map[string]string{"sha": commit}
	case r.URL.Path == "/repos/o/r/git/trees/"+commit:
		f.counts["tree"]++
		var tree []any
		for _, p := range []string{"package.json", "CONTRIBUTING.md"} {
			tree = append(tree, map[string]any{"path": p, "type": "blob", "mode": "100644", "size": len(files[p])})
		}
		value = map[string]any{"tree": tree}
	case strings.HasPrefix(r.URL.Path, "/repos/o/r/contents/"):
		p := strings.TrimPrefix(r.URL.Path, "/repos/o/r/contents/")
		text, ok := files[p]
		if !ok {
			return nil, errors.New("unexpected fake source path")
		}
		f.counts["contents"]++
		f.pinned = f.pinned && r.URL.Query().Get("ref") == commit
		value = map[string]any{"type": "file", "encoding": "base64", "size": len(text), "content": base64.StdEncoding.EncodeToString([]byte(text))}
	default:
		return nil, errors.New("unexpected fake source request")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
}
func (f *previewFileRefusalTransport) snapshot() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]int{}
	for k, v := range f.counts {
		out[k] = v
	}
	return out
}
func TestPreviewFileRefusalRoutesWarmReopenedAndVisibility(t *testing.T) {
	f := &previewFileRefusalTransport{counts: map[string]int{}, id: 42, pinned: true}
	cfg := previewConfig(t, "")
	open := func() http.Handler {
		svc, err := previewService(context.Background(), cfg, githubclient.WithHTTPClient(&http.Client{Transport: f}), githubclient.WithMaxRetries(0))
		if err != nil {
			t.Fatal(err)
		}
		return newRouter(nil, svc.service)
	}
	router := open()
	var cold string
	for n, path := range []string{"/v1/repos/o%2Fr/preview", "/v1/repos/o/r/preview", "/v1/repos/o%2Fr/preview"} {
		if n == 2 {
			router = open()
		}
		before := f.snapshot()
		rec := get(router, path)
		if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("preview route status/cache policy", rec.Code)
		}
		if strings.Contains(rec.Body.String(), "gh"+"p_"+strings.Repeat("A", 30)) {
			t.Fatal("recognized synthetic credential escaped HTTP")
		}
		var p apimodel.RepoPreview
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		safe, unavailable := false, false
		for _, section := range p.Sections {
			if section.Title == "Contribution documents" {
				unavailable = len(section.Claims) == 0 && section.Body == "Contribution guidance is unavailable in the inspected sources."
			}
			for _, claim := range section.Claims {
				if claim.Source.Ref == "CONTRIBUTING.md" {
					t.Fatal("unsafe guide citation escaped HTTP")
				}
				safe = safe || claim.Source.Ref == "package.json"
			}
		}
		if !safe || !unavailable || p.GitHubID != 42 {
			t.Fatal("safe scoped preview lost")
		}
		after := f.snapshot()
		if n == 0 {
			cold = rec.Body.String()
			if !reflect.DeepEqual(after, map[string]int{"metadata": 2, "ref": 1, "tree": 1, "contents": 2}) {
				t.Fatal("cold acquisition counts", after)
			}
		} else {
			if rec.Body.String() != cold || after["metadata"] != before["metadata"]+1 || after["ref"] != before["ref"] || after["tree"] != before["tree"] || after["contents"] != before["contents"] {
				t.Fatal("warm/reopened preview did not visibility-check/reuse")
			}
		}
	}
	f.mu.Lock()
	f.private = true
	f.mu.Unlock()
	before := f.snapshot()
	rec := get(router, "/v1/repos/o/r/preview")
	if rec.Code != 404 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("private cached preview served")
	}
	if after := f.snapshot(); after["metadata"] != before["metadata"]+1 || after["contents"] != before["contents"] {
		t.Fatal("private gate acquired source")
	}
	f.mu.Lock()
	f.private = false
	f.id = 43
	f.mu.Unlock()
	rec = get(router, "/v1/repos/o/r/preview")
	var changed apimodel.RepoPreview
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &changed) != nil || changed.GitHubID != 43 {
		t.Fatal("reused slug served old repository cache")
	}
	if after := f.snapshot(); after["contents"] != before["contents"]+2 || after["tree"] != before["tree"]+1 {
		t.Fatal("new identity reused old acquisition")
	}
	f.mu.Lock()
	pinned := f.pinned
	f.mu.Unlock()
	if !pinned {
		t.Fatal("content acquisition was not pinned")
	}
}
