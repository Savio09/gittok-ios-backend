package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/corpus"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestCaptureGatesPublicVisibilityAndPreservesGitIdentity(t *testing.T) {
	for _, scenario := range []string{"private", "revoked", "public"} {
		t.Run(scenario, func(t *testing.T) {
			metadata, reads := 0, 0
			sha := strings.Repeat("a", 40)
			blob := strings.Repeat("b", 40)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/repos/o/r":
					metadata++
					private := scenario == "private" || (scenario == "revoked" && metadata > 1)
					fmt.Fprintf(w, `{"id":12,"name":"r","full_name":"o/r","owner":{"login":"o"},"private":%t,"default_branch":"main"}`, private)
				case strings.Contains(r.URL.Path, "/commits/"):
					fmt.Fprintf(w, `{"sha":%q}`, sha)
				case strings.Contains(r.URL.Path, "/git/trees/"):
					fmt.Fprintf(w, `{"tree":[{"path":"README.md","type":"blob","mode":"100644","sha":%q,"size":7},{"path":"main.go","type":"blob","mode":"120000","sha":%q,"size":7}]}`, blob, blob)
				case strings.Contains(r.URL.Path, "/contents/"):
					reads++
					if strings.HasSuffix(r.URL.Path, "main.go") {
						t.Error("followed symlink extra")
					}
					fmt.Fprintf(w, `{"type":"file","encoding":"base64","content":%q,"size":7}`, base64.StdEncoding.EncodeToString([]byte("example")))
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer srv.Close()
			client := githubclient.New("", githubclient.WithBaseURL(srv.URL), githubclient.WithHTTPClient(srv.Client()))
			s, err := capture(context.Background(), client, "o/r", map[string]string{"main.go": "link test"})
			if scenario != "public" {
				if err == nil || len(s.Files) != 0 {
					t.Fatalf("published nonpublic capture: %v %+v", err, s)
				}
				if scenario == "private" && reads != 0 {
					t.Fatal("private source fetched")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s.FileTree().Entries[0].SHA != blob || s.FileTree().Entries[0].Mode != "100644" {
				t.Fatal("capture lost mode/blob identity")
			}
			if s.Skipped["main.go"] == "" {
				t.Fatal("unsafe extra not recorded")
			}
		})
	}
}

func TestCaptureBudgetCountsWithheldReadsAcrossFetches(t *testing.T) {
	calls := 0
	content := "ghp_" + strings.Repeat("a", 36)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		fmt.Fprintf(w, `{"type":"file","encoding":"base64","size":40,"content":%q}`, base64.StdEncoding.EncodeToString([]byte(content)))
	}))
	defer server.Close()
	c := githubclient.New("", githubclient.WithBaseURL(server.URL))
	s := corpus.Snapshot{Files: map[string]corpus.File{}, Skipped: map[string]string{}, Tree: corpus.Tree{Entries: []corpus.Entry{
		{Path: "a.txt", Type: "blob", Mode: "100644", SHA: strings.Repeat("a", 40)},
		{Path: "b.txt", Type: "blob", Mode: "100644", SHA: strings.Repeat("b", 40)},
	}}}
	usage := captureUsage{}
	limits := githubclient.ContentLimits{MaxFiles: 1, MaxFileBytes: 40, MaxTotalBytes: 40}
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := fetchInto(context.Background(), c, "o", "r", strings.Repeat("c", 40), []string{name}, limits, &s, &usage); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 || usage.files != 1 || usage.bytes != 40 {
		t.Fatalf("withheld acquisition replenished budget: calls=%d files=%d bytes=%d", calls, usage.files, usage.bytes)
	}
	if len(s.Files) != 0 || s.Skipped["b.txt"] == "" {
		t.Fatal("withheld material retained or exhausted extra unreported")
	}
}
