package feed

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// Exercise the current public-discovery HTTP path using recorded metadata, including
// its intentionally coarse role heuristic. Rack's Ruby language must not be
// presented as direct evidence that this library is a backend service.
func TestEvidenceHTTPFeedFromCapturedMetadata(t *testing.T) {
	slugs := []struct{ Owner, Name string }{{Owner: "charmbracelet", Name: "glow"}, {Owner: "rack", Name: "rack"}}
	fetcher := &searchFake{result: githubclient.RepositorySearch{TotalCount: 2}}
	for _, slug := range slugs {
		b, err := os.ReadFile(filepath.Join("..", "analysis", "testdata", "g17", slug.Owner+"__"+slug.Name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var capture struct {
			Repo githubclient.Repo `json:"metadata"`
		}
		if err := json.Unmarshal(b, &capture); err != nil {
			t.Fatal(err)
		}
		// Captured metadata predates the public-search contract: identity and
		// visibility are supplied explicitly for this HTTP mapping fixture.
		capture.Repo.ID = int64(len(fetcher.result.Repos) + 1)
		capture.Repo.Public = true
		fetcher.result.Repos = append(fetcher.result.Repos, capture.Repo)
	}
	svc := testDiscovery(fetcher)
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/feed", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var result apimodel.Feed
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 2 {
		t.Fatalf("items = %d", len(result.Items))
	}
	for i, p := range result.Items {
		if p.Slug != slugs[i].Owner+"/"+slugs[i].Name || p.EvidenceMode != apimodel.NotExecuted || p.KindEvidenceStatus != apimodel.EvidenceInferred {
			t.Errorf("HTTP output overstates support or reordered repos: %+v", p)
		}
		for _, m := range p.Metrics {
			if m.EvidenceStatus != apimodel.EvidenceSupported {
				t.Errorf("unmarked metadata metric: %+v", m)
			}
			if m.Source.Ref == "pushed_at" && (m.Key != "last_commit" || m.Label != "since last push") {
				t.Errorf("legacy key or truthful push label changed: %+v", m)
			}
		}
	}
	// Optional integration artifact: the exact response body, without edits.
	if dir := os.Getenv("GITTOK_G18_EXPORT_DIR"); dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "feed.captured.json"), rec.Body.Bytes(), 0644); err != nil {
			t.Fatal(err)
		}
	}
}
