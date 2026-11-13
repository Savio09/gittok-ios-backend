package githubclient

import (
	"context"
	"errors"
	"math"
	"strconv"
	"sync"
	"testing"
)

type admissionTestOwner struct {
	afterCommit func()
	executionID string
	*lookupTestOwner
	existing   *QueuedAdmission
	queue      *QueuedAdmission
	queueOwner *queueTestOwner
	outcome    CommitOutcome
	commitErr  error
	usable     bool
	poisoned   bool
	commits    int
}
type admissionTestGuard struct{ o *admissionTestOwner }

func (o *admissionTestOwner) LockAdmission(*VisibilityGate) AdmissionGuard {
	o.mu.Lock()
	return &admissionTestGuard{o}
}
func (h *admissionTestGuard) ValidateAdmission() error                 { return h.o.ctx.Err() }
func (h *admissionTestGuard) ExistingQueue() (*QueuedAdmission, error) { return h.o.existing, nil }
func (h *admissionTestGuard) PlanQueued() (QueueBinding, error) {
	id := h.o.executionID
	if id == "" {
		id = "execution-1"
	}
	return QueueBinding{Owner: h.o.queueOwner, ExecutionID: id, Generation: 1}, nil
}
func (h *admissionTestGuard) CommitAdmission(*QueuedAdmission) (CommitOutcome, error) {
	h.o.commits++
	if h.o.afterCommit != nil {
		h.o.afterCommit()
	}
	return h.o.outcome, h.o.commitErr
}
func (h *admissionTestGuard) AcceptQueue(q *QueuedAdmission) bool { h.o.queue = q; return h.o.usable }
func (h *admissionTestGuard) PoisonUncertain()                    { h.o.poisoned = true }
func (h *admissionTestGuard) Unlock() func()                      { h.o.mu.Unlock(); return nil }

type queueTestOwner struct {
	mu            sync.Mutex
	status        QueueStatus
	outcome       CommitOutcome
	err           error
	cleanup       func()
	writes, locks int
	identity      QueueIdentity
}
type queueTestGuard struct{ o *queueTestOwner }

func (o *queueTestOwner) LockQueue(*VisibilityGate) QueueGuard {
	o.mu.Lock()
	o.locks++
	return &queueTestGuard{o}
}
func (h *queueTestGuard) ValidateQueue(i QueueIdentity) (QueueStatus, error) {
	if h.o.identity != (QueueIdentity{}) && h.o.identity != i {
		return 0, ErrVisibilitySuperseded
	}
	h.o.identity = i
	return h.o.status, nil
}
func (h *queueTestGuard) TerminateQueue(QueueEnd) (CommitOutcome, error) {
	h.o.writes++
	return h.o.outcome, h.o.err
}
func (h *queueTestGuard) PoisonUncertain() { h.o.status = QueuePoisoned }
func (h *queueTestGuard) Unlock() func() error {
	f := h.o.cleanup
	h.o.cleanup = nil
	h.o.mu.Unlock()
	return func() error {
		if f != nil {
			f()
		}
		return nil
	}
}
func admissionFixture(t *testing.T) (*VisibilityGate, *admissionTestOwner) {
	t.Helper()
	g, err := NewVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
		r := publicVisibilityRepo()
		r.DefaultBranch = "main"
		return r, nil
	}), DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	o := &admissionTestOwner{lookupTestOwner: newLookupTestOwner(g), outcome: CommitAcknowledged, usable: true, queueOwner: &queueTestOwner{status: QueueNeedsTerminalCommit, outcome: CommitAcknowledged}}
	if _, err := g.LookupOwned(o, o.slug); err != nil {
		t.Fatal(err)
	}
	return g, o
}
func admitTestQueue(t *testing.T, g *VisibilityGate, o *admissionTestOwner) *QueuedAdmission {
	t.Helper()
	r, err := g.AdmitOwned(o, nil)
	if err != nil || r.Kind != AdmissionNeedsPreparation {
		t.Fatalf("prepare: %+v %v", r, err)
	}
	r, err = g.AdmitOwned(o, r.Preparation)
	if err != nil || r.Kind != AdmissionQueued {
		t.Fatalf("admit: %+v %v", r, err)
	}
	return o.queue
}
func TestAdmissionPreparationCopiesConsumeOnce(t *testing.T) {
	g, o := admissionFixture(t)
	r, err := g.AdmitOwned(o, nil)
	if err != nil {
		t.Fatal(err)
	}
	copy := *r.Preparation
	if got := g.Stats(); got.Leases != 2 || got.Active != 0 {
		t.Fatalf("preparation charge: %+v", got)
	}
	if _, err := g.AdmitOwned(o, &AdmissionPreparation{}); err == nil {
		t.Fatal("foreign token accepted")
	}
	if _, err := g.AdmitOwned(o, &copy); err != nil {
		t.Fatal(err)
	}
	r.Preparation.Close()
	copy.Close()
	if _, err := g.AdmitOwned(o, &copy); err == nil {
		t.Fatal("consumed token reused")
	}
	if _, err := g.AdmitOwned(o, nil); err == nil {
		t.Fatal("seed reused")
	}
	if got := g.Stats(); got.Leases != 2 {
		t.Fatalf("queue pin lost: %+v", got)
	}
	if status, done, err := o.queue.Terminate(QueueStopped); err != nil || status != TerminationComplete {
		t.Fatalf("termination: %v %v %v", status, done, err)
	}
	if got := g.Stats(); got.Leases != 1 {
		t.Fatalf("queue pin leaked: %+v", got)
	}
}
func TestAdmissionOutcomeMatrix(t *testing.T) {
	for _, outcome := range []CommitOutcome{CommitNotCommitted, CommitAcknowledged, CommitUncertain, 99} {
		for _, withError := range []bool{false, true} {
			t.Run(string(rune('a'+outcome))+map[bool]string{false: "nil", true: "err"}[withError], func(t *testing.T) {
				g, o := admissionFixture(t)
				r, err := g.AdmitOwned(o, nil)
				if err != nil {
					t.Fatal(err)
				}
				o.outcome = outcome
				if withError {
					o.commitErr = errors.New("write")
				}
				_, err = g.AdmitOwned(o, r.Preparation)
				ack := outcome == CommitAcknowledged && !withError
				uncertain := outcome != CommitNotCommitted && !ack
				if (err == nil) != ack || o.poisoned != uncertain || g.closed != uncertain {
					t.Fatalf("outcome %v error %v poison %v closed %v", outcome, err, o.poisoned, g.closed)
				}
				r.Preparation.Close() // caller confirms no speculative resources remain
				if !ack && g.Stats().Leases != 1 {
					t.Fatal("failed preparation leaked")
				}
				if _, err := g.AdmitOwned(o, nil); err == nil {
					t.Fatal("failed attempt reused")
				}
			})
		}
	}
}
func TestQueueCompletionCopiesAndNestedPoison(t *testing.T) {
	g, o := admissionFixture(t)
	q := admitTestQueue(t, g, o)
	copy := *q
	o.queueOwner.outcome = CommitUncertain
	entered, release := make(chan *QueueCompletion, 1), make(chan struct{})
	o.queueOwner.cleanup = func() {
		status, done, err := copy.Terminate(QueueStopped)
		if status != TerminationPending || err != nil {
			t.Errorf("nested: %v %v", status, err)
		}
		entered <- done
		<-release
	}
	finished := make(chan *QueueCompletion, 1)
	go func() {
		status, done, err := q.Terminate(QueueExpired)
		if status != TerminationComplete || err == nil {
			t.Errorf("outer: %v %v", status, err)
		}
		finished <- done
	}()
	nested := <-entered
	select {
	case <-nested.Done():
		t.Fatal("done closed before physical cleanup")
	default:
	}
	if g.Stats().Leases != 2 {
		t.Fatal("cleanup dropped registration early")
	}
	close(release)
	done := <-finished
	if done != nested {
		t.Fatal("copies lost shared completion")
	}
	<-done.Done()
	status, err := done.Result()
	if status != TerminationComplete || err == nil {
		t.Fatal("completion result missing uncertainty")
	}
	locks := o.queueOwner.locks
	status, again, _ := copy.Terminate(QueueStopped)
	if status != TerminationComplete || again != done || o.queueOwner.locks != locks {
		t.Fatal("completed copy called owner")
	}
	if g.Stats().Leases != 1 {
		t.Fatal("cleanup pin leaked")
	}
}
func TestQueueNotCommittedRetriesWithFencedPinAndClosedGate(t *testing.T) {
	for _, overflow := range []bool{false, true} {
		t.Run(map[bool]string{false: "closed", true: "overflow"}[overflow], func(t *testing.T) {
			g, o := admissionFixture(t)
			q := admitTestQueue(t, g, o)
			o.queueOwner.outcome = CommitNotCommitted
			if overflow {
				g.failureRevision = math.MaxUint64
			}
			status, done, err := q.Terminate(QueueStopped)
			if status != TerminationNotCommitted || err == nil {
				t.Fatalf("first termination %v %v", status, err)
			}
			select {
			case <-done.Done():
				t.Fatal("not committed completed")
			default:
			}
			if g.Stats().Leases != 2 {
				t.Fatal("retained charge lost")
			}
			g.Close()
			o.queueOwner.status = QueuePoisoned
			status, again, err := q.Terminate(QueueStopped)
			if status != TerminationComplete || err != nil || again != done || o.queueOwner.writes != 1 {
				t.Fatalf("poisoned cleanup: %v %v", status, err)
			}
			if g.Stats().Leases != 1 {
				t.Fatal("fenced pin leaked")
			}
		})
	}
}

func TestAdmissionAttachesBeforeCapacityWithRetainedFencedQueuePin(t *testing.T) {
	g, creator := admissionFixture(t)
	q := admitTestQueue(t, g, creator)
	g.mu.Lock()
	g.fenceOwnedPinsLocked([]ownedPin{q.state.pin})
	g.unlockVisibility()
	o := &admissionTestOwner{lookupTestOwner: newLookupTestOwner(g), existing: q, outcome: CommitAcknowledged, usable: true}
	if _, err := g.LookupOwned(o, o.slug); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	g.limits.MaxWaiters = g.waiters
	g.limits.MaxPerKey = g.waiters
	g.unlockVisibility()
	before := g.Stats()
	result, err := g.AdmitOwned(o, nil)
	if err != nil || result.Kind != AdmissionAttached {
		t.Fatalf("fresh attachment to retained queue: %+v %v", result, err)
	}
	if g.Stats() != before || o.commits != 1 || o.queue != q {
		t.Fatal("attachment created another lease or missed winner")
	}
}
func TestQueueCompletedHandleCannotBeForgedByCopyingPrivateState(t *testing.T) {
	g, o := admissionFixture(t)
	q := admitTestQueue(t, g, o)
	if status, _, err := q.Terminate(QueueStopped); status != TerminationComplete || err != nil {
		t.Fatal(status, err)
	}
	forged := *q.state
	status, _, err := (&QueuedAdmission{state: &forged}).Terminate(QueueStopped)
	if status != TerminationRefused || err == nil {
		t.Fatal("unregistered cloned state accepted")
	}
}
func TestAdmissionRacingPreparationAttachesWithoutSecondQueue(t *testing.T) {
	g, creator := admissionFixture(t)
	loser := &admissionTestOwner{lookupTestOwner: newLookupTestOwner(g), outcome: CommitAcknowledged, usable: true}
	if _, err := g.LookupOwned(loser, loser.slug); err != nil {
		t.Fatal(err)
	}
	prepared, err := g.AdmitOwned(loser, nil)
	if err != nil {
		t.Fatal(err)
	}
	winner := admitTestQueue(t, g, creator)
	loser.existing = winner
	result, err := g.AdmitOwned(loser, prepared.Preparation)
	if err != nil || result.Kind != AdmissionAttached {
		t.Fatal(result, err)
	}
	if g.Stats().Leases != 4 || len(g.admissionPreparations) != 1 {
		t.Fatal("attachment discarded speculative resource ownership")
	}
	if _, err := g.AdmitOwned(loser, prepared.Preparation); err == nil {
		t.Fatal("consumed preparation replayed")
	}
	prepared.Preparation.Close()
	if g.Stats().Leases != 3 || len(g.queuedAdmissions) != 1 || len(g.admissionPreparations) != 0 {
		t.Fatal("losing preparation leaked or minted another queue")
	}
}
func TestAdmissionRejectsUnfinishedSourceAndConsumesAttempt(t *testing.T) {
	g, o := admissionFixture(t)
	source, err := g.BeginSourceRequest(o, VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "project"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.AdmitOwned(o, nil); !errors.Is(err, ErrVisibilityBusy) {
		t.Fatal("unfinished source admitted", err)
	}
	if err := source.Finish(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := g.AdmitOwned(o, nil); err == nil {
		t.Fatal("failed admission retried")
	}
}
func TestQueueRefusedIdentityDoesNotFenceOrRelease(t *testing.T) {
	g, o := admissionFixture(t)
	q := admitTestQueue(t, g, o)
	before := g.failureRevision
	o.queueOwner.identity = QueueIdentity{ExecutionID: "foreign"}
	status, done, err := q.Terminate(QueueStopped)
	if status != TerminationRefused || err == nil || g.failureRevision != before || g.Stats().Leases != 2 {
		t.Fatal("identity refusal modified authority", status, err)
	}
	select {
	case <-done.Done():
		t.Fatal("identity refusal completed")
	default:
	}
	o.queueOwner.identity = QueueIdentity{}
	if status, _, err := q.Terminate(QueueStopped); status != TerminationComplete || err != nil {
		t.Fatal("legitimate handle lost", status, err)
	}
}

func TestQueueTerminationOutcomeMatrix(t *testing.T) {
	for _, outcome := range []CommitOutcome{CommitNotCommitted, CommitAcknowledged, CommitUncertain, 99} {
		for _, withError := range []bool{false, true} {
			t.Run(strconv.Itoa(int(outcome))+strconv.FormatBool(withError), func(t *testing.T) {
				g, o := admissionFixture(t)
				q := admitTestQueue(t, g, o)
				o.queueOwner.outcome = outcome
				if withError {
					o.queueOwner.err = errors.New("write")
				}
				status, done, err := q.Terminate(QueueStopped)
				ack := outcome == CommitAcknowledged && !withError
				uncertain := outcome != CommitNotCommitted && !ack
				if (err == nil) != ack || g.closed != uncertain || (o.queueOwner.status == QueuePoisoned) != uncertain {
					t.Fatalf("matrix status %v err %v poison %v", status, err, o.queueOwner.status)
				}
				if outcome == CommitNotCommitted {
					if status != TerminationNotCommitted || g.Stats().Leases != 2 {
						t.Fatal("uncommitted cleanup discarded authority")
					}
					select {
					case <-done.Done():
						t.Fatal("uncommitted completed")
					default:
					}
				} else {
					if status != TerminationComplete || g.Stats().Leases != 1 {
						t.Fatal("terminal cleanup retained authority")
					}
					select {
					case <-done.Done():
					default:
						t.Fatal("missing completion")
					}
				}
			})
		}
	}
}
func TestAdmissionBoundIncludesRetiringQueuesAndAllowsAttachmentAt64(t *testing.T) {
	g, first := admissionFixture(t)
	g.limits.MaxPerKey = 128
	g.limits.MaxWaiters = 256
	var winner *QueuedAdmission
	for n := 0; n < 64; n++ {
		o := first
		if n != 0 {
			o = &admissionTestOwner{lookupTestOwner: newLookupTestOwner(g), outcome: CommitAcknowledged, usable: true, queueOwner: &queueTestOwner{status: QueueNeedsTerminalCommit, outcome: CommitAcknowledged}}
			if _, err := g.LookupOwned(o, o.slug); err != nil {
				t.Fatal(err)
			}
		}
		o.executionID = "execution-" + strconv.Itoa(n)
		q := admitTestQueue(t, g, o)
		if n == 0 {
			winner = q
		}
		o.mu.Lock()
		o.returned = true
		release := o.release
		o.mu.Unlock()
		release(true)
	}
	if g.Stats().Leases != 64 || len(g.queuedAdmissions) != 64 {
		t.Fatal("bounded table not saturated")
	}
	for _, attach := range []bool{false, true} {
		o := &admissionTestOwner{lookupTestOwner: newLookupTestOwner(g), outcome: CommitAcknowledged, usable: true}
		if attach {
			o.existing = winner
		}
		if _, err := g.LookupOwned(o, o.slug); err != nil {
			t.Fatal(err)
		}
		result, err := g.AdmitOwned(o, nil)
		if attach {
			if err != nil || result.Kind != AdmissionAttached {
				t.Fatal("saturated attachment failed", result, err)
			}
		} else if !errors.Is(err, ErrVisibilityBusy) {
			t.Fatal("65th registration allowed", err)
		}
		o.mu.Lock()
		o.returned = true
		release := o.release
		o.mu.Unlock()
		release(true)
	}
	if g.Stats().Leases != 64 {
		t.Fatal("attachment allocated a pin")
	}
}
func TestAdmissionOverflowAndAbandonment(t *testing.T) {
	for _, mode := range []string{"operation-overflow", "close", "abandon"} {
		t.Run(mode, func(t *testing.T) {
			g, o := admissionFixture(t)
			if mode == "operation-overflow" {
				g.operationSequence = math.MaxUint64
				if _, err := g.AdmitOwned(o, nil); err == nil || !g.closed || g.Stats().Leases != 1 {
					t.Fatal("unchecked operation overflow")
				}
				return
			}
			result, err := g.AdmitOwned(o, nil)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "close" {
				g.Close()
				if g.Stats().Leases != 2 {
					t.Fatal("gate close released preparation")
				}
				if _, err := g.AdmitOwned(o, result.Preparation); err == nil {
					t.Fatal("closed gate resumed preparation")
				}
			} else {
				result.Preparation.Close()
			}
			result.Preparation.Close()
			if g.Stats().Leases != 1 {
				t.Fatal("abandoned preparation leaked")
			}
			if _, err := g.AdmitOwned(o, nil); err == nil {
				t.Fatal("abandoned attempt reused")
			}
		})
	}
}

type noncomparableAdmissionOwner struct {
	*admissionTestOwner
	values []int
}

func TestAdmissionInvalidOwnersAndForeignPreparationDoNotConsume(t *testing.T) {
	g, o := admissionFixture(t)
	var nilOwner *admissionTestOwner
	for _, bad := range []AdmissionOwner{nil, nilOwner, noncomparableAdmissionOwner{admissionTestOwner: o}, &admissionTestOwner{lookupTestOwner: newLookupTestOwner(g)}} {
		if _, err := g.AdmitOwned(bad, nil); err == nil {
			t.Fatal("invalid owner accepted")
		}
	}
	result, err := g.AdmitOwned(o, nil)
	if err != nil {
		t.Fatal(err)
	}
	other := &admissionTestOwner{lookupTestOwner: newLookupTestOwner(g), outcome: CommitAcknowledged, usable: true, queueOwner: &queueTestOwner{status: QueueNeedsTerminalCommit, outcome: CommitAcknowledged}}
	if _, err := g.LookupOwned(other, other.slug); err != nil {
		t.Fatal(err)
	}
	if _, err := g.AdmitOwned(other, result.Preparation); err == nil {
		t.Fatal("foreign preparation accepted")
	}
	if _, err := g.AdmitOwned(o, result.Preparation); err != nil {
		t.Fatal("foreign attempt consumed legitimate preparation", err)
	}
	if _, err := g.AdmitOwned(other, nil); err != nil {
		t.Fatal("foreign attempt consumed other seed", err)
	}
}
func TestAdmissionAcknowledgementWinsLateCancellationAndReportsRetiring(t *testing.T) {
	for _, usable := range []bool{true, false} {
		t.Run(strconv.FormatBool(usable), func(t *testing.T) {
			g, o := admissionFixture(t)
			ctx, cancel := context.WithCancel(o.ctx)
			defer cancel()
			o.ctx = ctx
			result, err := g.AdmitOwned(o, nil)
			if err != nil {
				t.Fatal(err)
			}
			o.afterCommit = cancel
			o.usable = usable
			result, err = g.AdmitOwned(o, result.Preparation)
			want := AdmissionQueued
			if !usable {
				want = AdmissionRetiring
			}
			if err != nil || result.Kind != want || o.queue == nil || g.Stats().Leases != 2 {
				t.Fatal("acknowledged ownership undone", result, err)
			}
		})
	}
}
func TestQueueClosedGateAndAcknowledgedRetirementAllowExactCleanup(t *testing.T) {
	for _, status := range []QueueStatus{QueueNeedsTerminalCommit, QueueRetired, QueuePoisoned} {
		t.Run(strconv.Itoa(int(status)), func(t *testing.T) {
			g, o := admissionFixture(t)
			q := admitTestQueue(t, g, o)
			g.Close()
			o.queueOwner.status = status
			result, done, err := q.Terminate(QueueStopped)
			if result != TerminationComplete || err != nil || g.Stats().Leases != 1 {
				t.Fatal("closed gate blocked retained cleanup", result, err)
			}
			writes := 0
			if status == QueueNeedsTerminalCommit {
				writes = 1
			}
			if o.queueOwner.writes != writes {
				t.Fatal("durable transition confused with local retirement")
			}
			select {
			case <-done.Done():
			default:
				t.Fatal("completion not delivered")
			}
		})
	}
}

type nilAdmissionChannel chan int

func (nilAdmissionChannel) Context() context.Context { panic("nil owner invoked") }
func (nilAdmissionChannel) LockObservation(*VisibilityGate) ObservationGuard {
	panic("nil owner invoked")
}
func (nilAdmissionChannel) LockAdmission(*VisibilityGate) AdmissionGuard { panic("nil owner invoked") }
func TestAdmissionTypedNilComparableOwnerRefusesBeforeCallbacks(t *testing.T) {
	g, _ := admissionFixture(t)
	var owner nilAdmissionChannel
	if _, err := g.AdmitOwned(owner, nil); err == nil {
		t.Fatal("nil comparable owner accepted")
	}
}

func TestAdmissionAttachmentOutcomeMatrixRetainsWinner(t *testing.T) {
	for _, outcome := range []CommitOutcome{CommitNotCommitted, CommitAcknowledged, CommitUncertain, 99} {
		for _, withError := range []bool{false, true} {
			t.Run(strconv.Itoa(int(outcome))+strconv.FormatBool(withError), func(t *testing.T) {
				g, creator := admissionFixture(t)
				winner := admitTestQueue(t, g, creator)
				o := &admissionTestOwner{lookupTestOwner: newLookupTestOwner(g), existing: winner, outcome: outcome, usable: true}
				if withError {
					o.commitErr = errors.New("write")
				}
				if _, err := g.LookupOwned(o, o.slug); err != nil {
					t.Fatal(err)
				}
				result, err := g.AdmitOwned(o, nil)
				ack := outcome == CommitAcknowledged && !withError
				uncertain := outcome != CommitNotCommitted && !ack
				if (err == nil) != ack || o.poisoned != uncertain || g.closed != uncertain {
					t.Fatalf("attachment outcome %+v err %v", result, err)
				}
				if ack && result.Kind != AdmissionAttached {
					t.Fatal("attachment not acknowledged")
				}
				if g.Stats().Leases != 3 || len(g.queuedAdmissions) != 1 {
					t.Fatal("attachment outcome discarded winner or added authority")
				}
				select {
				case <-winner.state.completion.Done():
					t.Fatal("attachment completed winner cleanup")
				default:
				}
				if _, err := g.AdmitOwned(o, nil); err == nil {
					t.Fatal("attachment attempt repeated")
				}
			})
		}
	}
}

func TestQueueAttemptSeparatesNotCommittedFromCompetingPoisonCleanup(t *testing.T) {
	g, o := admissionFixture(t)
	q := admitTestQueue(t, g, o)
	copyHandle := *q
	firstEntered, firstRelease := make(chan struct{}), make(chan struct{})
	o.queueOwner.outcome = CommitNotCommitted
	o.queueOwner.cleanup = func() { close(firstEntered); <-firstRelease }
	finished := make(chan TerminationStatus, 1)
	go func() { s, _, _ := q.Terminate(QueueCancelled); finished <- s }()
	<-firstEntered
	status, c, err := copyHandle.Terminate(QueueStopped)
	if status != TerminationPending || err != nil {
		t.Fatalf("pending %v %v", status, err)
	}
	copiedCompletion := *c
	first := c.Attempt()
	if first == nil {
		t.Fatal("missing in-flight attempt")
	}
	select {
	case <-first.Done():
		t.Fatal("attempt completed before callbacks")
	default:
	}
	close(firstRelease)
	if <-finished != TerminationNotCommitted {
		t.Fatal("wrong initial outcome")
	}
	<-first.Done()
	if status, err := first.Result(); status != TerminationNotCommitted || err == nil {
		t.Fatal("failed attempt not delivered")
	}
	select {
	case <-c.Done():
		t.Fatal("uncommitted final completion closed")
	default:
	}
	secondEntered, secondRelease := make(chan struct{}), make(chan struct{})
	o.queueOwner.mu.Lock()
	o.queueOwner.status = QueuePoisoned
	o.queueOwner.cleanup = func() { close(secondEntered); <-secondRelease }
	o.queueOwner.mu.Unlock()
	go func() { s, _, _ := copyHandle.Terminate(QueueStopped); finished <- s }()
	<-secondEntered
	status, again, err := q.Terminate(QueueStopped)
	second := copiedCompletion.Attempt()
	if status != TerminationPending || err != nil || again != c || second == nil || second == first {
		t.Fatal("competing poison attempt not observable")
	}
	copyAttempt := *second
	close(secondRelease)
	if <-finished != TerminationComplete {
		t.Fatal("poison cleanup did not complete")
	}
	<-copyAttempt.Done()
	if result, err := copyAttempt.Result(); result != TerminationComplete || err != nil {
		t.Fatalf("copy result %v %v", result, err)
	}
	if result, err := copiedCompletion.Result(); result != TerminationComplete || err != nil {
		t.Fatal("completion copy lost final result")
	}
	if o.queueOwner.writes != 1 {
		t.Fatal("poison cleanup retried durable write")
	}
	if result, _ := first.Result(); result != TerminationNotCommitted {
		t.Fatal("new attempt mutated historical observer")
	}
}

func TestPreparationConsumedFailureRetainsPinUntilExplicitClose(t *testing.T) {
	g, o := admissionFixture(t)
	prepared, err := g.AdmitOwned(o, nil)
	if err != nil {
		t.Fatal(err)
	}
	copyToken := *prepared.Preparation
	o.outcome = CommitNotCommitted
	if _, err := g.AdmitOwned(o, &copyToken); err == nil {
		t.Fatal("uncommitted accepted")
	}
	if len(g.admissionPreparations) != 1 || g.Stats().Leases != 2 {
		t.Fatal("attempt consumption released resources")
	}
	if _, err := g.AdmitOwned(o, prepared.Preparation); err == nil {
		t.Fatal("consumed attempt replayed")
	}
	g.Close()
	if len(g.admissionPreparations) != 1 || g.Stats().Leases != 2 {
		t.Fatal("Close discarded cleanup ownership")
	}
	prepared.Preparation.Close()
	copyToken.Close()
	if len(g.admissionPreparations) != 0 || g.Stats().Leases != 1 {
		t.Fatal("actual resource release did not release exactly one pin")
	}
}
