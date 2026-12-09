package walkthrough

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type workerRoutedSource struct{ *investigationFake }

func (g workerRoutedSource) GetRepo(ctx context.Context, owner, name string) (githubclient.Repo, error) {
	if name == "repo" {
		return metadataRepo(), nil
	}
	return g.investigationFake.GetRepo(ctx, owner, name)
}
func TestWorkerAccountingRefreshAcrossBlockedArtifactWork(t *testing.T) {
	for _, ready := range []bool{true, false} {
		t.Run(map[bool]string{true: "ready-read", false: "queue-preparation"}[ready], func(t *testing.T) {
			_, base, _, _ := engineInvestigation(t)
			base.repo.ID = 13
			entered, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			o, _ := workerFixture(t, workerRoutedSource{base}, nil, func(*http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					close(entered)
					<-release
				}
				return engineHTTP(t, engineMessage(t, map[string]bool{"invalid": true})), nil
			})
			if ready {
				storedReadyFixture(t, o, true)
			}
			first, err := o.runtime.BeginIntent(intentCaller("operator:test"), "worker-freshness-original", "owner", "work")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = o.adapter.acquireAndAdmit(*first.probe); err != nil {
				t.Fatal(err)
			}
			<-entered
			before, _ := o.runtime.owner.store.Snapshot()
			// Block actual immutable Read/Reserve, not the accounting sequence or control.
			o.artifacts.mu.Lock()
			locked := true
			defer func() {
				if locked {
					o.artifacts.mu.Unlock()
				}
			}()
			second := startIntent(t, o.runtime, 880)
			done := make(chan error, 1)
			go func() { _, err := o.adapter.acquireAndAdmit(*second.probe); done <- err }()
			deadline := time.Now().Add(3 * time.Second)
			for {
				s := o.runtime.owner.store
				s.mu.Lock()
				installed := second.probe.session.run != nil && second.probe.session.run.admission != nil
				s.unlockControl()
				if installed {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("did not reach artifact work")
				}
				time.Sleep(time.Millisecond)
			}
			close(release)
			for {
				snapshot, err := o.runtime.owner.store.Snapshot()
				if err != nil {
					t.Fatal(err)
				}
				if snapshot.Accounting.InventorySHA256 != before.Accounting.InventorySHA256 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("blocked artifact work held accounting sequence")
				}
				time.Sleep(time.Millisecond)
			}
			o.artifacts.mu.Unlock()
			locked = false
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("legitimate checkpoint advancement rejected: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("admission did not finish")
			}
			snapshot, err := o.runtime.owner.store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if ready {
				for _, i := range snapshot.Intents {
					if i.ID == second.observation.intent.ID && i.State != "ready" {
						t.Fatalf("ready receipt: %+v", i)
					}
				}
			}
		})
	}
}
func TestWorkerTrueUnacknowledgedInventoryStillPoisonsAdmission(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	if _, err := o.ledger.Reserve("outside-sequence", "call", 1); err != nil {
		t.Fatal(err)
	}
	started := startIntent(t, o.runtime, 881)
	if _, err := o.adapter.acquireAndAdmit(*started.probe); !errors.Is(err, errControlAccountingUnreconciled) {
		t.Fatalf("unacknowledged inventory accepted: %v", err)
	}
	if _, err := o.runtime.owner.store.Snapshot(); err == nil {
		t.Fatal("owner not poisoned")
	}
}
func TestWorkerSourceCopiedAndForeignArgumentsCannotRecordAttempt(t *testing.T) {
	_, source, _, _ := engineInvestigation(t)
	entered, release := make(chan struct{}), make(chan struct{})
	o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		close(entered)
		<-release
		return nil, errors.New("offline unknown")
	})
	q := workerAdmit(t, o, 1)
	<-entered
	before, _ := o.runtime.owner.store.Snapshot()
	w := q.worker
	source.mu.Lock()
	prior := source.metadata
	source.mu.Unlock()
	if _, err := w.source.GetTree(w.ctx, q.identity.Owner, q.identity.Name, "foreign", githubclient.DefaultTreeLimits()); err == nil {
		t.Fatal("foreign tree commit accepted")
	}
	source.mu.Lock()
	afterMetadata := source.metadata
	source.mu.Unlock()
	if prior != afterMetadata {
		t.Fatal("foreign tree commit performed metadata I/O")
	}
	copied := *w.source
	for _, s := range []*workerSource{w.source, &copied} {
		owner := q.identity.Owner
		if s == w.source {
			owner = "foreign"
		}
		if _, err := s.GetFileContents(w.ctx, owner, q.identity.Name, q.identity.Commit, []string{"new.go"}, githubclient.ContentLimits{MaxFiles: 1, MaxFileBytes: 16, MaxTotalBytes: 16}); err == nil {
			t.Fatal("foreign/copy source accepted")
		}
	}
	after, _ := o.runtime.owner.store.Snapshot()
	if after.Revision != before.Revision {
		t.Fatal("foreign source mutated control")
	}
	copyDriver := *w.calls
	copyDriver.receipts = nil
	source.mu.Lock()
	beforeCopy := source.metadata
	source.mu.Unlock()
	if _, err := copyDriver.ReservePlans(w.ctx, q.id, []engineCallPlan{{Ordinal: 1}}); err == nil {
		t.Fatal("copied driver acquired fresh metadata")
	}
	source.mu.Lock()
	afterCopy := source.metadata
	source.mu.Unlock()
	if beforeCopy != afterCopy {
		t.Fatal("copied driver performed source I/O before refusal")
	}
	copyDriver.receipts = w.calls.receipts
	for _, receipt := range copyDriver.receipts {
		if err := copyDriver.ReleaseUnused(receipt.reservation); err == nil {
			t.Fatal("copied call driver consumed authority")
		}
		break
	}
	close(release)
	waitWorkerClean(t, q)
}

type workerAliasBarrierSource struct {
	*investigationFake
	lookups          atomic.Int32
	entered, release chan struct{}
}

func (g *workerAliasBarrierSource) GetRepo(ctx context.Context, owner, name string) (githubclient.Repo, error) {
	if name == "repo" && g.lookups.Add(1) == 2 {
		close(g.entered)
		<-g.release
	}
	return g.investigationFake.GetRepo(ctx, owner, name)
}
func TestWorkerPendingAliasHoldsFinalCompletionAfterPhysicalReturn(t *testing.T) {
	_, base, draft, _ := engineInvestigation(t)
	source := &workerAliasBarrierSource{investigationFake: base, entered: make(chan struct{}), release: make(chan struct{})}
	provider, release := make(chan struct{}), make(chan struct{})
	o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		close(provider)
		<-release
		return engineHTTP(t, engineCall(t, "submit_story", draft, "late")), nil
	})
	q := workerAdmit(t, o, 1)
	<-provider
	second := startIntent(t, o.runtime, 992)
	lookupDone := make(chan error, 1)
	go func() { _, err := o.adapter.acquire(*second.probe); lookupDone <- err }()
	<-source.entered
	status, c, err := q.handle.Terminate(githubclient.QueueCancelled)
	if status != githubclient.TerminationPending || err != nil {
		t.Fatalf("termination %v %v", status, err)
	}
	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for {
		s := o.runtime.owner.store
		s.mu.Lock()
		returned, released := q.worker.returned, q.released
		s.unlockControl()
		if returned && released {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not physically release")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-c.Done():
		t.Fatal("pending requested alias lost retention")
	default:
	}
	close(source.release)
	if err := <-lookupDone; err == nil {
		t.Fatal("intervening cancellation fence accepted stale lookup")
	}
	waitWorkerClean(t, q)
	select {
	case <-c.Done():
	default:
		t.Fatal("barrier drop did not finish shared attempt")
	}
}
