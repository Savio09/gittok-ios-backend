package walkthrough

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestWorkerOriginalMetadataRefRedirectBudgetSurvivesQueue(t *testing.T) {
	var calls, paid atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/owner/repo":
			http.Redirect(w, r, "/metadata", http.StatusFound)
		case "/metadata":
			fmt.Fprint(w, `{"id":12,"owner":{"login":"owner"},"name":"repo","private":false,"default_branch":"main"}`)
		case "/repos/owner/repo/commits/main":
			http.Redirect(w, r, "/ref", http.StatusFound)
		case "/ref":
			fmt.Fprintf(w, `{"sha":%q}`, strings.Repeat("a", 40))
		default:
			t.Errorf("budget allowed new request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	source := githubclient.New("", githubclient.WithBaseURL(server.URL), githubclient.WithMaxRetries(0))
	o, _ := workerFixture(t, source, func(c *offlineAdmissionConfig) { c.Acquisition.MaxAPICalls = 6 }, func(*http.Request) (*http.Response, error) {
		paid.Add(1)
		return nil, fmt.Errorf("unexpected paid dispatch")
	})
	q := workerAdmit(t, o, 1)
	e := waitWorkerClean(t, q)
	if calls.Load() != 6 || paid.Load() != 0 || e.APIAttempts != 6 || q.seed.apiAttempts != 4 || q.seed.budget != q.seed.owner.budget || q.seed.budget.AttemptsUsed() != 6 {
		t.Fatalf("budget renewed: calls=%d paid=%d seed=%d durable=%d", calls.Load(), paid.Load(), q.seed.apiAttempts, e.APIAttempts)
	}
	if e.Deadline.Sub(e.Started) != 2*time.Minute || q.worker.ctx == q.seed.owner.ctx {
		t.Fatal("worker resumed probe deadline/context")
	}
	if q.worker.investigation.repoObservedAt != q.seed.metadataObservedAt {
		t.Fatal("worker retimestamped original metadata")
	}
}
