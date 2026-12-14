package walkthrough

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestReadyAdmissionSharesOriginalBudgetAcrossCheckRedirects(t *testing.T) {
	for _, maximum := range []int{4, 5, 6} {
		t.Run(fmt.Sprint(maximum), func(t *testing.T) {
			var physical atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				physical.Add(1)
				switch r.URL.Path {
				case "/repos/owner/repo":
					http.Redirect(w, r, "/metadata", http.StatusFound)
				case "/metadata":
					fmt.Fprint(w, `{"id":12,"owner":{"login":"owner"},"name":"repo","private":false,"default_branch":"main"}`)
				case "/repos/owner/repo/commits/main":
					http.Redirect(w, r, "/commit", http.StatusFound)
				case "/commit":
					fmt.Fprintf(w, `{"sha":%q}`, strings.Repeat("a", 40))
				default:
					t.Errorf("unexpected %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			base := githubclient.New("", githubclient.WithBaseURL(server.URL), githubclient.WithMaxRetries(0))
			var original context.Context
			client := probeRefReader{probeMetadataReader: func(ctx context.Context, owner, name string) (githubclient.Repo, error) {
				if original == nil {
					original = ctx
				} else if original != ctx {
					t.Error("CheckOwned replaced original context")
				}
				return base.GetRepo(ctx, owner, name)
			}, resolve: func(ctx context.Context, owner, name, ref string) (string, error) {
				if ctx != original {
					t.Error("ref context replaced")
				}
				return base.ResolveRef(ctx, owner, name, ref)
			}}
			o, _ := offlineAdmissionCustom(t, func(c *offlineAdmissionConfig) { c.Acquisition.MaxAPICalls = maximum }, nil, client)
			storedReadyFixture(t, o, true)
			h := startIntent(t, o.runtime, 704)
			result, err := o.adapter.acquireAndAdmit(*h.probe)
			if maximum < 6 {
				if !errors.Is(err, githubclient.ErrCallBudget) || result.observation.intent.State == "ready" {
					t.Fatalf("budget bypass: %v", err)
				}
			} else if err != nil || result.observation.intent.State != "ready" {
				t.Fatalf("funded check: %v", err)
			}
			seed := h.probe.session.run.seed
			if seed.budget.AttemptsUsed() != maximum || int(physical.Load()) != maximum || seed.apiAttempts != 4 || seed.budget != seed.owner.budget || seed.owner.ctx != original {
				t.Fatal("ready check renewed or miscounted original budget")
			}
			if o.adapter.gate.Stats().Leases != 0 {
				t.Fatal("budget result leaked permit")
			}
		})
	}
}
