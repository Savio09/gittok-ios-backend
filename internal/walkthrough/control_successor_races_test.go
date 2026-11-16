package walkthrough

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestSuccessorAdmissionRechecksActualAccountingForQueuedAndReady(t *testing.T) {
	for _, ready := range []bool{false, true} {
		t.Run(map[bool]string{false: "queued", true: "ready"}[ready], func(t *testing.T) {
			o, f := offlineAdmissionFixture(t)
			if ready {
				storedReadyFixture(t, o, true)
			}
			parent := successorNoPaidParent(t, o)
			child, err := o.beginSuccessor(intentCaller("operator:test"), "recheck-child-action", "owner", "repo", intentRequest{2, parent.intent.ID, metadataRepo().ID})
			if err != nil {
				t.Fatal(err)
			}
			run, err := o.adapter.startAcquisition(*child.probe)
			if err != nil {
				t.Fatal(err)
			}
			defer run.returned()
			seed, err := o.adapter.acquireSeed(run)
			if err != nil {
				t.Fatal(err)
			}
			// Model an unacknowledged owned reservation after insertion and source lookup.
			o.accountingMu.Lock()
			_, err = o.ledger.Reserve("temporary-unacknowledged-successor", "responses-v1-1", 1)
			o.accountingMu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			before := controlLedgerBytes(t, f.ledgerPath)
			if _, err = o.adapter.admitSeed(seed); !errors.Is(err, errControlAccountingUnreconciled) {
				t.Fatal("admitted after accounting uncertainty", err)
			}
			s := o.runtime.owner.store
			s.mu.Lock()
			failed := s.failed
			count := len(s.snapshot.Executions)
			s.unlockControl()
			want := 0
			if ready {
				want = 1
			}
			if !failed || count != want || !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("refusal changed execution or financial history")
			}
		})
	}
}

func TestSuccessorTargetMismatchStillRevokesConcretePriorMembership(t *testing.T) {
	var refs atomic.Int32
	client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) {
		r := metadataRepo()
		r.ID = 44
		return r, nil
	}, resolve: func(context.Context, string, string, string) (string, error) {
		refs.Add(1)
		return strings.Repeat("a", 40), nil
	}}
	o, f := offlineAdmissionCustom(t, nil, nil, client)
	old, _ := storedReadyFixture(t, o, true)
	parent := successorNoPaidParent(t, o)
	child, err := o.beginSuccessor(intentCaller("operator:test"), "mismatch-revokes-membership", "owner", "repo", intentRequest{2, parent.intent.ID, 43})
	if err != nil {
		t.Fatal(err)
	}
	before := controlLedgerBytes(t, f.ledgerPath)
	_, err = o.adapter.acquireAndAdmit(*child.probe)
	if !errors.Is(err, errTargetIdentityChanged) || !errors.Is(err, githubclient.ErrVisibilityChanged) {
		t.Fatal("mismatch lost concrete revocation", err)
	}
	snapshot, err := o.runtime.owner.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Executions) != 1 || snapshot.Executions[0].ID != old.ID || snapshot.Executions[0].State != executionUnavailable || snapshot.Executions[0].Reason != "source_unavailable" {
		t.Fatal("old membership stayed reusable")
	}
	for _, i := range snapshot.Intents {
		if i.ID == child.probe.id && (i.State != "failed" || i.Reason != "target_identity_changed" || i.Identity != nil || i.ExpectedGitHubID != 43) {
			t.Fatal("mismatch changed asserted target", i)
		}
	}
	if refs.Load() != 0 || !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("mismatch dispatched ref or changed ledger")
	}
}

func TestSuccessorBeginWaitsForActualParentSourceRetirement(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var once sync.Once
	client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) {
		once.Do(func() { close(entered); <-release })
		return metadataRepo(), nil
	}, resolve: func(context.Context, string, string, string) (string, error) { return strings.Repeat("a", 40), nil }}
	o, _ := offlineAdmissionCustom(t, nil, nil, client)
	parent := startIntent(t, o.runtime, 1)
	done := make(chan error, 1)
	go func() { _, err := o.adapter.acquireAndAdmit(*parent.probe); done <- err }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("parent source not entered")
	}
	if _, err := o.runtime.endProbe(*parent.probe, probeCallerCancelled); err != nil {
		t.Fatal(err)
	}
	req := intentRequest{2, parent.probe.id, 43}
	if _, err := o.beginSuccessor(intentCaller("operator:test"), "physical-retirement-child", "owner", "repo", req); !errors.Is(err, errSuccessorUnavailable) {
		t.Fatal("retained source authorized successor", err)
	}
	unblock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("source owner did not retire")
	}
	got, err := o.beginSuccessor(intentCaller("operator:test"), "physical-retirement-child", "owner", "repo", req)
	if err != nil || got.probe == nil {
		t.Fatal("retired source still refused", err)
	}
}

func TestSuccessorConcreteRevocationAfterLookupBlocksQueuedAndReady(t *testing.T) {
	for _, ready := range []bool{false, true} {
		t.Run(map[bool]string{false: "queued", true: "ready"}[ready], func(t *testing.T) {
			var changed atomic.Bool
			client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) {
				r := metadataRepo()
				if changed.Load() {
					r.ID = 44
				}
				return r, nil
			}, resolve: func(context.Context, string, string, string) (string, error) { return strings.Repeat("a", 40), nil }}
			o, f := offlineAdmissionCustom(t, nil, nil, client)
			if ready {
				storedReadyFixture(t, o, true)
			}
			parent := successorNoPaidParent(t, o)
			child, err := o.beginSuccessor(intentCaller("operator:test"), "after-lookup-revocation", "owner", "repo", intentRequest{2, parent.intent.ID, metadataRepo().ID})
			if err != nil {
				t.Fatal(err)
			}
			run, err := o.adapter.startAcquisition(*child.probe)
			if err != nil {
				t.Fatal(err)
			}
			defer run.returned()
			seed, err := o.adapter.acquireSeed(run)
			if err != nil {
				t.Fatal(err)
			}
			changed.Store(true)
			if permit, err := o.adapter.gate.Acquire(context.Background(), githubclient.VisibilityIdentity{RepoID: metadataRepo().ID, Owner: "owner", Name: "repo"}); err == nil {
				permit.Close()
				t.Fatal("changed target passed gate")
			}
			before := controlLedgerBytes(t, f.ledgerPath)
			if _, err = o.adapter.admitSeed(seed); err == nil {
				t.Fatal("revocation failed to fence child")
			}
			_ = o.adapter.finishAcquisitionError(*child.probe, err)
			snap, err := o.runtime.owner.store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			for _, i := range snap.Intents {
				if i.ID == child.probe.id && (i.ExpectedGitHubID != metadataRepo().ID || i.Identity != nil || i.ExecutionID != "" || i.State == "probe") {
					t.Fatal("revoked child gained authority", i)
				}
			}
			want := 0
			if ready {
				want = 1
				if snap.Executions[0].State != executionUnavailable {
					t.Fatal("old ready remained usable")
				}
			}
			if len(snap.Executions) != want || !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("revocation dispatched execution or mutated accounting")
			}
		})
	}
}
