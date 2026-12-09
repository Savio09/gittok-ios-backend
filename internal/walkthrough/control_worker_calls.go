package walkthrough

import (
	"context"
	"errors"
	"strconv"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type workerEngineCalls struct {
	worker        *executionWorker
	deferred      []func()
	plans         []engineCallPlan
	reservation   generation.Reservation
	prepared      enginePreparedCall
	before, after generation.AccountingInventory
	actual        *int64
	disposition   string
	receipts      map[string]*workerCallReceipt
	turn          bool // outer accounting sequence is held by this exact worker

	pendingObservations []accountingObservation // scalars from this acknowledgement only
}
type workerCallReceipt struct {
	reservation          generation.Reservation
	dispatched, finished bool
}

func (d *workerEngineCalls) registered() bool {
	if d == nil || d.worker == nil || d.worker.queue == nil {
		return false
	}
	q := d.worker.queue
	s := q.runtime.owner.store
	s.mu.Lock()
	defer s.unlockControl()
	return s.runtime == q.runtime && q.runtime.queues[q.id] == q && q.worker == d.worker && d.worker.calls == d && !d.worker.returned
}
func (d *workerEngineCalls) begin() error {
	if !d.registered() {
		return errProbeOwner
	}
	o := d.worker.queue.runtime.offline
	o.accountingMu.Lock()
	d.turn = true
	inventory, err := o.ledger.Inventory()
	if err == nil {
		d.before = inventory
		d.after = inventory
		s := o.runtime.owner.store
		s.mu.Lock()
		if s.failed {
			err = errControlStoreUnavailable
		} else if !controlCheckpointMatchesInventory(s.snapshot.Accounting, inventory) {
			s.poisonLocked()
			err = errControlAccountingUnreconciled
		}
		if cleanup := s.unlockControlDeferred(); cleanup != nil {
			d.deferred = append(d.deferred, cleanup)
		}
	}
	if err != nil {
		d.poison()
		d.end()
	}
	return err
}
func (d *workerEngineCalls) end() {
	if d.turn {
		d.turn = false
		d.worker.queue.runtime.offline.accountingMu.Unlock()
		pending := d.deferred
		d.deferred = nil
		for _, f := range pending {
			f()
		}
	}
}
func (d *workerEngineCalls) poison() {
	s := d.worker.queue.runtime.owner.store
	s.mu.Lock()
	s.poisonLocked()
	cleanup := s.unlockControlDeferred()
	d.end()
	if cleanup != nil {
		cleanup()
	}
}
func (d *workerEngineCalls) ReservePlans(ctx context.Context, jobID string, plans []engineCallPlan) ([]generation.Reservation, error) {
	if !d.registered() {
		return nil, errProbeOwner
	}
	w := d.worker
	q := w.queue
	if ctx != w.ctx || jobID != q.id || len(plans) < 1 || len(plans) > 2 {
		return nil, errProbeOwner
	}
	s := q.runtime.owner.store
	s.mu.Lock()
	e := executionIn(&s.snapshot, q.id)
	next := 0
	if e != nil {
		next = len(e.Calls) + 1
	}
	s.unlockControl()
	for n, p := range plans {
		c := controlCall{Ordinal: p.Ordinal, ID: "responses-v1-" + strconv.Itoa(p.Ordinal), Role: p.Role, Model: p.Model, PolicySHA256: p.PolicySHA256, MaxInputBytes: p.MaxInputBytes, MaxOutputTokens: p.MaxOutputTokens, MaximumMicros: p.MaximumMicros, PreparedSHA256: p.PreparedSHA256, Disposition: "planned"}
		if p.Ordinal != next+n || validateControlCall(c) != nil || p.Model != q.runtime.offline.workers.engine.cfg.Model || p.PolicySHA256 != q.descriptor.GenerationSHA256 || p.MaxInputBytes > q.runtime.offline.workers.engine.cfg.MaxInputBytes || p.MaxOutputTokens > q.runtime.offline.workers.engine.cfg.MaxOutputTokens || p.PreparedSHA256 == "" && (len(plans) != 2 || n != 1 || p.Role != "reviewer") {
			return nil, errProbeOwner
		}
	}
	// The first paid plan requires a real fresh observation. Later plans retain
	// the same seed/fence and are still checked by each gate transaction.
	var permit *githubclient.OwnedVisibilityPermit
	if d.receipts == nil {
		var err error
		permit, err = w.fresh()
		if err != nil {
			return nil, err
		}
		defer permit.Close()
	}
	if err := d.begin(); err != nil {
		return nil, err
	}
	defer d.end()
	d.plans = append([]engineCallPlan(nil), plans...)
	if err := w.lease.Commit(githubclient.WorkerPlan, permit); err != nil {
		return nil, err
	}
	if d.receipts == nil {
		d.receipts = map[string]*workerCallReceipt{}
	}
	var granted []generation.Reservation
	for _, plan := range plans {
		if err := d.begin(); err != nil {
			return granted, err
		}
		if err := ctx.Err(); err != nil {
			return granted, err
		}
		id := "responses-v1-" + strconv.Itoa(plan.Ordinal)
		res, err := q.runtime.offline.ledger.Reserve(q.id, id, plan.MaximumMicros)
		if err != nil {
			if errors.Is(err, generation.ErrBudgetExceeded) {
				d.disposition = "not_reserved"
				if failure := d.ackAccounting(); failure != nil {
					return granted, errors.Join(err, failure)
				}
			} else {
				d.poison()
			}
			return granted, err
		}
		if res.AlreadyReserved || res.AlreadySettled {
			d.poison()
			return granted, generation.ErrReservationConflict
		}
		d.reservation = res
		d.actual = nil
		d.disposition = "reserved"
		if err = d.ackInventory(); err != nil {
			return granted, err
		}
		d.receipts[id] = &workerCallReceipt{reservation: res}
		granted = append(granted, res)
	}
	return granted, nil
}
func (d *workerEngineCalls) exact(res generation.Reservation) (*workerCallReceipt, error) {
	if !d.registered() {
		return nil, errProbeOwner
	}
	r := d.receipts[res.CallID]
	if r == nil || r.reservation != res || res.JobID != d.worker.queue.id || r.finished {
		return nil, errProbeOwner
	}
	return r, nil
}
func (d *workerEngineCalls) BeforeDispatch(ctx context.Context, res generation.Reservation, prepared enginePreparedCall) error {
	if ctx != d.worker.ctx {
		return errProbeOwner
	}
	r, err := d.exact(res)
	if err != nil || r.dispatched {
		return errProbeOwner
	}
	if err = d.begin(); err != nil {
		return err
	}
	defer d.end()
	recheck, err := d.worker.queue.runtime.offline.ledger.Reserve(res.JobID, res.CallID, res.MaxCostMicros)
	if err != nil {
		d.poison()
		return err
	}
	if !recheck.AlreadyReserved || recheck.AlreadySettled || recheck.MaxCostMicros != res.MaxCostMicros {
		return generation.ErrReservationConflict
	}
	d.reservation = res
	d.prepared = prepared
	// Retire local dispatch authority before even an uncertain durable ack.
	r.dispatched = true
	return d.worker.lease.Commit(githubclient.WorkerDispatch, nil)
}
func (d *workerEngineCalls) Finish(res generation.Reservation, actual *int64) error {
	r, err := d.exact(res)
	if err != nil {
		return err
	}
	r.finished = true // No replay after ambiguous settlement or failed checkpoint.
	if err = d.begin(); err != nil {
		return err
	}
	defer d.end()
	d.reservation = res
	d.actual = actual
	d.disposition = "unknown"
	if actual != nil {
		if err = d.worker.queue.runtime.offline.ledger.Settle(res, *actual); err != nil {
			d.poison()
			return err
		}
		d.disposition = "settled"
	}
	return d.ackInventory()
}
func (d *workerEngineCalls) ReleaseUnused(res generation.Reservation) error {
	r, err := d.exact(res)
	if err != nil || r.dispatched {
		return errProbeOwner
	}
	if err = d.begin(); err != nil {
		return err
	}
	defer d.end()
	s := d.worker.queue.runtime.owner.store
	s.mu.Lock()
	e := executionIn(&s.snapshot, res.JobID)
	valid := false
	if e != nil {
		for _, c := range e.Calls {
			if c.ID == res.CallID && c.Disposition == "reserved" && c.MaximumMicros == res.MaxCostMicros {
				valid = true
			}
		}
	}
	s.unlockControl()
	if !valid {
		return errProbeOwner
	}
	r.finished = true
	zero := int64(0)
	d.reservation = res
	d.actual = &zero
	d.disposition = "settled"
	if err = d.worker.queue.runtime.offline.ledger.Settle(res, 0); err != nil {
		d.poison()
		return err
	}
	return d.ackInventory()
}
func (d *workerEngineCalls) ackInventory() error {
	var err error
	d.after, err = d.worker.queue.runtime.offline.ledger.Inventory()
	if err != nil {
		d.poison()
		return err
	}
	if err = d.ackAccounting(); err != nil {
		return err
	}
	d.before = d.after
	return nil
}
func (d *workerEngineCalls) commitLocked(action githubclient.WorkerAction) (githubclient.CommitOutcome, error) {
	w := d.worker
	q := w.queue
	s := q.runtime.owner.store
	if !d.turn || s.failed || !controlCheckpointMatchesInventory(s.snapshot.Accounting, d.before) {
		return githubclient.CommitNotCommitted, errControlAccountingUnreconciled
	}
	candidate := cloneControlSnapshot(s.snapshot)
	e := executionIn(&candidate, q.id)
	if e == nil || e.Identity != q.identity {
		return githubclient.CommitNotCommitted, errProbeOwner
	}
	if action == githubclient.WorkerAccounting && d.disposition == "not_reserved" {
		if !controlCheckpointMatchesInventory(s.snapshot.Accounting, d.before) || e.Generation != q.generation || !activeExecutionState(e.State) {
			return githubclient.CommitNotCommitted, errProbeOwner
		}
		var refused []int
		for n := range e.Calls {
			call := &e.Calls[n]
			if call.Disposition == "planned" {
				_, exists, err := d.before.Find(q.id, call.ID)
				if err != nil || exists {
					return githubclient.CommitNotCommitted, errControlAccountingUnreconciled
				}
				call.Disposition = "not_reserved"
				refused = append(refused, n)
			}
		}
		e.Generation++
		e.State = executionFailed
		e.Reason = "budget_exhausted"
		e.Eligible = false
		e.Reusable = false
		e.Updated = laterControlTime(e.Updated, q.runtime.now().UTC())
		e.Terminal = e.Updated
		updateExecutionReceipts(&candidate, *e)
		cooldown := q.failureCooldownCandidate(&candidate, e.Terminal)
		outcome, err := commitWorkerCandidate(s, candidate)
		if outcome == githubclient.CommitAcknowledged {
			for _, n := range refused {
				call := e.Calls[n]
				d.pendingObservations = append(d.pendingObservations, accountingObservation{ordinal: call.Ordinal, role: accountingRole(call.Role), disposition: "not_reserved", rowState: "not_reserved", revision: s.snapshot.Revision})
			}
			if failure := q.runtime.policy.restoreFailureUntil(canonicalAdmissionTarget(q.identity.RepoID), cooldown); failure != nil {
				s.poisonLocked()
				return githubclient.CommitUncertain, failure
			}
			q.runtime.requestQueueEndLocked(q, githubclient.QueueStopped)
		}
		return outcome, err
	}
	if action == githubclient.WorkerPlan {
		if e.Generation != q.generation || !activeExecutionState(e.State) {
			return githubclient.CommitNotCommitted, errProbeOwner
		}
		for _, p := range d.plans {
			if p.Ordinal != len(e.Calls)+1 || p.PolicySHA256 != q.descriptor.GenerationSHA256 || p.Model != q.runtime.offline.workers.engine.cfg.Model {
				return githubclient.CommitNotCommitted, errProbeOwner
			}
			e.Calls = append(e.Calls, controlCall{Ordinal: p.Ordinal, ID: "responses-v1-" + strconv.Itoa(p.Ordinal), Role: p.Role, Model: p.Model, PolicySHA256: p.PolicySHA256, MaxInputBytes: p.MaxInputBytes, MaxOutputTokens: p.MaxOutputTokens, MaximumMicros: p.MaximumMicros, PreparedSHA256: p.PreparedSHA256, Disposition: "planned"})
		}
		e.APIAttempts = q.seed.budget.AttemptsUsed()
		e.State = executionWriting
		e.Updated = laterControlTime(e.Updated, q.runtime.now().UTC())
		updateExecutionReceipts(&candidate, *e)
		return commitWorkerCandidate(s, candidate)
	}
	var call *controlCall
	for n := range e.Calls {
		if e.Calls[n].ID == d.reservation.CallID {
			call = &e.Calls[n]
		}
	}
	if call == nil || call.MaximumMicros != d.reservation.MaxCostMicros {
		return githubclient.CommitNotCommitted, errProbeOwner
	}
	if action == githubclient.WorkerDispatch {
		p := d.prepared
		if call.Disposition != "reserved" || !validSHA256Digest(p.SHA256) || p.InputBytes < 1 || p.InputBytes > call.MaxInputBytes || p.OutputTokens < 1 || p.OutputTokens > call.MaxOutputTokens || p.MaximumMicros > call.MaximumMicros || call.PreparedSHA256 != "" && call.PreparedSHA256 != p.SHA256 {
			return githubclient.CommitNotCommitted, errProbeOwner
		}
		call.PreparedSHA256 = p.SHA256
		call.Disposition = "dispatching"
		if call.Role == "reviewer" {
			e.State = executionReviewing
		} else {
			e.State = executionWriting
		}
		e.Updated = laterControlTime(e.Updated, q.runtime.now().UTC())
		updateExecutionReceipts(&candidate, *e)
		return commitWorkerCandidate(s, candidate)
	}
	if action != githubclient.WorkerAccounting {
		return githubclient.CommitNotCommitted, errProbeOwner
	}
	if d.disposition == "reserved" && call.Disposition != "planned" || d.disposition == "settled" && call.Disposition != "reserved" && call.Disposition != "dispatching" || d.disposition == "unknown" && call.Disposition != "reserved" && call.Disposition != "dispatching" {
		return githubclient.CommitNotCommitted, errProbeOwner
	}
	call.Disposition = d.disposition
	call.ActualMicros = d.actual
	checkpoint, err := workerCheckpoint(s.snapshot.Accounting, d.before, d.after, d.reservation, d.disposition)
	if err != nil {
		return githubclient.CommitNotCommitted, err
	}
	candidate.Accounting = checkpoint
	if err = s.persistRuntimeSnapshotLocked(s.snapshot.Revision, candidate); err != nil {
		if s.failed {
			return githubclient.CommitUncertain, err
		}
		return githubclient.CommitNotCommitted, err
	}
	if observation, ok := projectAccountingObservation(*call, d.after, candidate.Accounting, q.id, s.snapshot.Revision); ok {
		d.pendingObservations = []accountingObservation{observation}
	}
	// A current unknown outcome is a source barrier even while its worker exits.
	if d.disposition == "unknown" {
		source, _ := sourceIdentityFor(q.identity)
		if s.accountingBarriers.sources == nil {
			s.accountingBarriers.sources = map[stableSourceIdentity][]string{}
		}
		row, _, _ := d.after.Find(q.id, call.ID)
		s.accountingBarriers.sources[source] = append(s.accountingBarriers.sources[source], row.Key)
	}
	return githubclient.CommitAcknowledged, nil
}

// Exactly one reservation may change; all historical flags and the original
// owner-start revision are copied, never regenerated by startup reconciliation.
func workerCheckpoint(old *controlAccountingCheckpoint, before, after generation.AccountingInventory, res generation.Reservation, disposition string) (*controlAccountingCheckpoint, error) {
	if old == nil || !controlCheckpointMatchesInventory(old, before) || after.LedgerID() != before.LedgerID() || after.WindowID() != before.WindowID() {
		return nil, errControlAccountingUnreconciled
	}
	target, ok, err := after.Find(res.JobID, res.CallID)
	if err != nil || !ok || target.MaximumMicros != res.MaxCostMicros {
		return nil, errControlAccountingUnreconciled
	}
	prior := map[string]controlAccountingObservation{}
	for _, row := range old.Entries {
		prior[row.Key] = row
	}
	cp := *old
	cp.InventorySHA256 = after.Digest()
	cp.Entries = make([]controlAccountingObservation, 0, len(after.Entries()))
	for _, row := range after.Entries() {
		previous, exists := prior[row.Key]
		if row.Key != target.Key {
			if !exists || row.MaximumMicros != previous.MaximumMicros || row.ActualMicros != previous.ActualMicros || row.Settled != previous.Settled {
				return nil, errControlAccountingUnreconciled
			}
		} else {
			if exists && (previous.MaximumMicros != row.MaximumMicros || previous.Settled) {
				return nil, errControlAccountingUnreconciled
			}
			if !exists && disposition != "reserved" {
				return nil, errControlAccountingUnreconciled
			}
			previous = controlAccountingObservation{Key: row.Key, MaximumMicros: row.MaximumMicros, ActualMicros: row.ActualMicros, Settled: row.Settled, ReviewRequired: previous.ReviewRequired || disposition == "unknown", GlobalReviewRequired: previous.GlobalReviewRequired}
		}
		cp.Entries = append(cp.Entries, previous)
		delete(prior, row.Key)
	}
	if len(prior) != 0 {
		return nil, errControlAccountingUnreconciled
	}
	return &cp, nil
}
