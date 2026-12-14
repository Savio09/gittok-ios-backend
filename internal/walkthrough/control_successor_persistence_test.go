package walkthrough

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"testing"
	"time"
)

func TestSuccessorInsertionUncertainAcknowledgmentRetainsSingleClaim(t *testing.T) {
	for _, phase := range []controlStorePhase{controlBeforeWrite, controlBeforeFileSync, controlBeforeClose, controlBeforeRename, controlAfterRename, controlBeforeDirectorySync, controlBeforeReadback, controlBeforeReturn} {
		t.Run(string(phase), func(t *testing.T) {
			var cfg offlineAdmissionConfig
			o, f := offlineAdmissionCustom(t, func(c *offlineAdmissionConfig) { cfg = *c }, nil, nil)
			parent := successorNoPaidParent(t, o)
			request := intentRequest{2, parent.intent.ID, 43}
			before := controlLedgerBytes(t, f.ledgerPath)
			o.runtime.owner.store.testHook = func(at controlStorePhase, _ *os.File) error {
				if at == phase {
					return errors.New("temporary child acknowledgment cut")
				}
				return nil
			}
			child, err := o.beginSuccessor(intentCaller("operator:test"), "lost-successor-acknowledgment", "owner", "repo", request)
			if err == nil || child.probe != nil {
				t.Fatal("uncertain insertion issued authority", err)
			}
			_ = o.Close(context.Background())
			reopened, err := openOfflineAdmissionOwner(context.Background(), cfg, o.adapter.client)
			if err != nil {
				if phase == controlAfterRename || phase == controlBeforeDirectorySync || phase == controlBeforeReadback || phase == controlBeforeReturn {
					t.Fatal("committed child did not reopen", err)
				}
				if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
					t.Fatal("pending refusal changed ledger")
				}
				return
			}
			defer reopened.Close(context.Background())
			snap, err := reopened.runtime.owner.store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if phase == controlBeforeWrite {
				if len(snap.Intents) != 1 {
					t.Fatal("pre-write child retained")
				}
				return
			}
			if len(snap.Intents) != 2 {
				t.Fatal("committed child lost", len(snap.Intents))
			}
			replay, err := reopened.beginSuccessor(intentCaller("operator:test"), "lost-successor-acknowledgment", "owner", "repo", request)
			if err != nil || replay.probe != nil || replay.observation.intent.State != "interrupted" || replay.observation.intent.request() != request {
				t.Fatal("lost acknowledgment regenerated child", err)
			}
			if _, err = reopened.beginSuccessor(intentCaller("operator:test"), "other-after-lost-acknowledgment", "owner", "repo", request); !errors.Is(err, errSuccessorExists) {
				t.Fatal("reopen admitted sibling", err)
			}
			if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("uncertain acknowledgment changed financial history")
			}
		})
	}
}
func TestSuccessorCancellationDuringInsertionRetainsOnlyTombstone(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	parent := successorNoPaidParent(t, o)
	ctx, cancel := context.WithCancel(intentCaller("operator:test"))
	defer cancel()
	o.runtime.owner.store.testHook = func(at controlStorePhase, _ *os.File) error {
		if at == controlBeforeFileSync {
			cancel()
		}
		return nil
	}
	req := intentRequest{2, parent.intent.ID, 43}
	got, err := o.beginSuccessor(ctx, "cancelled-successor-insertion", "owner", "repo", req)
	if !errors.Is(err, context.Canceled) || got.probe != nil || got.observation.intent.State != "cancelled" {
		t.Fatal("cancelled insertion retained dispatch authority", err)
	}
	replay, err := o.beginSuccessor(intentCaller("operator:test"), "cancelled-successor-insertion", "owner", "repo", req)
	if err != nil || replay.probe != nil || replay.observation.intent.ID != got.observation.intent.ID {
		t.Fatal("cancelled key regenerated", err)
	}
}
func TestSuccessorInsertionCapacityAndChronologyRefuseWithoutHistoryMutation(t *testing.T) {
	for _, bound := range []string{"records", "bytes", "revision", "rollback"} {
		t.Run(bound, func(t *testing.T) {
			o, f := offlineAdmissionFixture(t)
			parent := successorNoPaidParent(t, o)
			s := o.runtime.owner.store
			candidate, _ := s.Snapshot()
			if bound == "records" || bound == "bytes" {
				for n := 1; len(candidate.Intents) < maxControlRecords; n++ {
					i := controlIntentFixture(n)
					i.State, i.Reason, i.Interest = "cancelled", "cancelled", "cancelled"
					i.Terminal = i.Updated
					if bound == "records" {
						raw, _ := json.Marshal(i)
						i.GrowthCeiling = len(raw)
					}
					candidate.Intents = append(candidate.Intents, i)
					if bound == "bytes" {
						if _, err := encodeControlSnapshot(candidate); errors.Is(err, errControlCapacity) {
							candidate.Intents = candidate.Intents[:len(candidate.Intents)-1]
							break
						} else if err != nil {
							t.Fatal(err)
						}
					}
				}
				seedIntentSnapshot(t, s, candidate)
			} else if bound == "revision" {
				candidate.Revision = math.MaxUint64
				raw, err := encodeControlSnapshot(candidate)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(f.path, raw, 0600); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(f.path)
				if err != nil {
					t.Fatal(err)
				}
				s.snapshot, s.snapshotInfo, s.digest = candidate, info, sha256.Sum256(raw)
			} else {
				o.runtime.now = func() time.Time { return parent.intent.Created.Add(-time.Second) }
			}
			before := mustControlBytes(t, f.path)
			ledger := controlLedgerBytes(t, f.ledgerPath)
			got, err := o.beginSuccessor(intentCaller("operator:test"), fmt.Sprintf("bounded-successor-%s", bound), "owner", "repo", intentRequest{2, parent.intent.ID, 43})
			if err == nil || got.probe != nil || s.failed || !bytes.Equal(before, mustControlBytes(t, f.path)) || !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("bound bypassed or changed history", err)
			}
			old, err := o.runtime.BeginIntent(intentCaller("operator:test"), "action-key-0000000000000001", "owner", "repo")
			if err != nil || old.observation.intent.ID != parent.intent.ID || old.probe != nil {
				t.Fatal("bound lost old key", err)
			}
		})
	}
}

func TestSuccessorAdviceDoesNotAuthorizeAfterNewGlobalAccountingHold(t *testing.T) {
	var cfg offlineAdmissionConfig
	o, f := offlineAdmissionCustom(t, func(c *offlineAdmissionConfig) { cfg = *c }, nil, nil)
	parent := successorNoPaidParent(t, o)
	requireAdviceReason(t, o, parent.intent.ID, 43, "eligible")
	o.accountingMu.Lock()
	_, err := o.ledger.Reserve("temporary-unattributed-successor", "responses-v1-1", 1)
	o.accountingMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err = o.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	reopened, err := openOfflineAdmissionOwner(context.Background(), cfg, o.adapter.client)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(context.Background())
	before := controlLedgerBytes(t, f.ledgerPath)
	control := mustControlBytes(t, f.path)
	if _, err = reopened.beginSuccessor(intentCaller("operator:test"), "advice-before-new-hold", "owner", "repo", intentRequest{2, parent.intent.ID, 43}); !errors.Is(err, errSuccessorUnavailable) {
		t.Fatal("remembered advice bypassed reconciled hold", err)
	}
	replay, err := reopened.runtime.BeginIntent(intentCaller("operator:test"), "action-key-0000000000000001", "owner", "repo")
	if err != nil || replay.probe != nil || replay.observation.intent.ID != parent.intent.ID {
		t.Fatal("hold lost old history", err)
	}
	if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) || !bytes.Equal(control, mustControlBytes(t, f.path)) {
		t.Fatal("hold refusal mutated history")
	}
}
