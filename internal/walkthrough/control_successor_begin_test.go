package walkthrough

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func successorNoPaidParent(t *testing.T, o *offlineAdmissionOwner) intentObservation {
	t.Helper()
	begun := startIntent(t, o.runtime, 1)
	parent, err := o.runtime.endProbe(*begun.probe, probeCallerCancelled)
	if err != nil {
		t.Fatal(err)
	}
	return parent
}
func TestSuccessorBeginConcurrentKeysReplayAndFinancialHistory(t *testing.T) {
	for _, sameKey := range []bool{true, false} {
		t.Run(fmt.Sprint(sameKey), func(t *testing.T) {
			o, f := offlineAdmissionFixture(t)
			parent := successorNoPaidParent(t, o)
			request := intentRequest{2, parent.intent.ID, 43}
			before, _ := o.runtime.owner.store.Snapshot()
			ledger := controlLedgerBytes(t, f.ledgerPath)
			var wg sync.WaitGroup
			results := make(chan beginIntentResult, 8)
			errs := make(chan error, 8)
			for n := 0; n < 8; n++ {
				wg.Add(1)
				go func(n int) {
					defer wg.Done()
					key := "successor-exact-action"
					if !sameKey {
						key = fmt.Sprintf("successor-other-%016d", n)
					}
					result, err := o.beginSuccessor(intentCaller("operator:test"), key, "owner", "repo", request)
					results <- result
					errs <- err
				}(n)
			}
			wg.Wait()
			close(results)
			close(errs)
			creators, conflicts := 0, 0
			id := ""
			for result := range results {
				if result.probe != nil {
					creators++
				}
				if result.observation.intent.ID != "" {
					if id != "" && id != result.observation.intent.ID {
						t.Fatal("duplicate made distinct receipt")
					}
					id = result.observation.intent.ID
				}
			}
			for err := range errs {
				if errors.Is(err, errSuccessorExists) {
					conflicts++
				} else if err != nil {
					t.Fatal(err)
				}
			}
			after, _ := o.runtime.owner.store.Snapshot()
			if creators != 1 || len(after.Intents) != 2 || sameKey && conflicts != 0 || !sameKey && conflicts != 7 {
				t.Fatal("single child authority", creators, conflicts)
			}
			if !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) || !reflect.DeepEqual(before.Accounting, after.Accounting) {
				t.Fatal("insertion changed accounting")
			}
			old := o.runtime.intentLocked(parent.intent.ID)
			if !reflect.DeepEqual(*old, parent.intent) {
				t.Fatal("parent was rewritten")
			}
			advice, err := o.readSuccessorAdvice(intentCaller("operator:test"), parent.intent.ID, 43)
			if err != nil || advice.Reason != "successor_exists" {
				t.Fatal("advice omitted durable claim", err, advice.Reason)
			}
		})
	}
}
func TestSuccessorAssertionRefusesBeforeRefAndRetainsExactTombstone(t *testing.T) {
	var refs atomic.Int32
	client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) {
		repo := metadataRepo()
		repo.ID = 44
		return repo, nil
	}, resolve: func(context.Context, string, string, string) (string, error) {
		refs.Add(1)
		return "", errors.New("unexpected ref")
	}}
	o, f := offlineAdmissionCustom(t, nil, nil, client)
	parent := successorNoPaidParent(t, o)
	request := intentRequest{2, parent.intent.ID, 43}
	before := controlLedgerBytes(t, f.ledgerPath)
	begun, err := o.beginSuccessor(intentCaller("operator:test"), "asserted-target-action", "owner", "repo", request)
	if err != nil || begun.probe == nil {
		t.Fatal(err)
	}
	if _, err = o.adapter.acquire(*begun.probe); !errors.Is(err, errTargetIdentityChanged) {
		t.Fatal("target assertion not enforced", err)
	}
	replay, err := o.beginSuccessor(intentCaller("operator:test"), "asserted-target-action", "owner", "repo", request)
	i := replay.observation.intent
	if err != nil || replay.probe != nil || i.ID != begun.probe.id || i.State != "failed" || i.Reason != "target_identity_changed" || i.Identity != nil || i.ExpectedGitHubID != 43 || i.PredecessorReceiptID != parent.intent.ID || refs.Load() != 0 || !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("mismatch replay changed request/history or performed work", err)
	}
}
func TestSuccessorNoPaidParentAdmitsWithOneOwnedSlot(t *testing.T) {
	o, _ := offlineAdmissionCustom(t, func(c *offlineAdmissionConfig) { c.MaxJobs = 1; c.Admission.ActivePerCaller = 1 }, nil, nil)
	parent := successorNoPaidParent(t, o)
	begun, err := o.beginSuccessor(intentCaller("operator:test"), "one-owned-successor-slot", "owner", "repo", intentRequest{2, parent.intent.ID, metadataRepo().ID})
	if err != nil {
		t.Fatal(err)
	}
	result, err := o.adapter.acquireAndAdmit(*begun.probe)
	if err != nil || result.observation.intent.State != "queued" {
		t.Fatal("admission double-counted child slot", err)
	}
}
