package githubclient

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
)

type lookupTestOwner struct {
	mu       sync.Mutex
	ctx      context.Context
	gate     *VisibilityGate
	claimed  bool
	slug     RepositorySlug
	ids      []int64
	release  func(bool)
	returned bool
	accepted bool
	revoked  []int64
}
type lookupTestGuard struct {
	owner *lookupTestOwner
	gate  *VisibilityGate
}

func newLookupTestOwner(g *VisibilityGate) *lookupTestOwner {
	return &lookupTestOwner{gate: g, ctx: NewRequestBudget(3, 1024).Context(context.Background()), slug: RepositorySlug{"owner", "project"}}
}
func (o *lookupTestOwner) Context() context.Context { return o.ctx }
func (o *lookupTestOwner) LockObservation(g *VisibilityGate) ObservationGuard {
	o.mu.Lock()
	return &lookupTestGuard{o, g}
}
func (h *lookupTestGuard) ValidateLookup(slug RepositorySlug) error {
	if h.gate != h.owner.gate || slug != h.owner.slug {
		return ErrVisibilitySuperseded
	}
	return h.owner.ctx.Err()
}
func (h *lookupTestGuard) ClaimLookup(slug RepositorySlug) error {
	if err := h.ValidateLookup(slug); err != nil {
		return err
	}
	if h.owner.claimed {
		return ErrVisibilitySuperseded
	}
	h.owner.claimed = true
	return nil
}
func (h *lookupTestGuard) KnownIDs(RepositorySlug) ([]int64, error) {
	return append([]int64(nil), h.owner.ids...), nil
}
func (h *lookupTestGuard) AcceptLookup(_ RepositorySlug, _ Repo, release func(bool)) error {
	h.owner.release = release
	h.owner.accepted = true
	return nil
}
func (h *lookupTestGuard) ReleaseLookup() bool {
	if !h.owner.returned {
		return false
	}
	h.owner.accepted = false
	return true
}
func (h *lookupTestGuard) RevokeRepositories(ids []int64) error {
	h.owner.revoked = append(h.owner.revoked, ids...)
	return nil
}
func (h *lookupTestGuard) Unlock() func() { h.owner.mu.Unlock(); return nil }

func TestOwnedLookupRetainsSeedLeaseAndIsSingleUse(t *testing.T) {
	var calls atomic.Int32
	g, _ := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(ctx context.Context, _, _ string) (Repo, error) {
		calls.Add(1)
		if requestBudget(ctx) == nil {
			t.Error("missing acquisition budget")
		}
		r := publicVisibilityRepo()
		r.DefaultBranch = "main"
		return r, nil
	}), DefaultVisibilityLimits(), nil)
	defer g.Close()
	o := newLookupTestOwner(g)
	if _, err := g.LookupOwned(o, o.slug); err != nil {
		t.Fatal(err)
	}
	if got := g.Stats(); got.Active != 0 || got.Leases != 1 || got.Keys != 1 {
		t.Fatalf("missing finite seed pin: %+v", got)
	}
	if _, err := g.LookupOwned(o, o.slug); err == nil || calls.Load() != 1 {
		t.Fatal("lookup repeated")
	}
	o.mu.Lock()
	o.returned = true
	release := o.release
	o.mu.Unlock()
	release(true)
	release(true)
	if got := g.Stats(); got != (VisibilityStats{}) {
		t.Fatalf("seed leaked: %+v", got)
	}
}
func TestOwnedLookupRetiredPhysicalWorkKeepsSlugAndCapacity(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	g, _ := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
		calls.Add(1)
		close(entered)
		<-release
		return Repo{}, ErrNotFound
	}), DefaultVisibilityLimits(), nil)
	defer g.Close()
	o := newLookupTestOwner(g)
	ctx, cancel := context.WithCancel(o.ctx)
	o.ctx = ctx
	done := make(chan error, 1)
	go func() { _, err := g.LookupOwned(o, o.slug); done <- err }()
	<-entered
	cancel()
	if _, err := g.LookupOwned(newLookupTestOwner(g), o.slug); !errors.Is(err, ErrVisibilityBusy) {
		t.Fatalf("retired slug became reusable: %v", err)
	}
	if got := g.Stats(); got.Active != 1 || got.Leases != 1 {
		t.Fatalf("physical lookup released early: %+v", got)
	}
	close(release)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if calls.Load() != 1 || len(o.revoked) != 0 || g.Stats() != (VisibilityStats{}) {
		t.Fatal("late result revoked or leaked")
	}
}

func (h *lookupTestGuard) ValidateResult(slug RepositorySlug, r Repo) error {
	return h.ValidateLookup(slug)
}

func TestOwnedLookupRejectsCapsBudgetAndOverflowBeforeDispatch(t *testing.T) {
	for _, test := range []string{"active", "leases", "per-key", "identities", "operation-overflow", "entry-overflow", "budget", "wrong-gate"} {
		t.Run(test, func(t *testing.T) {
			var calls atomic.Int32
			g, _ := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) { calls.Add(1); return publicVisibilityRepo(), nil }), DefaultVisibilityLimits(), nil)
			o := newLookupTestOwner(g)
			g.mu.Lock()
			switch test {
			case "active":
				g.active = g.limits.MaxActive
			case "leases":
				g.waiters = g.limits.MaxWaiters
			case "per-key":
				o.ids = []int64{12}
				g.entries[12] = &visibilityEntry{epoch: 1, incarnation: 1, leases: g.limits.MaxPerKey}
				g.entrySequence = 1
			case "identities":
				g.limits.MaxActive = 1
				g.entries[99] = &visibilityEntry{epoch: 1, incarnation: 1}
				g.entrySequence = 1
				o.ids = []int64{12}
			case "operation-overflow":
				g.operationSequence = math.MaxUint64
			case "entry-overflow":
				g.entrySequence = math.MaxUint64
				o.ids = []int64{12}
			case "budget":
				o.ctx = context.Background()
			case "wrong-gate":
				o.gate = &VisibilityGate{}
			}
			before := VisibilityStats{g.active, g.waiters, len(g.entries)}
			g.mu.Unlock()
			if _, err := g.LookupOwned(o, o.slug); err == nil || calls.Load() != 0 {
				t.Fatal("invalid enrollment dispatched")
			}
			if got := g.Stats(); got != before {
				t.Fatalf("partial reservation: %+v -> %+v", before, got)
			}
			g.Close()
		})
	}
}
func TestOwnedLookupFailedAttemptCannotRetry(t *testing.T) {
	var calls atomic.Int32
	g, _ := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) { calls.Add(1); return Repo{}, ErrNotFound }), DefaultVisibilityLimits(), nil)
	defer g.Close()
	o := newLookupTestOwner(g)
	if _, err := g.LookupOwned(o, o.slug); err == nil {
		t.Fatal("404 acknowledged")
	}
	if _, err := g.LookupOwned(o, o.slug); err == nil || calls.Load() != 1 {
		t.Fatal("failed lookup retried")
	}
}
func TestOwnedLookupUnknownIsFencedByConcurrentPoll(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	g, _ := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(_ context.Context, owner, _ string) (Repo, error) {
		if owner == "poll" {
			return Repo{}, errors.New("transient")
		}
		close(entered)
		<-release
		r := publicVisibilityRepo()
		r.DefaultBranch = "main"
		return r, nil
	}), DefaultVisibilityLimits(), nil)
	defer g.Close()
	o := newLookupTestOwner(g)
	done := make(chan error, 1)
	go func() { _, err := g.LookupOwned(o, o.slug); done <- err }()
	<-entered
	if _, err := g.Acquire(context.Background(), VisibilityIdentity{99, "poll", "repo"}); err == nil {
		t.Fatal("failed poll permitted")
	}
	close(release)
	if err := <-done; !errors.Is(err, ErrVisibilitySuperseded) {
		t.Fatal(err)
	}
	if o.accepted || g.Stats() != (VisibilityStats{}) {
		t.Fatal("unknown result escaped failure fence")
	}
}
func TestOwnedLookupFinalPinReservationRollsBack(t *testing.T) {
	limits := DefaultVisibilityLimits()
	limits.MaxWaiters = 1
	limits.MaxPerKey = 1
	g, _ := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
		r := publicVisibilityRepo()
		r.DefaultBranch = "main"
		return r, nil
	}), limits, nil)
	defer g.Close()
	o := newLookupTestOwner(g)
	if _, err := g.LookupOwned(o, o.slug); !errors.Is(err, ErrVisibilityBusy) {
		t.Fatal(err)
	}
	if o.accepted || g.Stats() != (VisibilityStats{}) {
		t.Fatal("partial seed pin installed")
	}
}

func TestOwnedVisibilityGateRequiresDurableRevocationBinding(t *testing.T) {
	var calls atomic.Int32
	g, err := NewOwnedVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) { calls.Add(1); return Repo{}, nil }), DefaultVisibilityLimits(), nil)
	if err == nil || g != nil || calls.Load() != 0 {
		if g != nil {
			g.Close()
		}
		t.Fatal("owned gate accepted missing durable revocation binding")
	}
}

func (h *lookupTestGuard) ValidateSource(identity VisibilityIdentity) error {
	if h.gate != h.owner.gate || !h.owner.accepted || identity != visibilityExpected() {
		return ErrVisibilitySuperseded
	}
	return h.owner.ctx.Err()
}
