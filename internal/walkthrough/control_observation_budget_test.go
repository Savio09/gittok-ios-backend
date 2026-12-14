package walkthrough

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestProbeAcquisitionSeedRetainsOriginalBudget(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/repos/owner/repo":
			http.Redirect(w, req, "/metadata", http.StatusFound)
		case "/metadata":
			fmt.Fprint(w, `{"id":12,"owner":{"login":"owner"},"name":"repo","private":false,"default_branch":"main"}`)
		case "/repos/owner/repo/commits/main":
			http.Redirect(w, req, "/ref", http.StatusFound)
		case "/ref":
			fmt.Fprintf(w, `{"sha":%q}`, strings.Repeat("a", 40))
		default:
			t.Errorf("unexpected request: %s", req.URL.Path)
			http.NotFound(w, req)
		}
	}))
	defer server.Close()
	base := githubclient.New("", githubclient.WithBaseURL(server.URL), githubclient.WithMaxRetries(0))
	r, f := intentRuntimeFixture(t, 4)
	h := metadataIntent(t, r, 111, "repo")
	deadline, _ := h.session.ctx.Deadline()
	observed := time.Now().UTC()
	r.owner.store.mu.Lock()
	r.now = func() time.Time { return observed }
	r.owner.store.mu.Unlock()
	var original context.Context
	var originalBudget *githubclient.RequestBudget
	var shared githubclient.Repo
	client := probeRefReader{probeMetadataReader: func(ctx context.Context, owner, name string) (githubclient.Repo, error) {
		original = ctx
		r.owner.store.mu.Lock()
		originalBudget = h.session.run.observation.budget
		r.owner.store.mu.Unlock()
		repo, err := base.GetRepo(ctx, owner, name)
		repo.Topics = []string{"accepted-topic"}
		repo.Metadata = map[string]githubclient.MetadataField{"description": {Value: "accepted-description"}}
		shared = repo
		return repo, err
	}, resolve: func(ctx context.Context, owner, name, ref string) (string, error) {
		if ctx != original {
			t.Error("ref replaced original context")
		}
		if got, _ := ctx.Deadline(); got != deadline {
			t.Error("ref renewed original deadline")
		}
		shared.Topics[0] = "mutated-topic"
		shared.Metadata["description"] = githubclient.MetadataField{Value: "mutated-description"}
		r.owner.store.mu.Lock()
		r.now = func() time.Time { return observed.Add(time.Hour) }
		r.owner.store.mu.Unlock()
		return base.ResolveRef(ctx, owner, name, ref)
	}}
	limits := analysis.DefaultLimits()
	limits.MaxAPICalls = 5
	a, err := newProbeAcquisitionAdapter(r, client, limits, githubclient.DefaultVisibilityLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer a.gate.Close()
	before := mustControlBytes(t, f.path)
	seed, err := a.acquire(h)
	if err != nil {
		t.Fatal(err)
	}
	if seed.budget == nil || seed.budget != originalBudget || seed.budget != seed.owner.budget || seed.owner.ctx != original {
		t.Fatal("seed lost or replaced original budget/context")
	}
	if seed.apiAttempts != 4 || seed.budget.AttemptsUsed() != 4 || calls.Load() != 4 {
		t.Fatalf("seed usage=%d budget=%d physical=%d", seed.apiAttempts, seed.budget.AttemptsUsed(), calls.Load())
	}
	if seed.metadataObservedAt != observed || seed.commit != strings.Repeat("a", 40) {
		t.Fatal("seed refreshed metadata time or lost verified commit")
	}
	r.owner.store.mu.Lock()
	association := copyArtifactRepo(r.associations[seed.owner.run].repo)
	physical := h.session.physical
	r.owner.store.mu.Unlock()
	if physical != probeReturned || seed.repo.Topics[0] != "accepted-topic" || seed.repo.Metadata["description"].Value != "accepted-description" || !reflect.DeepEqual(seed.repo, association) {
		t.Fatal("seed changed accepted metadata or physical return")
	}
	if !bytes.Equal(before, mustControlBytes(t, f.path)) {
		t.Fatal("capturing usage implicitly wrote admission audit or changed control")
	}
	// A later context using the retained pointer still has only one attempt.
	// The snapshot is historical data, never a replacement budget.
	_, err = base.GetRepo(seed.budget.Context(context.Background()), "owner", "repo")
	if !errors.Is(err, githubclient.ErrCallBudget) || calls.Load() != 5 || seed.budget.AttemptsUsed() != 5 || seed.apiAttempts != 4 {
		t.Fatal("seed snapshot renewed budget or changed after capture")
	}
}
