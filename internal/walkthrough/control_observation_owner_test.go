package walkthrough

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type probeMetadataReader func(context.Context, string, string) (githubclient.Repo, error)

func (f probeMetadataReader) Mode() string { return "anonymous" }
func (f probeMetadataReader) GetRepo(ctx context.Context, owner, name string) (githubclient.Repo, error) {
	return f(ctx, owner, name)
}
func metadataRepo() githubclient.Repo {
	return githubclient.Repo{ID: 12, Owner: "owner", Name: "repo", Public: true, DefaultBranch: "main"}
}
func TestProbeMetadataDriverRetainsSeedUntilRetiredReturn(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 4)
	h := startIntent(t, r, 51)
	calls := 0
	a, err := newProbeAcquisitionAdapter(r, probeMetadataReader(func(ctx context.Context, _, _ string) (githubclient.Repo, error) {
		calls++
		if got, _ := ctx.Deadline(); got.IsZero() {
			t.Error("lost original phase")
		}
		return metadataRepo(), nil
	}), analysis.DefaultLimits(), githubclient.DefaultVisibilityLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer a.gate.Close()
	seed, err := a.acquire(*h.probe)
	if err != nil {
		t.Fatal(err)
	}
	if seed.repo.ID != 12 || calls != 1 {
		t.Fatal("metadata not bound")
	}
	if _, err := a.acquire(*h.probe); err == nil || calls != 1 {
		t.Fatal("physical run reused")
	}
	r.owner.store.mu.Lock()
	physical := h.probe.session.physical
	r.owner.store.mu.Unlock()
	if physical != probeReturned || a.gate.Stats().Leases != 1 {
		t.Fatal("driver lost return or seed lease")
	}
	snapshot, err := r.owner.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Intents[0].Identity != nil || snapshot.Intents[0].State != "probe" {
		t.Fatal("lookup implicitly admitted")
	}
	if _, err := r.endProbe(*h.probe, probeSourceUnavailable); err != nil {
		t.Fatal(err)
	}
	if a.gate.Stats() != (githubclient.VisibilityStats{}) {
		t.Fatal("deleted session leaked retained seed")
	}
}

func metadataIntent(t *testing.T, r *intentRuntime, n int, name string) probeHandle {
	t.Helper()
	result, err := r.BeginIntent(intentCaller("operator:test"), fmt.Sprintf("metadata-action-%016d", n), "owner", name)
	if err != nil || result.probe == nil {
		t.Fatalf("begin metadata: %v", err)
	}
	return *result.probe
}
func metadataAdapter(t *testing.T, r *intentRuntime, reader probeMetadataReader) *probeAcquisitionAdapter {
	t.Helper()
	a, err := newProbeAcquisitionAdapter(r, reader, analysis.DefaultLimits(), githubclient.DefaultVisibilityLimits())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.gate.Close)
	return a
}
func TestProbeMetadataExactOwnerAndGateBinding(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 4)
	h := metadataIntent(t, r, 1, "repo")
	calls := 0
	a := metadataAdapter(t, r, func(context.Context, string, string) (githubclient.Repo, error) { calls++; return metadataRepo(), nil })
	run, err := r.beginProbe(h)
	if err != nil {
		t.Fatal(err)
	}
	defer run.returned()
	o, err := a.ownerFor(run)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.ownerFor(run); err == nil {
		t.Fatal("duplicate wrapper replaced budget")
	}
	copied := *o
	if _, err := a.gate.LookupOwned(&copied, o.requested); err == nil {
		t.Fatal("copied owner accepted")
	}
	if _, err := a.gate.LookupOwned(o, githubclient.RepositorySlug{Owner: "owner", Name: "other"}); err == nil {
		t.Fatal("wrong slug accepted")
	}
	other, _ := githubclient.NewVisibilityGate(context.Background(), a.client, githubclient.DefaultVisibilityLimits(), nil)
	defer other.Close()
	if _, err := other.LookupOwned(o, o.requested); err == nil {
		t.Fatal("foreign gate accepted")
	}
	if calls != 0 {
		t.Fatal("rejected owner dispatched")
	}
	if _, err := a.gate.LookupOwned(o, o.requested); err != nil {
		t.Fatal(err)
	}
	if _, err := a.gate.LookupOwned(o, o.requested); err == nil || calls != 1 {
		t.Fatal("same run performed another observation")
	}
	if err := r.revokeRepositories([]int64{12}); err == nil {
		t.Fatal("bound runtime bypassed gate fence")
	}
}

func TestProbeMetadataPollRevokesReturnedAndRunningAssociationsAtomically(t *testing.T) {
	r, _ := revocationRuntimeFixture(t)
	var fail atomic.Bool
	a := metadataAdapter(t, r, func(context.Context, string, string) (githubclient.Repo, error) {
		if fail.Load() {
			return githubclient.Repo{}, githubclient.ErrNotFound
		}
		return metadataRepo(), nil
	})
	first := metadataIntent(t, r, 2, "alias-one")
	if _, err := a.acquire(first); err != nil {
		t.Fatal(err)
	}
	second := metadataIntent(t, r, 3, "alias-two")
	run, err := r.beginProbe(second)
	if err != nil {
		t.Fatal(err)
	}
	defer run.returned()
	o, err := a.ownerFor(run)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.gate.LookupOwned(o, o.requested); err != nil {
		t.Fatal(err)
	}
	before, _ := r.owner.store.Snapshot()
	fail.Store(true)
	if _, err := a.gate.Acquire(context.Background(), githubclient.VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "repo"}); err == nil {
		t.Fatal("private poll permitted")
	}
	after, err := r.owner.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision != before.Revision+1 {
		t.Fatal("batch split into multiple revisions")
	}
	for _, id := range []string{first.id, second.id} {
		found := false
		for _, i := range after.Intents {
			if i.ID == id {
				found = true
				if i.State != "failed" || i.Identity != nil || i.CooldownUntil.IsZero() {
					t.Fatal("probe revocation changed schema or missed cooldown")
				}
			}
		}
		if !found {
			t.Fatal("probe erased")
		}
	}
	if after.Executions[0].State != executionUnavailable || after.Executions[1].State != executionReady {
		t.Fatal("durable revocation scope changed")
	}
	r.owner.store.mu.Lock()
	pending, associations := r.policy.pending, len(r.associations)
	r.owner.store.mu.Unlock()
	if pending != 1 || associations != 1 || a.gate.Stats().Leases != 1 {
		t.Fatalf("physical running reservation lost: pending=%d associations=%d stats=%+v", pending, associations, a.gate.Stats())
	}
	run.returned()
	if a.gate.Stats() != (githubclient.VisibilityStats{}) {
		t.Fatal("actual return failed to release retired seed")
	}
}
func TestProbeMetadataRetiredAssociationSurvivesPendingAliasBarrier(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 4)
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	a := metadataAdapter(t, r, func(context.Context, string, string) (githubclient.Repo, error) {
		if calls.Add(1) == 2 {
			close(entered)
			<-release
		}
		return metadataRepo(), nil
	})
	first := metadataIntent(t, r, 4, "alias")
	if _, err := a.acquire(first); err != nil {
		t.Fatal(err)
	}
	second := metadataIntent(t, r, 5, "repo")
	done := make(chan error, 1)
	go func() { _, err := a.acquire(second); done <- err }()
	<-entered
	if _, err := r.endProbe(first, probeCallerCancelled); err != nil {
		t.Fatal(err)
	}
	r.owner.store.mu.Lock()
	retained := len(r.associations) == 1 && r.sessions[first.id] == nil
	r.owner.store.mu.Unlock()
	if !retained {
		t.Fatal("session cleanup removed membership behind canonical barrier")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	r.owner.store.mu.Lock()
	count := len(r.associations)
	r.owner.store.mu.Unlock()
	if count != 1 || a.gate.Stats().Leases != 1 {
		t.Fatal("barrier-drop sweep failed or removed new seed")
	}
}
func TestProbeMetadataCanonicalInsertionRespectsPendingBarrier(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 4)
	entered, release := make(chan struct{}), make(chan struct{})
	a := metadataAdapter(t, r, func(_ context.Context, _, name string) (githubclient.Repo, error) {
		if name == "repo" {
			close(entered)
			<-release
		}
		return metadataRepo(), nil
	})
	blocked := metadataIntent(t, r, 6, "repo")
	done := make(chan error, 1)
	go func() { _, err := a.acquire(blocked); done <- err }()
	<-entered
	alias := metadataIntent(t, r, 7, "alias")
	if _, err := a.acquire(alias); !errors.Is(err, githubclient.ErrVisibilityBusy) {
		t.Fatalf("inserted new ID behind canonical barrier: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if a.gate.Stats().Leases != 1 {
		t.Fatal("failed insertion retained a seed")
	}
}
func TestProbeMetadataGateRevocationSupersedesBeforeMembershipRescan(t *testing.T) {
	r, _ := revocationRuntimeFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	before, _ := r.owner.store.Snapshot()
	identity := before.Executions[0].Identity
	a := metadataAdapter(t, r, func(context.Context, string, string) (githubclient.Repo, error) {
		switch calls.Add(1) {
		case 1:
			close(entered)
			<-release
			return githubclient.Repo{ID: 12, Owner: identity.Owner, Name: identity.Name, Public: true, DefaultBranch: "main"}, nil
		case 2:
			return githubclient.Repo{}, githubclient.ErrNotFound
		default:
			return githubclient.Repo{ID: 13, Owner: identity.Owner, Name: identity.Name, Public: true, DefaultBranch: "main"}, nil
		}
	})
	// Use the actual fixture's canonical slug; do not assume its spelling.
	result, err := r.BeginIntent(intentCaller("operator:test"), "pending-history-lookup", identity.Owner, identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := a.acquire(*result.probe); done <- err }()
	<-entered
	if _, err := a.gate.Acquire(context.Background(), githubclient.VisibilityIdentity{RepoID: 12, Owner: identity.Owner, Name: identity.Name}); err == nil {
		t.Fatal("404 poll succeeded")
	}
	close(release)
	if err := <-done; !errors.Is(err, githubclient.ErrVisibilitySuperseded) {
		t.Fatal(err)
	}
	snapshot, _ := r.owner.store.Snapshot()
	old := snapshot.Executions[0]
	r.owner.store.mu.Lock()
	future := time.Now().Add(3 * time.Minute)
	r.now = func() time.Time { return future }
	r.owner.store.mu.Unlock()
	fresh, err := r.BeginIntent(intentCaller("operator:test"), "fresh-history-lookup", identity.Owner, identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.acquire(*fresh.probe); err != nil {
		t.Fatalf("expected revoked membership closed gate permanently: %v", err)
	}
	snapshot, _ = r.owner.store.Snapshot()
	if !reflect.DeepEqual(old, snapshot.Executions[0]) {
		t.Fatal("old source resurrected")
	}
}
func TestProbeMetadataRedirectsShareOriginalBudget(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Redirect(w, r, "/another", http.StatusFound)
	}))
	defer server.Close()
	client := githubclient.New("", githubclient.WithBaseURL(server.URL), githubclient.WithMaxRetries(0))
	r, _ := intentRuntimeFixture(t, 4)
	limits := analysis.DefaultLimits()
	limits.MaxAPICalls = 1
	a, err := newProbeAcquisitionAdapter(r, client, limits, githubclient.DefaultVisibilityLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer a.gate.Close()
	h := metadataIntent(t, r, 8, "repo")
	if _, err := a.acquire(h); !errors.Is(err, githubclient.ErrCallBudget) {
		t.Fatal(err)
	}
	if requests.Load() != 1 || h.session.physical != probeReturned {
		t.Fatal("redirect replenished budget or lost return")
	}
	snapshot, _ := r.owner.store.Snapshot()
	if snapshot.Intents[0].Reason != "budget_exhausted" {
		t.Fatal("budget failure not retained")
	}
}

func TestProbeMetadataCopiedAdapterCannotConsumeLegitimateHandle(t *testing.T) {
	r, f := intentRuntimeFixture(t, 4)
	h := metadataIntent(t, r, 9, "repo")
	calls := 0
	a := metadataAdapter(t, r, func(context.Context, string, string) (githubclient.Repo, error) { calls++; return metadataRepo(), nil })
	before := mustControlBytes(t, f.path)
	copied := *a
	if _, err := copied.acquire(h); err == nil {
		t.Fatal("copied adapter accepted")
	}
	r.owner.store.mu.Lock()
	unchanged := h.session.physical == probeUnstarted && h.session.eligible
	r.owner.store.mu.Unlock()
	if !unchanged || !bytes.Equal(before, mustControlBytes(t, f.path)) {
		t.Fatal("copied adapter consumed/terminalized legitimate receipt")
	}
	if _, err := a.acquire(h); err != nil || calls != 1 {
		t.Fatalf("legitimate owner rejected after copied adapter: %v", err)
	}
}

func TestProbeMetadataVerifiedAliasAndRenameAfterRevocation(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 4)
	var fail atomic.Bool
	var renamed atomic.Bool
	a := metadataAdapter(t, r, func(context.Context, string, string) (githubclient.Repo, error) {
		if fail.Load() {
			return githubclient.Repo{}, githubclient.ErrNotFound
		}
		repo := metadataRepo()
		if renamed.Load() {
			repo.Name = "renamed"
		}
		return repo, nil
	})
	first := metadataIntent(t, r, 10, "alias")
	if _, err := a.acquire(first); err != nil {
		t.Fatal(err)
	}
	second := metadataIntent(t, r, 11, "alias")
	if _, err := a.acquire(second); err != nil {
		t.Fatalf("verified alias incorrectly required requested==canonical: %v", err)
	}
	fail.Store(true)
	if _, err := a.gate.Acquire(context.Background(), githubclient.VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "repo"}); err == nil {
		t.Fatal("404 poll succeeded")
	}
	snapshot, _ := r.owner.store.Snapshot()
	old := append([]controlIntent(nil), snapshot.Intents...)
	r.owner.store.mu.Lock()
	future := time.Now().Add(3 * time.Minute)
	r.now = func() time.Time { return future }
	r.owner.store.mu.Unlock()
	fail.Store(false)
	renamed.Store(true)
	fresh := metadataIntent(t, r, 12, "alias")
	seed, err := a.acquire(fresh)
	if err != nil || seed.repo.Name != "renamed" {
		t.Fatalf("old terminal identity permanently reserved alias: %v", err)
	}
	snapshot, _ = r.owner.store.Snapshot()
	for _, i := range old {
		for _, after := range snapshot.Intents {
			if after.ID == i.ID && !reflect.DeepEqual(after, i) {
				t.Fatal("rename resurrected terminal probe")
			}
		}
	}
}

func TestProbeMetadataPoisonAndCloseWaitForActualReturn(t *testing.T) {
	for _, mode := range []string{"poison", "close", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			r, _ := intentRuntimeFixture(t, 4)
			entered, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			a := metadataAdapter(t, r, func(context.Context, string, string) (githubclient.Repo, error) {
				if calls.Add(1) == 2 {
					close(entered)
					<-release
					return githubclient.Repo{}, githubclient.ErrNotFound
				}
				return metadataRepo(), nil
			})
			first := metadataIntent(t, r, 13, "alias")
			if _, err := a.acquire(first); err != nil {
				t.Fatal(err)
			}
			second := metadataIntent(t, r, 14, "repo")
			done := make(chan error, 1)
			go func() { _, err := a.acquire(second); done <- err }()
			<-entered
			before, _ := r.owner.store.Snapshot()
			switch mode {
			case "poison":
				r.owner.store.mu.Lock()
				r.owner.store.poisonLocked()
				r.owner.store.unlockControl()
			case "close":
				a.gate.Close()
			case "cancel":
				if _, err := r.endProbe(second, probeCallerCancelled); err != nil {
					t.Fatal(err)
				}
			}
			if got := a.gate.Stats(); got.Active != 1 || got.Leases != 3 {
				t.Fatalf("logical retirement released physical pins/barrier: %+v", got)
			}
			close(release)
			if err := <-done; err == nil {
				t.Fatal("retired late failure accepted")
			}
			r.owner.store.mu.Lock()
			pending := r.policy.pending
			associations := len(r.associations)
			r.owner.store.mu.Unlock()
			if mode == "poison" || mode == "close" {
				if associations != 0 || a.gate.Stats() != (githubclient.VisibilityStats{}) {
					t.Fatal("barrier drop failed cleanup after closed/poisoned owner")
				}
			}
			if mode == "poison" && pending != 0 {
				t.Fatal("poisoned actual return failed control drain")
			}
			if mode == "cancel" {
				after, _ := r.owner.store.Snapshot()
				for _, i := range after.Intents {
					if i.ID == first.id && i.State != "probe" {
						t.Fatal("cancelled late 404 revoked another owner")
					}
				}
				if after.Revision != before.Revision+1 {
					t.Fatal("cancelled result wrote revocation")
				}
			}
		})
	}
}
func TestProbeMetadataPollPoisonCleanupRunsOutsideGate(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 4)
	var fail atomic.Bool
	a := metadataAdapter(t, r, func(context.Context, string, string) (githubclient.Repo, error) {
		if fail.Load() {
			return githubclient.Repo{}, githubclient.ErrNotFound
		}
		return metadataRepo(), nil
	})
	h := metadataIntent(t, r, 15, "repo")
	if _, err := a.acquire(h); err != nil {
		t.Fatal(err)
	}
	r.owner.store.testHook = func(phase controlStorePhase, _ *os.File) error {
		if phase == controlBeforeFileSync {
			return errors.New("injected metadata revocation failure")
		}
		return nil
	}
	fail.Store(true)
	done := make(chan error, 1)
	go func() {
		_, err := a.gate.Acquire(context.Background(), githubclient.VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "repo"})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("uncertain revocation acknowledged")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("poll callback reentered held gate")
	}
	if a.gate.Stats() != (githubclient.VisibilityStats{}) {
		t.Fatal("poison leaked returned seed")
	}
}

func TestProbeMetadataReusedSlugIgnoresTerminalHistory(t *testing.T) {
	r, _ := revocationRuntimeFixture(t)
	original, _ := r.owner.store.Snapshot()
	original.Intents[0].Interest = "cancelled"
	r.owner.store.mu.Lock()
	err := r.owner.store.replaceIntentRuntimeLocked(original.Revision, original)
	r.owner.store.unlockControl()
	if err != nil {
		t.Fatal(err)
	}
	identity := original.Executions[0].Identity
	a := metadataAdapter(t, r, func(context.Context, string, string) (githubclient.Repo, error) {
		return githubclient.Repo{ID: 99, Owner: identity.Owner, Name: identity.Name, Public: true, DefaultBranch: "main"}, nil
	})
	first, err := r.BeginIntent(intentCaller("operator:test"), "first-reused-slug", identity.Owner, identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := r.owner.store.Snapshot()
	if _, err := a.acquire(*first.probe); !errors.Is(err, githubclient.ErrVisibilityChanged) {
		t.Fatal(err)
	}
	revoked, _ := r.owner.store.Snapshot()
	if revoked.Revision != before.Revision+2 {
		t.Fatal("metadata batch was not one commit plus its own failed probe")
	}
	for _, e := range revoked.Executions {
		if e.State != executionUnavailable {
			t.Fatal("multi-ID mismatch partially revoked")
		}
	}
	for _, i := range revoked.Intents {
		if i.ID == original.Intents[0].ID && (i.State != "unavailable" || i.Interest != "cancelled") {
			t.Fatal("cancelled interest retained serving state or was rewritten")
		}
	}
	r.owner.store.mu.Lock()
	future := time.Now().Add(3 * time.Minute)
	r.now = func() time.Time { return future }
	r.owner.store.mu.Unlock()
	second, err := r.BeginIntent(intentCaller("operator:test"), "new-action-reused-slug", identity.Owner, identity.Name)
	if err != nil {
		t.Fatal(err)
	}
	if seed, err := a.acquire(*second.probe); err != nil || seed.repo.ID != 99 {
		t.Fatalf("historical tombstone prevented new public action: %v", err)
	}
	after, _ := r.owner.store.Snapshot()
	if !reflect.DeepEqual(revoked.Executions, after.Executions) {
		t.Fatal("new identity mutated historical executions")
	}
	for _, old := range revoked.Intents {
		for _, current := range after.Intents {
			if old.ID == current.ID && !reflect.DeepEqual(old, current) {
				t.Fatal("new identity mutated historical receipt")
			}
		}
	}
}

func TestProbeMetadataAssociationRegistryBoundIncludesDeferredRemoval(t *testing.T) {
	r, _ := intentRuntimeFixture(t, 64)
	// Draining the populated association registry persists many probe endings.
	// Baseline race runs exceed the generic 1s small-fixture cleanup deadline.
	// This runs after the gate-close defer and before generic idempotent cleanup.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		started := time.Now()
		err := r.Close(ctx)
		t.Logf("registry fixture physical close: %s", time.Since(started))
		if err != nil {
			t.Fatalf("registry fixture close: %v", err)
		}
		if !r.lifecycle.physicalDrained.Load() {
			t.Fatal("registry fixture did not physically drain")
		}
		select {
		case <-r.drained:
		default:
			t.Fatal("registry fixture retained runtime work")
		}
	})
	r.owner.store.mu.Lock()
	r.policy.limits.GlobalStarts = 1000
	r.owner.store.mu.Unlock()
	entered, release := make(chan struct{}), make(chan struct{})
	reader := probeMetadataReader(func(_ context.Context, _, name string) (githubclient.Repo, error) {
		if name == "common" {
			close(entered)
			<-release
			return githubclient.Repo{}, errors.New("transient")
		}
		n, err := strconv.Atoi(strings.TrimPrefix(name, "alias-"))
		if err != nil {
			return githubclient.Repo{}, err
		}
		canonical := "common"
		if n >= 64 {
			canonical = name
		}
		return githubclient.Repo{ID: int64(n), Owner: "owner", Name: canonical, Public: true, DefaultBranch: "main"}, nil
	})
	limits := githubclient.DefaultVisibilityLimits()
	limits.MaxActive = 128
	limits.MaxWaiters = 512
	limits.MaxPerKey = 128
	a, err := newProbeAcquisitionAdapter(r, reader, analysis.DefaultLimits(), limits)
	if err != nil {
		t.Fatal(err)
	}
	defer a.gate.Close()
	makeIntent := func(n int, name string) probeHandle {
		t.Helper()
		result, err := r.BeginIntent(intentCaller(fmt.Sprintf("operator:registry-%d", n)), fmt.Sprintf("registry-action-%016d", n), "owner", name)
		if err != nil {
			t.Fatal(err)
		}
		return *result.probe
	}
	handles := make([]probeHandle, 0, 63)
	for n := 1; n <= 63; n++ {
		h := makeIntent(n, fmt.Sprintf("alias-%d", n))
		if _, err := a.acquire(h); err != nil {
			t.Fatal(err)
		}
		handles = append(handles, h)
	}
	blocked := makeIntent(100, "common")
	done := make(chan error, 1)
	go func() { _, err := a.acquire(blocked); done <- err }()
	<-entered
	if _, err := r.endProbe(handles[0], probeCallerCancelled); err != nil {
		t.Fatal(err)
	}
	h64 := makeIntent(64, "alias-64")
	if _, err := a.acquire(h64); err != nil {
		t.Fatal(err)
	}
	if _, err := r.endProbe(handles[1], probeCallerCancelled); err != nil {
		t.Fatal(err)
	}
	h65 := makeIntent(65, "alias-65")
	if _, err := a.acquire(h65); !errors.Is(err, githubclient.ErrVisibilityBusy) {
		t.Fatalf("registry overflow: %v", err)
	}
	r.owner.store.mu.Lock()
	count := len(r.associations)
	r.owner.store.mu.Unlock()
	if count != 64 {
		t.Fatalf("deferred records not counted: %d", count)
	}
	close(release)
	if err := <-done; err == nil {
		t.Fatal("transient lookup accepted")
	}
	r.owner.store.mu.Lock()
	count = len(r.associations)
	r.owner.store.mu.Unlock()
	if count != 62 {
		t.Fatalf("bounded barrier sweep leaked deferred removals: %d", count)
	}
}

// Existing metadata regressions now traverse the consumed ref boundary too.
func (f probeMetadataReader) ResolveRef(context.Context, string, string, string) (string, error) {
	return strings.Repeat("a", 40), nil
}
