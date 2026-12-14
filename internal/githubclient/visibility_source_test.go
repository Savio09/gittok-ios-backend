package githubclient

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
)

func sourceFixture(t *testing.T) (*VisibilityGate, *lookupTestOwner) {
	t.Helper()
	g, err := NewOwnedVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
		r := publicVisibilityRepo()
		r.DefaultBranch = "main"
		return r, nil
	}), DefaultVisibilityLimits(), func([]int64) (func(), error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	o := newLookupTestOwner(g)
	if _, err := g.LookupOwned(o, o.slug); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		o.mu.Lock()
		o.returned = true
		release := o.release
		o.mu.Unlock()
		release(true)
		g.Close()
	})
	return g, o
}
func TestOwnedSourceCopiesShareRetirementAndActualReturn(t *testing.T) {
	g, o := sourceFixture(t)
	source, err := g.BeginSourceRequest(o, visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	copy := *source
	copy.Close()
	if got := g.Stats(); got != (VisibilityStats{Active: 1, Leases: 3, Keys: 1}) {
		t.Fatalf("Close released physical source: %+v", got)
	}
	if err := source.Finish(ErrCredentialPolicy); !errors.Is(err, ErrVisibilitySuperseded) {
		t.Fatal(err)
	}
	if got := g.Stats(); got != (VisibilityStats{Leases: 1, Keys: 1}) || len(o.revoked) != 0 {
		t.Fatalf("retired source revoked/leaked: %+v", got)
	}
	if err := copy.Finish(nil); !errors.Is(err, ErrVisibilitySuperseded) {
		t.Fatal("copy completed twice")
	}
	copy.Close()
	source.Close()
	if g.Stats().Leases != 1 {
		t.Fatal("copies released seed lease")
	}
}

func TestOwnedSourceNilZeroAndForgedCopiesRefuseWithoutRelease(t *testing.T) {
	var nilSource *SourceObservation
	nilSource.Close()
	if !errors.Is(nilSource.Finish(nil), ErrVisibilitySuperseded) {
		t.Fatal("nil source accepted")
	}
	zero := SourceObservation{}
	zero.Close()
	if !errors.Is(zero.Finish(nil), ErrVisibilitySuperseded) {
		t.Fatal("zero source accepted")
	}
	g, o := sourceFixture(t)
	source, err := g.BeginSourceRequest(o, visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	forgedState := *source.state
	forged := SourceObservation{state: &forgedState}
	forged.Close()
	if !errors.Is(forged.Finish(ErrCredentialPolicy), ErrVisibilitySuperseded) || g.Stats().Leases != 3 {
		t.Fatal("forged private state affected registered source")
	}
	if err := source.Finish(nil); err != nil {
		t.Fatal(err)
	}
	if len(o.revoked) != 0 || g.Stats().Leases != 1 {
		t.Fatal("forged copy revoked or leaked")
	}
}
func TestOwnedSourceConcurrentCopiesFinishOnce(t *testing.T) {
	g, o := sourceFixture(t)
	source, err := g.BeginSourceRequest(o, visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	var completed atomic.Int32
	for range 20 {
		copy := *source
		group.Add(1)
		go func() {
			defer group.Done()
			if errors.Is(copy.Finish(ErrCredentialPolicy), ErrCredentialPolicy) {
				completed.Add(1)
			}
		}()
	}
	group.Wait()
	if completed.Load() != 1 || len(o.revoked) != 1 || g.Stats().Leases != 1 {
		t.Fatal("copies repeated completion/revocation/release")
	}
}
func TestOwnedSourceNonCredentialErrorsOnlyFence(t *testing.T) {
	for _, failure := range []error{ErrNotFound, ErrCallBudget, errors.New("transport"), errors.New("malformed commit")} {
		t.Run(failure.Error(), func(t *testing.T) {
			g, o := sourceFixture(t)
			source, err := g.BeginSourceRequest(o, visibilityExpected())
			if err != nil {
				t.Fatal(err)
			}
			if err := source.Finish(failure); !errors.Is(err, failure) {
				t.Fatal(err)
			}
			if len(o.revoked) != 0 {
				t.Fatal("noncredential source error revoked repository")
			}
			g.mu.Lock()
			epoch, revision := source.state.pin.entry.epoch, g.failureRevision
			g.mu.Unlock()
			if epoch != 2 || revision != 1 {
				t.Fatal("source failure did not fence old observation")
			}
			if _, err := g.BeginSourceRequest(o, visibilityExpected()); !errors.Is(err, ErrVisibilitySuperseded) {
				t.Fatal("stale metadata seed renewed source permission")
			}
		})
	}
}
func TestOwnedSourceCancellationCloseAndStaleCredentialsCannotRevoke(t *testing.T) {
	for _, mode := range []string{"cancel", "close", "gate-close", "epoch"} {
		t.Run(mode, func(t *testing.T) {
			g, o := sourceFixture(t)
			ctx, cancel := context.WithCancel(o.ctx)
			defer cancel()
			o.ctx = ctx
			source, err := g.BeginSourceRequest(o, visibilityExpected())
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "cancel":
				cancel()
			case "close":
				source.Close()
			case "gate-close":
				g.Close()
			case "epoch":
				g.mu.Lock()
				source.state.pin.entry.epoch++
				g.mu.Unlock()
			}
			if g.Stats().Active != 1 || g.Stats().Leases != 3 {
				t.Fatal("retirement released actual occupancy")
			}
			if err := source.Finish(ErrCredentialPolicy); err == nil || errors.Is(err, ErrCredentialPolicy) {
				t.Fatal("late credential result retained authority")
			}
			if len(o.revoked) != 0 || g.Stats().Leases != 1 {
				t.Fatal("late result revoked or released seed")
			}
		})
	}
}

type nonComparableObservationOwner struct {
	*lookupTestOwner
	uncomparable []int
}

func TestOwnedSourceRejectsUnrelatedCopiedAndNonComparableOwners(t *testing.T) {
	g, o := sourceFixture(t)
	if _, err := g.BeginSourceRequest(nonComparableObservationOwner{o, []int{1}}, visibilityExpected()); err == nil {
		t.Fatal("noncomparable owner accepted")
	}
	copied := newLookupTestOwner(g)
	copied.accepted = true
	if _, err := g.BeginSourceRequest(copied, visibilityExpected()); err == nil {
		t.Fatal("copied owner borrowed seed")
	}
	for _, identity := range []VisibilityIdentity{{99, "owner", "project"}, {12, "owner", "alias"}} {
		if _, err := g.BeginSourceRequest(o, identity); err == nil {
			t.Fatal("unrelated identity accepted")
		}
	}
	if g.Stats() != (VisibilityStats{Leases: 1, Keys: 1}) {
		t.Fatal("invalid owner consumed capacity")
	}
}
func TestOwnedSourceSharesPollAndSeedLeaseCaps(t *testing.T) {
	g, o := sourceFixture(t)
	permit, err := g.Acquire(context.Background(), visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Close()
	g.mu.Lock()
	g.limits.MaxWaiters = 3
	g.mu.Unlock()
	if _, err := g.BeginSourceRequest(o, visibilityExpected()); !errors.Is(err, ErrVisibilityBusy) {
		t.Fatal("source ignored poll plus seed leases")
	}
	if g.Stats() != (VisibilityStats{Leases: 2, Keys: 1}) {
		t.Fatal("partial reservation at cap")
	}
	permit.Close()
	source, err := g.BeginSourceRequest(o, visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	if g.Stats() != (VisibilityStats{Active: 1, Leases: 3, Keys: 1}) {
		t.Fatal("source did not reserve operation plus pin")
	}
	if err := source.Finish(nil); err != nil {
		t.Fatal(err)
	}
}
func TestOwnedSourceActiveAndPerIDCapsRollback(t *testing.T) {
	for _, cap := range []string{"active", "per-id"} {
		t.Run(cap, func(t *testing.T) {
			g, o := sourceFixture(t)
			g.mu.Lock()
			if cap == "active" {
				g.limits.MaxActive = 1
			} else {
				g.limits.MaxPerKey = 2
			}
			g.mu.Unlock()
			first, err := g.BeginSourceRequest(o, visibilityExpected())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := g.BeginSourceRequest(o, visibilityExpected()); !errors.Is(err, ErrVisibilityBusy) {
				t.Fatal("source cap ignored")
			}
			if g.Stats() != (VisibilityStats{Active: 1, Leases: 3, Keys: 1}) {
				t.Fatal("failed enrollment partially mutated capacity")
			}
			if err := first.Finish(nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestOwnedSourceOverflowNeverWrapsOrPartiallyFences(t *testing.T) {
	for _, counter := range []string{"operation", "epoch", "revision"} {
		t.Run(counter, func(t *testing.T) {
			g, o := sourceFixture(t)
			if counter == "operation" {
				g.mu.Lock()
				g.operationSequence = math.MaxUint64
				g.mu.Unlock()
				if _, err := g.BeginSourceRequest(o, visibilityExpected()); !errors.Is(err, ErrVisibilitySuperseded) {
					t.Fatal(err)
				}
				if g.Stats() != (VisibilityStats{Leases: 1, Keys: 1}) {
					t.Fatal("overflow reserved source")
				}
				return
			}
			source, err := g.BeginSourceRequest(o, visibilityExpected())
			if err != nil {
				t.Fatal(err)
			}
			g.mu.Lock()
			if counter == "epoch" {
				source.state.pin.entry.epoch = math.MaxUint64
				source.state.pin.epoch = math.MaxUint64
				source.state.seed.pin.epoch = math.MaxUint64
			} else {
				g.failureRevision = math.MaxUint64
			}
			epoch, revision := source.state.pin.entry.epoch, g.failureRevision
			g.mu.Unlock()
			if !errors.Is(source.Finish(ErrCredentialPolicy), ErrCredentialPolicy) {
				t.Fatal("current concrete result lost revocation")
			}
			g.mu.Lock()
			unchanged := g.closed && source.state.pin.entry.epoch == epoch && g.failureRevision == revision
			g.mu.Unlock()
			if !unchanged || len(o.revoked) != 1 || g.Stats().Leases != 1 {
				t.Fatal("overflow wrapped or skipped current concrete revocation")
			}
		})
	}
}

func TestOwnedSourceCopiedCloseAndFinishRaceKeepsOneRelease(t *testing.T) {
	g, o := sourceFixture(t)
	source, err := g.BeginSourceRequest(o, visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for range 20 {
		copy := *source
		group.Add(2)
		go func() { defer group.Done(); copy.Close() }()
		go func() { defer group.Done(); _ = copy.Finish(ErrCredentialPolicy) }()
	}
	group.Wait()
	if len(o.revoked) > 1 || g.Stats() != (VisibilityStats{Leases: 1, Keys: 1}) {
		t.Fatal("copy race duplicated revocation/release")
	}
}
