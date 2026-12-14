package walkthrough

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func adviceReadyFixture(t *testing.T) (*offlineAdmissionOwner, *queuedExecution, *receiptReadSource, controlOwnersFixture) {
	t.Helper()
	_, source, draft, review := engineInvestigation(t)
	source.repo.ID = 42
	counted := &receiptReadSource{PublicGitHub: source}
	calls := 0
	o, f := workerFixture(t, counted, nil, func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	})
	started, err := o.runtime.BeginIntent(intentCaller("operator:test"), "advice-same-canonical-action", "owner", "project")
	if err != nil || started.probe == nil {
		t.Fatal("probe", err)
	}
	admitted, err := o.adapter.acquireAndAdmit(*started.probe)
	if err != nil {
		t.Fatal(err)
	}
	s := o.runtime.owner.store
	s.mu.Lock()
	q := o.runtime.queues[admitted.observation.intent.ExecutionID]
	s.unlockControl()
	if q == nil || waitWorkerClean(t, q).State != executionReady {
		t.Fatal("ready fixture")
	}
	return o, q, counted, f
}

func TestSuccessorAdviceReadyDispositionAndRevocation(t *testing.T) {
	for _, mode := range []string{"same", "changed", "unverified", "still_public"} {
		t.Run(mode, func(t *testing.T) {
			o, q, source, f := adviceReadyFixture(t)
			before, _ := o.runtime.owner.store.Snapshot()
			ledger := controlLedgerBytes(t, f.ledgerPath)
			target := q.identity.RepoID
			want := "use_existing"
			if mode != "same" {
				target++
				want = "target_unverified"
			}
			source.poll = func(ctx context.Context, owner, name string) (githubclient.Repo, error) {
				if mode == "unverified" {
					return githubclient.Repo{}, errors.New("PRIVATE_TRANSIENT")
				}
				repo, err := source.PublicGitHub.GetRepo(ctx, owner, name)
				if mode == "changed" {
					repo.ID = target
				}
				return repo, err
			}
			if mode == "changed" {
				want = "eligible"
			}
			if mode == "unverified" {
				want = "source_unverified"
			}
			got, err := o.readSuccessorAdvice(intentCaller("operator:test"), q.creator.id, target)
			if err != nil {
				t.Fatal(err)
			}
			if got.Reason != want || (got.Decision == "eligible") != (want == "eligible") {
				t.Fatalf("advice=%+v", got)
			}
			if got.Predecessor.GitHubID != q.identity.RepoID {
				t.Fatal("historical identity replaced")
			}
			after, _ := o.runtime.owner.store.Snapshot()
			if !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) || !reflect.DeepEqual(before.Accounting, after.Accounting) || !reflect.DeepEqual(before.Executions[0].Calls, after.Executions[0].Calls) || len(after.Intents) != len(before.Intents) {
				t.Fatal("advice changed financial/action history")
			}
			if mode == "changed" && got.Predecessor.DurableState != "unavailable" {
				t.Fatal("ready membership was not retired")
			}
			replay, err := o.runtime.BeginIntent(intentCaller("operator:test"), "advice-same-canonical-action", "owner", "project")
			if err != nil || replay.probe != nil || replay.observation.intent.ID != q.creator.id || len(after.Intents) != 1 {
				t.Fatal("advice changed original-key replay", err)
			}

		})
	}
}

func TestSuccessorAdviceNoPaidProbeAndExpiredOutcome(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	started := startIntent(t, o.runtime, 1)
	if _, err := o.runtime.endProbe(*started.probe, probeCallerCancelled); err != nil {
		t.Fatal(err)
	}
	s := o.runtime.owner.store
	s.mu.Lock()
	prior := *o.runtime.intentLocked(started.probe.id)
	now := prior.RetryUntil.Add(time.Second)
	o.runtime.now = func() time.Time { return now }
	o.runtime.policy.now = o.runtime.now
	s.unlockControl()
	got, err := o.readSuccessorAdvice(intentCaller("operator:test"), prior.ID, 43)
	if err != nil {
		t.Fatal(err)
	}
	if got.Reason != "eligible" || got.Predecessor.DurableState != prior.State || got.Predecessor.Availability.Reason != "receipt_expired" {
		t.Fatalf("outcome overwritten by expiry: %+v", got)
	}
}
