package walkthrough

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type publicSizeJobRunner struct {
	jobRunner
	accepted chan Accepted
}

func (r *publicSizeJobRunner) Run(ctx context.Context, id string, inv *Investigation, stage func(string)) (Accepted, error) {
	a, err := r.jobRunner.Run(ctx, id, inv, stage)
	if err == nil {
		r.accepted <- a
	}
	return a, err
}

func TestWorkerRejectsOversizedLegacyRemainderBeforeReadyAndReuse(t *testing.T) {
	g := investigationFixture()
	// Valid accepted narrative can still have oversized legacy card metadata.
	g.repo.Language = strings.Repeat("<", maxPublicRemainderBytes/6+1)
	g.repo.Metadata = map[string]githubclient.MetadataField{"language": {Value: g.repo.Language}}
	runner := &publicSizeJobRunner{accepted: make(chan Accepted, 1)}
	service, err := NewService(g, runner, jobConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	started, err := service.Start(context.Background(), "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	done := waitJob(t, service, started.ID)
	select {
	case a := <-runner.accepted:
		if a.ID() == "" {
			t.Fatal("fixture did not produce Accepted")
		}
		p := storyPreview(g.repo, a, a.capsule.inputs.Bundle.CapturedAt)
		_, err := measureReadyJob(Job{ID: started.ID, State: "ready", Preview: &p})
		if !errors.Is(err, errPublicRemainderSize) {
			t.Fatalf("fixture must fail only remainder: %v", err)
		}
	default:
		t.Fatal("runner did not reach acceptance")
	}
	if done.State != "failed" || done.Preview != nil {
		t.Fatalf("oversized legacy result published: state=%s preview=%t", done.State, done.Preview != nil)
	}
	service.mu.Lock()
	reusable := service.records[started.ID].reusable
	service.mu.Unlock()
	if reusable {
		t.Fatal("oversized legacy result marked reusable")
	}
}

func TestReadyHTTPChecksGetAndImmediatePostWithoutPartialSuccess(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		name := "under-limit"
		if oversized {
			name = "oversized"
		}
		t.Run(name, func(t *testing.T) {
			service, err := NewService(investigationFixture(), &jobRunner{}, jobConfig(t))
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			started, err := service.Start(context.Background(), "owner", "project")
			if err != nil {
				t.Fatal(err)
			}
			ready := waitJob(t, service, started.ID)
			if ready.State != "ready" {
				t.Fatalf("fixture not ready: %s", ready.State)
			}
			if ready.Preview.SourceContext != nil {
				t.Fatal("legacy worker activated composed context")
			}
			if oversized {
				// Simulate retained/restored ready content reaching the final HTTP defense.
				service.mu.Lock()
				service.records[started.ID].Preview.Description = strings.Repeat("<", maxPublicResponseBytes/6+1)
				service.mu.Unlock()
			}
			mux := http.NewServeMux()
			mux.Handle("GET /v1/walkthroughs/{id}", service.Handler())
			mux.Handle("POST /v1/repos/{owner}/{name}/walkthrough", service.Handler())
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				path := "/v1/walkthroughs/" + started.ID
				if method == http.MethodPost {
					path = "/v1/repos/owner/project/walkthrough"
				}
				response := httptest.NewRecorder()
				mux.ServeHTTP(response, httptest.NewRequest(method, path, strings.NewReader("{}")))
				if response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("Content-Type") != "application/json" {
					t.Fatal("response headers changed")
				}
				if oversized {
					if response.Code != http.StatusServiceUnavailable {
						t.Fatalf("%s status=%d body bytes=%d", method, response.Code, response.Body.Len())
					}
					expected := []byte("{\"error\":\"Walkthrough generation is temporarily unavailable.\"}\n")
					if !bytes.Equal(response.Body.Bytes(), expected) {
						t.Fatalf("%s emitted partial/oversized success: %d bytes", method, response.Body.Len())
					}
				} else {
					if response.Code != http.StatusOK {
						t.Fatalf("%s status=%d", method, response.Code)
					}
					var expected bytes.Buffer
					if err := json.NewEncoder(&expected).Encode(ready); err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(response.Body.Bytes(), expected.Bytes()) {
						t.Fatalf("%s changed legacy ready bytes/newline", method)
					}
				}
			}
		})
	}
}
