package githubclient

import (
	"context"
	"errors"
	"testing"
)

type readyTestOwner struct {
	*lookupTestOwner
	commits  int
	accepted bool
	poisoned bool
	outcome  CommitOutcome
	err      error
}
type readyTestGuard struct{ owner *readyTestOwner }

func (o *readyTestOwner) LockReadyAdmission(g *VisibilityGate) ReadyAdmissionGuard {
	o.mu.Lock()
	return &readyTestGuard{o}
}
func (h *readyTestGuard) ValidateReady() error { return h.owner.ctx.Err() }
func (h *readyTestGuard) CommitReady() (CommitOutcome, error) {
	h.owner.commits++
	return h.owner.outcome, h.owner.err
}
func (h *readyTestGuard) AcceptReady()     { h.owner.accepted = true }
func (h *readyTestGuard) PoisonUncertain() { h.owner.poisoned = true }
func (h *readyTestGuard) Unlock() func()   { h.owner.mu.Unlock(); return nil }
func TestOwnedReadyPermitCopiesConsumeOneTypedReceipt(t *testing.T) {
	g, base := sourceFixture(t)
	owner := &readyTestOwner{lookupTestOwner: base, outcome: CommitAcknowledged}
	// The seed must bind the exact complete owner, not its embedded implementation.
	g.mu.Lock()
	for seed := range g.lookupSeeds {
		seed.owner = owner
	}
	g.mu.Unlock()
	p, err := g.CheckOwned(owner, visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	copyPermit := *p
	if g.Stats().Leases != 2 {
		t.Fatal("check did not transfer exactly one pin")
	}
	if err := g.AdmitReady(owner, &copyPermit); err != nil {
		t.Fatal(err)
	}
	if err := g.AdmitReady(owner, p); err == nil {
		t.Fatal("copied permit replayed")
	}
	copyPermit.Close()
	p.Close()
	if owner.commits != 1 || !owner.accepted || g.Stats().Leases != 1 {
		t.Fatal("copy duplicated receipt or release")
	}
}
func TestOwnedReadyOutcomeMatrix(t *testing.T) {
	for _, outcome := range []CommitOutcome{CommitNotCommitted, CommitAcknowledged, CommitUncertain, 99} {
		for _, withError := range []bool{false, true} {
			t.Run(string(rune('a'+outcome))+map[bool]string{false: "nil", true: "err"}[withError], func(t *testing.T) {
				g, base := sourceFixture(t)
				o := &readyTestOwner{lookupTestOwner: base, outcome: outcome}
				if withError {
					o.err = errors.New("write")
				}
				g.mu.Lock()
				for seed := range g.lookupSeeds {
					seed.owner = o
				}
				g.mu.Unlock()
				p, err := g.CheckOwned(o, visibilityExpected())
				if err != nil {
					t.Fatal(err)
				}
				err = g.AdmitReady(o, p)
				ack := outcome == CommitAcknowledged && !withError
				uncertain := outcome != CommitNotCommitted && !ack
				if (err == nil) != ack || o.accepted != ack || o.poisoned != uncertain || g.closed != uncertain {
					t.Fatalf("outcome %v error %v accepted %v poison %v", outcome, err, o.accepted, o.poisoned)
				}
				if g.Stats().Leases != 1 {
					t.Fatal("outcome leaked pin")
				}
			})
		}
	}
}

func TestOwnedReadyCheckClassificationAndLateFailures(t *testing.T) {
	for _, name := range []string{"private", "404", "credential", "mismatch", "rename", "malformed", "transient", "late-private"} {
		t.Run(name, func(t *testing.T) {
			g, o := sourceFixture(t)
			before := g.Stats()
			ctx, cancel := context.WithCancel(o.ctx)
			defer cancel()
			o.ctx = ctx
			g.reader = visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
				r := publicVisibilityRepo()
				r.DefaultBranch = "main"
				switch name {
				case "private":
					r.Public = false
				case "404":
					return Repo{}, ErrNotFound
				case "credential":
					return Repo{}, ErrCredentialPolicy
				case "mismatch":
					r.ID++
				case "rename":
					r.Name = "renamed"
				case "malformed":
					r.Owner = "K"
				case "transient":
					return Repo{}, errors.New("transport")
				case "late-private":
					cancel()
					r.Public = false
				}
				return r, nil
			})
			if p, err := g.CheckOwned(o, visibilityExpected()); err == nil || p != nil {
				t.Fatal("bad check minted permit")
			}
			concrete := name == "private" || name == "404" || name == "credential" || name == "mismatch" || name == "rename"
			if (len(o.revoked) == 1) != concrete || g.Stats() != before {
				t.Fatalf("classification/release: revoked=%v stats=%+v", o.revoked, g.Stats())
			}
		})
	}
}
func TestOwnedReadyForeignStaleAndForgedPermitsDoNotBorrowAuthority(t *testing.T) {
	g, base := sourceFixture(t)
	o := &readyTestOwner{lookupTestOwner: base, outcome: CommitAcknowledged}
	g.mu.Lock()
	for seed := range g.lookupSeeds {
		seed.owner = o
	}
	g.mu.Unlock()
	p, err := g.CheckOwned(o, visibilityExpected())
	if err != nil {
		t.Fatal(err)
	}
	other := &readyTestOwner{lookupTestOwner: newLookupTestOwner(g), outcome: CommitAcknowledged}
	if err := g.AdmitReady(other, p); err == nil {
		t.Fatal("foreign owner consumed permit")
	}
	forged := *p.state
	(&OwnedVisibilityPermit{state: &forged}).Close()
	if err := g.AdmitReady(o, &OwnedVisibilityPermit{state: &forged}); err == nil {
		t.Fatal("copied private permit state forged ownership")
	}
	if g.Stats().Leases != 2 || o.commits != 0 {
		t.Fatal("foreign input altered legitimate permit")
	}
	g.mu.Lock()
	g.fenceOwnedPinsLocked([]ownedPin{p.state.pin})
	g.mu.Unlock()
	if err := g.AdmitReady(o, p); err == nil || o.commits != 0 {
		t.Fatal("stale permit committed")
	}
	p.Close()
	if g.Stats().Leases != 1 {
		t.Fatal("stale permit leaked")
	}
	var zero OwnedVisibilityPermit
	zero.Close()
	if err := g.AdmitReady(o, &zero); err == nil {
		t.Fatal("zero permit accepted")
	}
}
