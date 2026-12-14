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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type probeRefReader struct {
	probeMetadataReader
	resolve func(context.Context, string, string, string) (string, error)
}

func (r probeRefReader) ResolveRef(ctx context.Context, owner, name, ref string) (string, error) {
	return r.resolve(ctx, owner, name, ref)
}
func TestProbeRefDriverUsesSameOriginalContextBeforeReturn(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 4)
	h := metadataIntent(t, r, 101, "repo")
	calls := 0
	var metadataContext context.Context
	client := probeRefReader{probeMetadataReader: func(ctx context.Context, _, _ string) (githubclient.Repo, error) {
		metadataContext = ctx
		return metadataRepo(), nil
	}, resolve: func(ctx context.Context, owner, name, ref string) (string, error) {
		calls++
		if ctx != metadataContext || owner != "owner" || name != "repo" || ref != "main" {
			t.Error("ref replaced original acquisition or canonical metadata")
		}
		r.owner.store.mu.Lock()
		physical := h.session.physical
		r.owner.store.mu.Unlock()
		if physical != probeInFlight {
			t.Error("physical run returned before ref")
		}
		return strings.Repeat("a", 40), nil
	}}
	a, err := newProbeAcquisitionAdapter(r, client, analysis.DefaultLimits(), githubclient.DefaultVisibilityLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer a.gate.Close()
	if _, err := a.acquire(h); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("driver returned before resolving ref")
	}
}

func TestProbeRefKeepsMetadataObservationTimeAndOriginalDeadline(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 4)
	h := metadataIntent(t, r, 102, "repo")
	deadline, _ := h.session.ctx.Deadline()
	observed := time.Now().UTC()
	r.owner.store.mu.Lock()
	r.now = func() time.Time { return observed }
	r.owner.store.mu.Unlock()
	client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) { return metadataRepo(), nil }, resolve: func(ctx context.Context, _, _, _ string) (string, error) {
		if got, _ := ctx.Deadline(); got != deadline {
			t.Error("ref renewed phase deadline")
		}
		r.owner.store.mu.Lock()
		accepted := h.session.run.observation.metadataObservedAt
		r.now = func() time.Time { return observed.Add(time.Hour) }
		r.owner.store.mu.Unlock()
		if accepted != observed {
			t.Error("metadata acceptance omitted original trusted timestamp")
		}
		return strings.Repeat("b", 64), nil
	}}
	a, err := newProbeAcquisitionAdapter(r, client, analysis.DefaultLimits(), githubclient.DefaultVisibilityLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer a.gate.Close()
	seed, err := a.acquire(h)
	if err != nil {
		t.Fatal(err)
	}
	if seed.metadataObservedAt != observed || seed.commit != strings.Repeat("b", 64) {
		t.Fatal("ref completion refreshed metadata or lost immutable commit")
	}
}

func TestProbeRefOnlyCredentialPolicyRevokesRepository(t *testing.T) {
	for _, kind := range []string{"404", "transport", "credential", "malformed"} {
		t.Run(kind, func(t *testing.T) {
			r, _ := revocationRuntimeFixture(t)
			h := metadataIntent(t, r, 103, "alias")
			failure := errors.New("transport")
			switch kind {
			case "404":
				failure = githubclient.ErrNotFound
			case "credential":
				failure = githubclient.ErrCredentialPolicy
			case "malformed":
				failure = nil
			}
			client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) { return metadataRepo(), nil }, resolve: func(context.Context, string, string, string) (string, error) { return "not-a-commit", failure }}
			a, err := newProbeAcquisitionAdapter(r, client, analysis.DefaultLimits(), githubclient.DefaultVisibilityLimits())
			if err != nil {
				t.Fatal(err)
			}
			defer a.gate.Close()
			before, _ := r.owner.store.Snapshot()
			if seed, err := a.acquire(h); err == nil || seed != nil {
				t.Fatal("invalid ref produced usable seed")
			}
			after, err := r.owner.store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if kind == "credential" {
				if after.Executions[0].State != executionUnavailable || after.Executions[1].State != executionReady {
					t.Fatal("credential revocation missed or expanded scope")
				}
			} else if !reflect.DeepEqual(before.Executions, after.Executions) {
				t.Fatal("ref failure revoked unrelated historical source")
			}
			if after.Revision != before.Revision+1 || !reflect.DeepEqual(before.Accounting, after.Accounting) {
				t.Fatal("ref failure split transaction or rewrote accounting")
			}
			var failed controlIntent
			for _, i := range after.Intents {
				if i.ID == h.id {
					failed = i
				}
			}
			r.owner.store.mu.Lock()
			cooldownErr := r.policy.checkCooldown(h.session.target)
			physical, pending := h.session.physical, r.policy.pending
			r.owner.store.mu.Unlock()
			if failed.State != "failed" || failed.CooldownUntil.IsZero() || cooldownErr == nil || physical != probeReturned || pending != 0 || a.gate.Stats() != (githubclient.VisibilityStats{}) {
				t.Fatal("failed ref lost cooldown or physical cleanup")
			}
		})
	}
}

func TestProbeRefOriginalBudgetCoversMetadataAndRedirects(t *testing.T) {
	for _, test := range []struct {
		name                                   string
		budget                                 int
		metadataRedirect, refRedirect, success bool
		calls                                  int
	}{{"exhausted-before-ref", 1, false, false, false, 1}, {"ref-redirect-exhaustion", 2, false, true, false, 2}, {"metadata-and-ref-redirects", 4, true, true, true, 4}} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			var refCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				switch req.URL.Path {
				case "/repos/owner/repo":
					if test.metadataRedirect {
						http.Redirect(w, req, "/metadata", http.StatusFound)
						return
					}
					fallthrough
				case "/metadata":
					fmt.Fprint(w, `{"id":12,"owner":{"login":"owner"},"name":"repo","private":false,"default_branch":"main"}`)
				case "/repos/owner/repo/commits/main":
					refCalls.Add(1)
					if test.refRedirect {
						http.Redirect(w, req, "/ref", http.StatusFound)
						return
					}
					fallthrough
				case "/ref":
					fmt.Fprintf(w, `{"sha":%q}`, strings.Repeat("c", 40))
				default:
					t.Errorf("unexpected source request: %s", req.URL.Path)
					http.NotFound(w, req)
				}
			}))
			defer server.Close()
			client := githubclient.New("", githubclient.WithBaseURL(server.URL), githubclient.WithMaxRetries(0))
			r, _ := intentRuntimeFixture(t, 4)
			h := metadataIntent(t, r, 104, "repo")
			limits := analysis.DefaultLimits()
			limits.MaxAPICalls = test.budget
			a, err := newProbeAcquisitionAdapter(r, client, limits, githubclient.DefaultVisibilityLimits())
			if err != nil {
				t.Fatal(err)
			}
			defer a.gate.Close()
			seed, err := a.acquire(h)
			if test.success {
				if err != nil || seed.commit != strings.Repeat("c", 40) {
					t.Fatal(err)
				}
			} else if !errors.Is(err, githubclient.ErrCallBudget) || seed != nil {
				t.Fatalf("request budget reset: %v", err)
			}
			if int(calls.Load()) != test.calls || test.budget == 1 && refCalls.Load() != 0 {
				t.Fatalf("physical budget escaped: total=%d ref=%d", calls.Load(), refCalls.Load())
			}
		})
	}
}

func TestProbeRefBlockedRetirementRetainsReservationsUntilActualReturn(t *testing.T) {
	for _, mode := range []string{"caller", "phase", "gate-close", "poison", "stale"} {
		t.Run(mode, func(t *testing.T) {
			r, f := revocationRuntimeFixture(t)
			caller, cancel := context.WithCancel(intentCaller("operator:test"))
			defer cancel()
			result, err := r.BeginIntent(caller, "blocked-ref-action-key", "owner", "alias")
			if err != nil {
				t.Fatal(err)
			}
			h := *result.probe
			entered, release := make(chan struct{}), make(chan struct{})
			var pollFailure atomic.Bool
			client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) {
				if pollFailure.Load() {
					return githubclient.Repo{}, errors.New("transient poll")
				}
				return metadataRepo(), nil
			}, resolve: func(context.Context, string, string, string) (string, error) {
				close(entered)
				<-release
				return "", githubclient.ErrCredentialPolicy
			}}
			a, err := newProbeAcquisitionAdapter(r, client, analysis.DefaultLimits(), githubclient.DefaultVisibilityLimits())
			if err != nil {
				t.Fatal(err)
			}
			defer a.gate.Close()
			before, _ := r.owner.store.Snapshot()
			bytesBefore := mustControlBytes(t, f.path)
			done := make(chan error, 1)
			go func() { _, err := a.acquire(h); done <- err }()
			<-entered
			switch mode {
			case "caller":
				cancel()
				if _, err := r.endProbe(h, probeCallerCancelled); err != nil {
					t.Fatal(err)
				}
			case "phase":
				h.session.cancel()
				if _, err := r.endProbe(h, probeDeadlineElapsed); err != nil {
					t.Fatal(err)
				}
			case "gate-close":
				a.gate.Close()
			case "poison":
				r.owner.store.mu.Lock()
				r.owner.store.poisonLocked()
				r.owner.store.unlockControl()
			case "stale":
				pollFailure.Store(true)
				if _, err := a.gate.Acquire(context.Background(), githubclient.VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "repo"}); err == nil {
					t.Fatal("transient poll succeeded")
				}
			}
			r.owner.store.mu.Lock()
			pending, physical := r.policy.pending, h.session.physical
			r.owner.store.mu.Unlock()
			if pending != 1 || physical != probeInFlight || a.gate.Stats() != (githubclient.VisibilityStats{Active: 1, Leases: 3, Keys: 1}) {
				t.Fatal("retirement released blocked ref reservations")
			}
			if err := r.owner.store.Close(); !errors.Is(err, errControlRuntimeBusy) {
				t.Fatal("blocked ref lost physical close guard")
			}
			close(release)
			if err := <-done; err == nil || errors.Is(err, githubclient.ErrCredentialPolicy) {
				t.Fatalf("late credential failure retained revocation authority: %v", err)
			}
			r.owner.store.mu.Lock()
			pending, physical, associations := r.policy.pending, h.session.physical, len(r.associations)
			cooldownErr := r.policy.checkCooldown(h.session.target)
			r.owner.store.mu.Unlock()
			if pending != 0 || physical != probeReturned || associations != 0 || a.gate.Stats() != (githubclient.VisibilityStats{}) {
				t.Fatal("actual ref return failed cleanup")
			}
			if mode == "poison" {
				if !bytes.Equal(bytesBefore, mustControlBytes(t, f.path)) {
					t.Fatal("poisoned late result wrote durable state")
				}
				return
			}
			after, err := r.owner.store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before.Executions, after.Executions) {
				t.Fatal("retired/stale ref revoked historical source")
			}
			if mode == "phase" && cooldownErr == nil {
				t.Fatal("original phase failure lost cooldown")
			}
		})
	}
}
func TestProbeRefSourceCapacityDenialMakesNoRefCall(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 4)
	h := metadataIntent(t, r, 105, "repo")
	calls := 0
	client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) { return metadataRepo(), nil }, resolve: func(context.Context, string, string, string) (string, error) {
		calls++
		return strings.Repeat("a", 40), nil
	}}
	limits := githubclient.DefaultVisibilityLimits()
	limits.MaxWaiters = 2
	limits.MaxPerKey = 2
	a, err := newProbeAcquisitionAdapter(r, client, analysis.DefaultLimits(), limits)
	if err != nil {
		t.Fatal(err)
	}
	defer a.gate.Close()
	if _, err := a.acquire(h); !errors.Is(err, githubclient.ErrVisibilityBusy) {
		t.Fatal(err)
	}
	if calls != 0 || a.gate.Stats() != (githubclient.VisibilityStats{}) {
		t.Fatal("source denial dispatched or leaked accepted metadata pin")
	}
}
func TestProbeRefExactSeedOwnerAndCanonicalIdentity(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 4)
	h := metadataIntent(t, r, 106, "alias")
	a := metadataAdapter(t, r, func(context.Context, string, string) (githubclient.Repo, error) { return metadataRepo(), nil })
	run, err := r.beginProbe(h)
	if err != nil {
		t.Fatal(err)
	}
	defer run.returned()
	owner, err := a.ownerFor(run)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.gate.LookupOwned(owner, owner.requested); err != nil {
		t.Fatal(err)
	}
	copied := *owner
	canonical := githubclient.VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "repo"}
	if _, err := a.gate.BeginSourceRequest(&copied, canonical); err == nil {
		t.Fatal("copied owner borrowed seed")
	}
	for _, id := range []githubclient.VisibilityIdentity{{RepoID: 12, Owner: "owner", Name: "alias"}, {RepoID: 13, Owner: "owner", Name: "repo"}} {
		if _, err := a.gate.BeginSourceRequest(owner, id); err == nil {
			t.Fatal("caller-selected source identity accepted")
		}
	}
	source, err := a.gate.BeginSourceRequest(owner, canonical)
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Finish(nil); err != nil {
		t.Fatal(err)
	}
	if a.gate.Stats().Leases != 1 {
		t.Fatal("source rejected owner damaged legitimate seed")
	}
}

func TestProbeRefObservationCloseWaitsForRefAndOuterReturn(t *testing.T) {
	r, _ := revocationRuntimeFixture(t)
	h := metadataIntent(t, r, 107, "alias")
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) { return metadataRepo(), nil }, resolve: func(context.Context, string, string, string) (string, error) {
		close(entered)
		<-release
		return "", githubclient.ErrCredentialPolicy
	}}
	a, err := newProbeAcquisitionAdapter(r, client, analysis.DefaultLimits(), githubclient.DefaultVisibilityLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer a.gate.Close()
	run, err := r.beginProbe(h)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := a.ownerFor(run)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.gate.LookupOwned(owner, owner.requested); err != nil {
		t.Fatal(err)
	}
	source, err := a.gate.BeginSourceRequest(owner, githubclient.VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "repo"})
	if err != nil {
		t.Fatal(err)
	}
	before, _ := r.owner.store.Snapshot()
	done := make(chan error, 1)
	go func() {
		done <- func() error {
			defer run.returned()
			_, resultErr := client.ResolveRef(owner.ctx, "owner", "repo", "main")
			finishErr := source.Finish(resultErr)
			if finishErr != nil {
				_, endErr := r.endProbe(h, probeSourceUnavailable)
				return errors.Join(finishErr, endErr)
			}
			return nil
		}()
	}()
	<-entered
	copy := *source
	copy.Close()
	r.owner.store.mu.Lock()
	pending, physical, eligible := r.policy.pending, h.session.physical, h.session.eligible
	r.owner.store.mu.Unlock()
	if pending != 1 || physical != probeInFlight || !eligible || a.gate.Stats() != (githubclient.VisibilityStats{Active: 1, Leases: 3, Keys: 1}) {
		t.Fatal("observation Close supplied false physical return")
	}
	releaseOnce.Do(func() { close(release) })
	if err := <-done; !errors.Is(err, githubclient.ErrVisibilitySuperseded) || errors.Is(err, githubclient.ErrCredentialPolicy) {
		t.Fatal(err)
	}
	r.owner.store.mu.Lock()
	pending, physical = r.policy.pending, h.session.physical
	cooldownErr := r.policy.checkCooldown(h.session.target)
	r.owner.store.mu.Unlock()
	after, err := r.owner.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if pending != 0 || physical != probeReturned || cooldownErr == nil || a.gate.Stats() != (githubclient.VisibilityStats{}) || !reflect.DeepEqual(before.Executions, after.Executions) {
		t.Fatal("late closed ref revoked, leaked or lost cooldown")
	}
}

func TestProbeRefRetainsAcceptedMetadataBeforeResolveMutatesReaderStorage(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 4)
	h := metadataIntent(t, r, 108, "repo")
	shared := metadataRepo()
	shared.Topics = []string{"accepted-topic"}
	shared.Metadata = map[string]githubclient.MetadataField{"description": {Value: "accepted-description"}}
	client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) { return shared, nil }, resolve: func(context.Context, string, string, string) (string, error) {
		shared.Topics[0] = "mutated-topic"
		shared.Metadata["description"] = githubclient.MetadataField{Value: "mutated-description"}
		return strings.Repeat("a", 40), nil
	}}
	a, err := newProbeAcquisitionAdapter(r, client, analysis.DefaultLimits(), githubclient.DefaultVisibilityLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer a.gate.Close()
	seed, err := a.acquire(h)
	if err != nil {
		t.Fatal(err)
	}
	r.owner.store.mu.Lock()
	association := copyArtifactRepo(r.associations[seed.owner.run].repo)
	r.owner.store.mu.Unlock()
	if seed.repo.Topics[0] != "accepted-topic" || seed.repo.Metadata["description"].Value != "accepted-description" || !reflect.DeepEqual(seed.repo, association) {
		t.Fatal("ref mutated the metadata snapshot accepted before dispatch")
	}
}

func TestProbeRefHelperCannotBorrowOwnerForCopiedAdapterClient(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 4)
	h := metadataIntent(t, r, 109, "repo")
	calls := 0
	client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) { return metadataRepo(), nil }, resolve: func(context.Context, string, string, string) (string, error) {
		calls++
		return strings.Repeat("a", 40), nil
	}}
	a, err := newProbeAcquisitionAdapter(r, client, analysis.DefaultLimits(), githubclient.DefaultVisibilityLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer a.gate.Close()
	run, err := r.beginProbe(h)
	if err != nil {
		t.Fatal(err)
	}
	defer run.returned()
	owner, err := a.ownerFor(run)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := a.gate.LookupOwned(owner, owner.requested)
	if err != nil {
		t.Fatal(err)
	}
	copied := *a
	if _, err := copied.resolve(owner, repo); err == nil || calls != 0 {
		t.Fatal("copied adapter borrowed source dispatch authority")
	}
	if _, err := a.resolve(owner, repo); err != nil || calls != 1 {
		t.Fatal("foreign helper affected legitimate source owner")
	}
}
