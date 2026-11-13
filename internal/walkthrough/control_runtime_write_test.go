package walkthrough

import (
	"bytes"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"
)

type intentRuntimeWriter interface {
	replaceIntentRuntimeLocked(uint64, controlSnapshot) error
}

func TestControlRuntimeReplacementPreservesEvidence(t *testing.T) {
	f := reconciledOpenFixture(t)
	s, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	writer, ok := any(s).(intentRuntimeWriter)
	if !ok {
		t.Fatal("reconciled owner lacks the private runtime replacement boundary")
	}
	before, _ := s.Snapshot()
	ledger := controlLedgerBytes(t, f.ledgerPath)
	marker := mustControlBytes(t, f.path+".lock")
	candidate := cloneControlSnapshot(before)
	candidate.Intents = append(candidate.Intents, controlIntentFixture(1))
	// Holding the artifact lock makes accidental runtime dependency checks fail
	// the bounded completion assertion instead of silently accepting lock nesting.
	f.artifacts.mu.Lock()
	done := make(chan error, 1)
	go func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		done <- writer.replaceIntentRuntimeLocked(before.Revision, candidate)
	}()
	select {
	case err := <-done:
		f.artifacts.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		f.artifacts.mu.Unlock()
		<-done
		t.Fatal("runtime writer acquired artifact dependency lock")
	}
	got, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != before.Revision+1 || len(got.Intents) != 1 || !reflect.DeepEqual(got.Accounting, before.Accounting) || !reflect.DeepEqual(got.Migration, before.Migration) || !reflect.DeepEqual(got.Executions, before.Executions) || s.ownerStartRevision != before.Accounting.OwnerStartRevision {
		t.Fatal("runtime replacement changed immutable evidence or incarnation")
	}
	if !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) || !bytes.Equal(marker, mustControlBytes(t, f.path+".lock")) {
		t.Fatal("runtime replacement changed accounting or marker")
	}
	candidate = cloneControlSnapshot(got)
	candidate.Accounting.OwnerStartRevision++
	s.mu.Lock()
	err = writer.replaceIntentRuntimeLocked(got.Revision, candidate)
	s.mu.Unlock()
	if !errors.Is(err, errControlSnapshot) || s.failed {
		t.Fatalf("invalid preflight changed healthy owner: %v", err)
	}
	if after, err := s.Snapshot(); err != nil || !reflect.DeepEqual(after, got) {
		t.Fatal("invalid candidate changed snapshot")
	}
}

func TestControlRuntimeReplacementFailsClosedAtEveryWritePhase(t *testing.T) {
	for _, phase := range []controlStorePhase{controlBeforeWrite, controlBeforeFileSync, controlBeforeClose, controlBeforeRename, controlAfterRename, controlBeforeDirectorySync, controlBeforeReadback, controlBeforeReturn} {
		t.Run(string(phase), func(t *testing.T) {
			f := reconciledOpenFixture(t)
			s, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, time.Now().UTC())
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			writer, ok := any(s).(intentRuntimeWriter)
			if !ok {
				t.Fatal("runtime replacement missing")
			}
			ledger := controlLedgerBytes(t, f.ledgerPath)
			candidate, _ := s.Snapshot()
			candidate.Intents = append(candidate.Intents, controlIntentFixture(1))
			s.testHook = func(at controlStorePhase, _ *os.File) error {
				if at == phase {
					return errors.New("injected")
				}
				return nil
			}
			s.mu.Lock()
			err = writer.replaceIntentRuntimeLocked(s.snapshot.Revision, candidate)
			s.mu.Unlock()
			if err == nil || !s.failed {
				t.Fatalf("uncertain write did not poison: %v", err)
			}
			if _, err := s.ownerHandle(); err == nil {
				t.Fatal("failed write minted owner")
			}
			if !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("runtime changed ledger")
			}
		})
	}
}
