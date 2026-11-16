package githubclient

import (
	"context"
	"crypto/rand"
	"errors"
	"math"
	"strings"
	"sync"
	"time"
	"unicode"
)

var (
	ErrVisibilityBusy       = errors.New("githubclient: visibility capacity unavailable")
	ErrVisibilityChanged    = errors.New("githubclient: public repository identity changed")
	ErrVisibilitySuperseded = errors.New("githubclient: visibility observation superseded")
)

// VisibilityIdentity is a previously verified canonical repository identity.
// A revision is intentionally absent: visibility belongs to the repository.
type VisibilityIdentity struct {
	RepoID      int64
	Owner, Name string
}

func (i VisibilityIdentity) valid() bool {
	return i.RepoID > 0 && i.Owner != "" && i.Name != "" && len(i.Owner) <= 100 && len(i.Name) <= 100 && !strings.ContainsAny(i.Owner+i.Name, "/\\?#") && strings.IndexFunc(i.Owner+i.Name, unicode.IsControl) < 0
}

type VisibilityLimits struct {
	MaxActive  int // also bounds retained repository identities, including permit holders
	MaxWaiters int // includes unclosed publication permits
	MaxPerKey  int // caller leases per numeric repository ID, across renamed slugs
	Deadline   time.Duration
}

func DefaultVisibilityLimits() VisibilityLimits {
	return VisibilityLimits{MaxActive: 64, MaxWaiters: 128, MaxPerKey: 32, Deadline: 10 * time.Second}
}
func (l VisibilityLimits) valid() bool {
	return l.MaxActive >= 1 && l.MaxActive <= 128 && l.MaxWaiters >= 1 && l.MaxWaiters <= 1024 && l.MaxPerKey >= 1 && l.MaxPerKey <= l.MaxWaiters && l.Deadline > 0 && l.Deadline <= 30*time.Second
}

func (l VisibilityLimits) Validate() error {
	if !l.valid() {
		return errors.New("githubclient: invalid visibility limits")
	}
	return nil
}

// VisibilityStats exposes bounded, low-cardinality operational counters only.
type VisibilityStats struct{ Active, Leases, Keys int }

func (g *VisibilityGate) Stats() VisibilityStats {
	g.mu.Lock()
	defer g.unlockVisibility()
	return VisibilityStats{Active: g.active, Leases: g.waiters, Keys: len(g.entries)}
}

type visibilityReader interface {
	GetRepo(context.Context, string, string) (Repo, error)
}
type visibilityEntry struct {
	incarnation     uint64
	epoch           uint64
	leases, running int
	flights         map[VisibilityIdentity]*visibilityFlight
}
type visibilityFlight struct {
	generation              [16]byte
	entryIncarnation        uint64
	entry                   *visibilityEntry
	identity                VisibilityIdentity
	ctx                     context.Context
	cancel                  context.CancelFunc
	done                    chan struct{}
	waiters                 int
	startEpoch, resultEpoch uint64
	fenced                  bool
	err                     error
}

// VisibilityGate coalesces overlapping checks only. Completed observations are
// never reusable by a new Acquire. Epoch state remains solely while a flight or
// publication lease holds it, and is shared across every slug for a numeric ID.
type VisibilityGate struct {
	onRevocation      func(int64) error
	onBatchRevocation func([]int64) (func(), error)
	pendingLookups    map[RepositorySlug]*ownedLookup
	lookupSeeds       map[*lookupSeed]struct{}
	operationSequence uint64
	sourceOperations  map[uint64]*sourceObservationState
	afterUnlock       []func()
	mu                sync.Mutex
	polls             sync.WaitGroup
	ctx               context.Context
	cancel            context.CancelFunc
	reader            visibilityReader
	limits            VisibilityLimits
	entries           map[int64]*visibilityEntry
	active, waiters   int
	closed            bool
	generation        [16]byte
	entrySequence     uint64
	failureRevision   uint64

	admissionPreparations map[uint64]*admissionPreparationState
	queuedAdmissions      map[uint64]*queuedAdmissionState
}

// NewVisibilityGate owns bounded current probes. onRevocation, when supplied,
// commits permanent source invalidation under the gate lock before any newer
// publication. It must use only bounded control I/O and must not reenter the gate.
func NewVisibilityGate(parent context.Context, reader visibilityReader, limits VisibilityLimits, onRevocation func(int64) error) (*VisibilityGate, error) {
	if parent == nil || reader == nil || !limits.valid() {
		return nil, errors.New("githubclient: invalid visibility gate configuration")
	}
	var generation [16]byte
	if _, err := rand.Read(generation[:]); err != nil || generation == [16]byte{} {
		return nil, errors.New("githubclient: visibility generation unavailable")
	}
	ctx, cancel := context.WithCancel(parent)
	return &VisibilityGate{generation: generation, ctx: ctx, cancel: cancel, reader: reader, onRevocation: onRevocation, limits: limits, entries: map[int64]*visibilityEntry{}}, nil
}
func (g *VisibilityGate) Close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.unlockVisibility()
	g.closeLocked()
}

// WaitPolls fences admission and joins actual ordinary poll return, including
// post-unlock revocation cleanup. Active statistics and caller cancellation are
// not completion evidence. Call from the service's physical shutdown runner.
func (g *VisibilityGate) WaitPolls() {
	if g == nil {
		return
	}
	g.Close()
	g.polls.Wait()
}

// Shutdown fences the whole generation. It does not need to advance per-ID
// epochs, and retains every lease/running count until its actual owner returns.
func (g *VisibilityGate) closeLocked() {
	if g.closed {
		return
	}
	g.closed = true
	g.cancel()
	for _, entry := range g.entries {
		for _, flight := range entry.flights {
			flight.cancel()
		}
	}
}
func (g *VisibilityGate) Acquire(ctx context.Context, identity VisibilityIdentity) (*VisibilityPermit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !identity.valid() {
		return nil, ErrVisibilityChanged
	}
	g.mu.Lock()
	if g.closed || g.ctx.Err() != nil {
		g.unlockVisibility()
		return nil, context.Canceled
	}
	entry := g.entries[identity.RepoID]
	var flight *visibilityFlight
	if entry != nil {
		flight = entry.flights[identity]
	}
	if g.waiters >= g.limits.MaxWaiters || entry != nil && entry.leases >= g.limits.MaxPerKey || entry == nil && len(g.entries) >= g.limits.MaxActive || flight == nil && g.active >= g.limits.MaxActive {
		g.unlockVisibility()
		return nil, ErrVisibilityBusy
	}
	if entry == nil {
		if g.entrySequence == math.MaxUint64 {
			g.closeLocked()
			g.unlockVisibility()
			return nil, ErrVisibilitySuperseded
		}
		g.entrySequence++
		entry = &visibilityEntry{incarnation: g.entrySequence, epoch: 1, flights: map[VisibilityIdentity]*visibilityFlight{}}
		g.entries[identity.RepoID] = entry
	}
	if flight == nil {
		// This is a service-owned budget, not an acquisition caller's quota.
		// The byte bound is per response; aggregate wire bytes are a separate contract.
		shared, cancel := context.WithTimeout(NewRequestBudget(4, 1<<20).Context(PollContext(g.ctx)), g.limits.Deadline)
		flight = &visibilityFlight{generation: g.generation, entryIncarnation: entry.incarnation, entry: entry, identity: identity, ctx: shared, cancel: cancel, done: make(chan struct{}), startEpoch: entry.epoch}
		entry.flights[identity] = flight
		entry.running++
		g.active++
		g.polls.Add(1)
		go g.run(flight)
	}
	flight.waiters++
	entry.leases++
	g.waiters++
	g.unlockVisibility()
	select {
	case <-ctx.Done():
		g.leave(flight, true, false)
		return nil, ctx.Err()
	case <-flight.done:
		return g.completed(ctx, flight)
	case <-flight.ctx.Done():
		// Normal completion closes done before canceling its context. Prefer the
		// completed result in that case; otherwise this is a real shared timeout.
		select {
		case <-flight.done:
			return g.completed(ctx, flight)
		default:
		}
		g.mu.Lock()
		g.fenceLocked(flight)
		g.unlockVisibility()
		g.leave(flight, true, false)
		return nil, flight.ctx.Err()
	}
}
func (g *VisibilityGate) completed(ctx context.Context, f *visibilityFlight) (*VisibilityPermit, error) {
	err := ctx.Err()
	if err == nil {
		err = g.ctx.Err()
	}
	if err == nil {
		err = f.err
	}
	if err != nil {
		g.leave(f, false, false)
		return nil, err
	}
	// Retain this caller's bounded lease through the actual publication decision.
	g.leave(f, false, true)
	return &VisibilityPermit{lease: &visibilityPermitLease{gate: g, generation: f.generation, entryIncarnation: f.entryIncarnation, entry: f.entry, identity: f.identity, epoch: f.resultEpoch, ctx: ctx}}, nil
}
func (g *VisibilityGate) run(f *visibilityFlight) {
	defer g.polls.Done()
	repo, err := g.reader.GetRepo(f.ctx, f.identity.Owner, f.identity.Name)
	if f.ctx.Err() != nil {
		err = f.ctx.Err()
	} else if errors.Is(err, ErrNotFound) {
		// GitHub conceals private repositories behind 404. For a previously
		// verified identity, conservatively revoke old source even if this 404
		// was transient; later public checks must not resurrect those receipts.
		err = errors.Join(ErrVisibilityChanged, err)
	} else if err == nil && (repo.ID <= 0 || !validOwnedSlug(RepositorySlug{Owner: repo.Owner, Name: repo.Name})) {
		// Malformed metadata fences older permits but cannot establish a
		// permanent visibility/identity change for the verified repository.
		err = errors.New("githubclient: invalid repository visibility metadata")
	} else if err == nil && (!repo.Public || repo.ID != f.identity.RepoID || repo.Owner != f.identity.Owner || repo.Name != f.identity.Name) {
		err = ErrVisibilityChanged
	}
	g.mu.Lock()
	// Shutdown/deadline may win while result classification waits for the
	// gate. Revalidate before a concrete result can revoke another owner.
	eligible := !g.closed && g.ctx.Err() == nil
	if ctxErr := f.ctx.Err(); ctxErr != nil {
		err, eligible = ctxErr, false
	} else if !eligible {
		err = context.Canceled
	}
	current := g.currentFlightLocked(f)
	if current {
		if err != nil {
			g.fenceLocked(f)
			// Permanent failures reach the source owner's bounded control transaction
			// before another permit can publish. Retired flights never call this hook.
			if eligible && (errors.Is(err, ErrVisibilityChanged) || errors.Is(err, ErrCredentialPolicy)) {
				var invalidateErr error
				if g.onBatchRevocation != nil {
					var cleanup func()
					cleanup, invalidateErr = g.onBatchRevocation([]int64{f.identity.RepoID})
					if cleanup != nil {
						g.afterUnlock = append(g.afterUnlock, cleanup)
					}
					if invalidateErr != nil {
						g.closeLocked()
					}
				} else if g.onRevocation != nil {
					invalidateErr = g.onRevocation(f.identity.RepoID)
				}
				err = errors.Join(err, invalidateErr)
			}
		} else if f.entry.epoch != f.startEpoch {
			err = ErrVisibilitySuperseded
		}
		f.resultEpoch = f.entry.epoch
		delete(f.entry.flights, f.identity)
	} else if err == nil {
		err = ErrVisibilitySuperseded
	}
	f.err = err
	f.entry.running--
	g.active--
	g.cleanupLocked(f.identity.RepoID, f.entry)
	g.unlockVisibility()
	close(f.done)
	f.cancel()
}
func (g *VisibilityGate) currentFlightLocked(f *visibilityFlight) bool {
	return f.generation == g.generation && g.entries[f.identity.RepoID] == f.entry && f.entry.incarnation == f.entryIncarnation && f.entry.flights[f.identity] == f
}
func (g *VisibilityGate) fenceLocked(f *visibilityFlight) {
	if g.closed || g.ctx.Err() != nil || f.fenced || !g.currentFlightLocked(f) {
		return
	}
	// Check the complete update before changing either number. Exhaustion
	// closes this generation; no wrap or partial fence can renew permission.
	if f.entry.epoch == math.MaxUint64 || g.failureRevision == math.MaxUint64 {
		g.closeLocked()
		return
	}
	f.entry.epoch++
	g.failureRevision++
	f.fenced = true
}
func (g *VisibilityGate) leave(f *visibilityFlight, abandoned, keepPermit bool) {
	g.mu.Lock()
	defer g.unlockVisibility()
	f.waiters--
	if !keepPermit {
		f.entry.leases--
		g.waiters--
	}
	if abandoned && f.waiters == 0 && g.currentFlightLocked(f) {
		delete(f.entry.flights, f.identity)
		f.cancel()
	}
	g.cleanupLocked(f.identity.RepoID, f.entry)
}
func (g *VisibilityGate) cleanupLocked(id int64, entry *visibilityEntry) {
	if entry.leases == 0 && entry.running == 0 && g.entries[id] == entry {
		delete(g.entries, id)
	}
}

// VisibilityPermit holds one bounded publication lease. Always defer Close.
// Publish is single-use and fences observations invalidated by any newer failed
// check for this numeric repository, including another receipt or former slug.
type VisibilityPermit struct {
	lease *visibilityPermitLease
}

// Public value copies share the complete lease, including its single-use and
// release state. All lease fields are immutable or protected by gate.mu.
type visibilityPermitLease struct {
	generation       [16]byte
	entryIncarnation uint64
	gate             *VisibilityGate
	entry            *visibilityEntry
	identity         VisibilityIdentity
	epoch            uint64
	ctx              context.Context
	used, closed     bool
}

// Publish runs a short, bounded local publication callback under the gate lock.
// The callback must not call this gate or perform network/artifact I/O. Callers
// that also need a service lock must consistently acquire gate before service.
func (p *VisibilityPermit) Publish(publish func() error) error {
	if p == nil || p.lease == nil {
		return ErrVisibilitySuperseded
	}
	lease := p.lease
	g := lease.gate
	g.mu.Lock()
	defer g.unlockVisibility()
	if lease.closed || lease.used {
		return ErrVisibilitySuperseded
	}
	lease.used = true
	if err := lease.ctx.Err(); err != nil {
		return err
	}
	if err := g.ctx.Err(); err != nil {
		return err
	}
	if g.closed || lease.generation != g.generation || g.entries[lease.identity.RepoID] != lease.entry || lease.entry.incarnation != lease.entryIncarnation || lease.entry.epoch != lease.epoch {
		return ErrVisibilitySuperseded
	}
	if publish == nil {
		return ErrVisibilitySuperseded
	}
	return publish()
}
func (p *VisibilityPermit) Close() {
	if p == nil || p.lease == nil {
		return
	}
	lease := p.lease
	g := lease.gate
	g.mu.Lock()
	defer g.unlockVisibility()
	if lease.closed {
		return
	}
	lease.closed = true
	lease.entry.leases--
	g.waiters--
	g.cleanupLocked(lease.identity.RepoID, lease.entry)
}

// NewOwnedVisibilityGate shares the legacy poll implementation while returning
// control cleanup explicitly for execution after the gate is released.
func NewOwnedVisibilityGate(parent context.Context, reader visibilityReader, limits VisibilityLimits, revoke func([]int64) (func(), error)) (*VisibilityGate, error) {
	if revoke == nil {
		return nil, errors.New("githubclient: owned visibility requires durable revocation")
	}
	g, err := NewVisibilityGate(parent, reader, limits, nil)
	if err != nil {
		return nil, err
	}
	g.onBatchRevocation = revoke
	return g, nil
}
