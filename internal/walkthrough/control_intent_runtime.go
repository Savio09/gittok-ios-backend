package walkthrough

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Savio09/gittok-ios-backend/internal/auth"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

var (
	errIntentConflict     = errors.New("walkthrough: intent conflict")
	errIntentRequest      = errors.New("walkthrough: invalid intent request")
	errProbeOwner         = errors.New("walkthrough: invalid probe owner")
	errControlRuntimeBusy = errors.New("walkthrough: runtime not drained")
)

// This runtime is deliberately not wired to Service or any network adapter.
// Mutable probe/execution fields belong to store.mu. The separate lifecycle
// owns its atomic stop signal and short in-memory HTTP admission lock.
type intentRuntime struct {
	lifecycle          *runtimeLifecycle
	queues             map[string]*queuedExecution
	preparationCleanup map[*queuedExecution]struct{}
	queueCleanup       map[*queuedExecution]struct{}
	offline            *offlineAdmissionOwner
	observationAdapter *probeAcquisitionAdapter
	associations       map[*probeRun]*probeAssociation
	owner              controlOwner
	ctx                context.Context
	cancel             context.CancelFunc
	stopWatch          func() bool
	policy             *admissionPolicy
	maxJobs            int
	now                func() time.Time
	sessions           map[string]*probeSession
	stopping           bool
	drained            chan struct{}
	drainClosed        bool
	stopErr            error
}
type intentObservation struct{ intent controlIntent }
type beginIntentResult struct {
	observation intentObservation
	probe       *probeHandle
}
type probeHandle struct {
	owner   controlOwner
	id      string
	session *probeSession
}
type probeSession struct {
	admitted              *queuedExecution
	id, principal, target string
	caller, ctx           context.Context
	cancel                context.CancelFunc
	stopCaller, stopPhase func() bool
	eligible              bool
	physical              probePhysical
	run                   *probeRun
}
type probePhysical uint8

const (
	probeUnstarted probePhysical = iota
	probeInFlight
	probeReturned
)

type probeRun struct {
	seed           *probeAcquisitionSeed
	resolvedCommit string
	admission      *probeAdmission
	observation    *probeObservationOwner
	runtime        *intentRuntime
	session        *probeSession
	ctx            context.Context
}
type probeEnd uint8

const (
	probeCallerCancelled probeEnd = iota + 1
	probeRuntimeStopped
	probeDeadlineElapsed
	probeSourceUnavailable
	probeIdentityWithheld
	probeBudgetExhausted
	probeTargetIdentityChanged
)

func (s *controlStore) newIntentRuntime(parent context.Context, limits AdmissionLimits, maxJobs int) (*intentRuntime, error) {
	if parent == nil || parent.Err() != nil || maxJobs < 1 || maxJobs > 64 {
		return nil, errIntentRequest
	}
	policy, err := newAdmissionPolicy(limits)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.unlockControl()
	owner := controlOwner{s, s.ownerStartRevision}
	if err := s.checkOwnerHandleLocked(owner); err != nil {
		return nil, err
	}
	if s.runtime != nil {
		return nil, errControlRuntimeBusy
	}
	for _, e := range s.snapshot.Executions {
		if activeExecutionState(e.State) {
			return nil, errControlStoreUnavailable
		}
	}
	for _, i := range s.snapshot.Intents {
		if i.State == "probe" || activeExecutionState(executionState(i.State)) {
			return nil, errControlStoreUnavailable
		}
		if i.State == "failed" && policy.now().Before(i.CooldownUntil) {
			target := admissionTarget(i.RequestedOwner, i.RequestedName)
			if i.Identity != nil {
				target = canonicalAdmissionTarget(i.Identity.RepoID)
			}
			if err := policy.restoreFailureUntil(target, i.CooldownUntil); err != nil {
				return nil, err
			}
		}
	}
	if parent.Err() != nil {
		return nil, parent.Err()
	}
	ctx, cancel := context.WithCancel(parent)
	r := &intentRuntime{owner: owner, ctx: ctx, cancel: cancel, policy: policy, maxJobs: maxJobs, now: time.Now, sessions: map[string]*probeSession{}, drained: make(chan struct{})}
	r.lifecycle = &runtimeLifecycle{runtime: r, cancel: cancel, done: make(chan struct{}), requestNow: time.Now, principalStarts: make(map[string][]time.Time)}
	policy.now = func() time.Time { return r.now() }
	s.runtime = r
	r.stopWatch = context.AfterFunc(ctx, func() { r.stop() })
	return r, nil
}

func (r *intentRuntime) checkLocked() error {
	if r.owner.store.runtime != r {
		return errControlStoreUnavailable
	}
	if err := r.owner.store.checkOwnerHandleLocked(r.owner); err != nil {
		return err
	}
	if r.stopping || r.lifecycle.stopped.Load() || r.ctx.Err() != nil {
		return errControlStoreUnavailable
	}
	return nil
}

func (r *intentRuntime) BeginIntent(caller context.Context, key, owner, name string) (beginIntentResult, error) {
	if caller == nil {
		return beginIntentResult{}, errIntentRequest
	}
	if err := caller.Err(); err != nil {
		return beginIntentResult{}, err
	}
	principal, ok := auth.FromContext(caller)
	if !ok || !utf8.ValidString(principal.ID) || len(owner) > 39 || len(name) > 100 || !preview.ValidIdentity(owner, name) {
		return beginIntentResult{}, errIntentRequest
	}
	digest, err := intentKeyDigest(key)
	if err != nil {
		return beginIntentResult{}, err
	}
	hash, err := intentRequestFingerprint(owner, name)
	if err != nil {
		return beginIntentResult{}, err
	}
	s := r.owner.store
	s.mu.Lock()
	defer s.unlockControl()
	if err := r.checkLocked(); err != nil {
		return beginIntentResult{}, err
	}
	if err := caller.Err(); err != nil {
		return beginIntentResult{}, err
	}
	request := intentRequest{Version: 1}
	if result, found, err := r.replayIntentLocked(principal.ID, digest, request, hash); found {
		return result, err
	}
	return r.insertIntentLocked(caller, principal.ID, digest, owner, name, request, hash)
}
func (r *intentRuntime) replayIntentLocked(principal, digest string, request intentRequest, hash string) (beginIntentResult, bool, error) {
	for _, i := range r.owner.store.snapshot.Intents {
		if i.Principal == principal && i.KeyDigest == digest {
			if i.request() != request || i.RequestHash != hash {
				return beginIntentResult{}, true, errIntentConflict
			}
			return beginIntentResult{observation: observeIntent(i)}, true, nil
		}
	}
	return beginIntentResult{}, false, nil
}

// Caller holds control and has completed the appropriate v1/v2 authority checks.
// The shared tail owns one admission start, durable write and physical session.
func (r *intentRuntime) insertIntentLocked(caller context.Context, principal, digest, owner, name string, request intentRequest, hash string) (beginIntentResult, error) {
	s := r.owner.store
	target := admissionTarget(owner, name)
	global, err := r.admissionOccupancyLocked(target)
	if err != nil {
		return beginIntentResult{}, err
	}
	if err := r.policy.acquire(principal, target, r.activeCallerLocked(principal), global, r.maxJobs); err != nil {
		return beginIntentResult{}, err
	}
	held := true
	defer func() {
		if held {
			r.policy.release(principal, target, false, false)
		}
	}()
	// The monotonic probe phase includes durable insertion and cannot be reset
	// by a blocked fsync or the later physical adapter.
	phase, cancel := context.WithTimeout(r.ctx, 10*time.Second)
	handedOff := false
	defer func() {
		if !handedOff {
			s.afterUnlock = append(s.afterUnlock, cancel)
		}
	}()
	if len(s.snapshot.Intents) >= maxControlRecords {
		return beginIntentResult{}, errControlCapacity
	}
	now := r.now().UTC()
	if request.Version == 2 {
		parent := r.intentLocked(request.PredecessorReceiptID)
		if parent == nil || now.Before(parent.Updated) {
			return beginIntentResult{}, errIntentRequest
		}
	}
	until := now.Add(7 * 24 * time.Hour)
	if now.IsZero() || !validControlTime(now) || !validControlTime(until) || !until.After(now) {
		return beginIntentResult{}, errIntentRequest
	}
	id, err := newIntentID(s.snapshot)
	if err != nil {
		return beginIntentResult{}, err
	}
	i := controlIntent{ID: id, Principal: principal, KeyDigest: digest, RequestHashVersion: request.Version, RequestHash: hash, PredecessorReceiptID: request.PredecessorReceiptID, ExpectedGitHubID: request.ExpectedGitHubID, RequestedOwner: strings.ToLower(owner), RequestedName: strings.ToLower(name), Created: now, Updated: now, RetryUntil: until, State: "probe", Interest: "attached", GrowthCeiling: maxControlIntentBytes}
	candidate := cloneControlSnapshot(s.snapshot)
	candidate.Intents = append(candidate.Intents, i)
	if err := caller.Err(); err != nil {
		return beginIntentResult{}, err
	}
	if err := phase.Err(); err != nil {
		return beginIntentResult{}, err
	}
	if err := s.replaceIntentRuntimeLocked(s.snapshot.Revision, candidate); err != nil {
		return beginIntentResult{}, err
	}
	h := probeHandle{owner: r.owner, id: id}
	h.session = &probeSession{id: id, principal: principal, target: target, caller: caller, ctx: phase, cancel: cancel, eligible: true}
	// Cancellation during commit leaves a durable terminal tombstone, never a
	// handle. This private temporary session owns the pending cleanup as well.
	r.sessions[id] = h.session
	held = false
	handedOff = true
	if end, err := r.contextEnd(h.session); err != nil {
		observation, terminalErr := r.endProbeLocked(h, end)
		if terminalErr != nil {
			return beginIntentResult{}, terminalErr
		}
		return beginIntentResult{observation: observation}, err
	}
	h.session.stopCaller = context.AfterFunc(caller, func() { _, _ = r.endProbe(h, probeCallerCancelled) })
	h.session.stopPhase = context.AfterFunc(phase, func() {
		end := probeDeadlineElapsed
		if r.ctx.Err() != nil {
			end = probeRuntimeStopped
		}
		_, _ = r.endProbe(h, end)
	})
	return beginIntentResult{observation: observeIntent(i), probe: &h}, nil
}

func observeIntent(i controlIntent) intentObservation {
	// Reuse the existing deep clone for descriptor/identity pointers.
	return intentObservation{cloneControlSnapshot(controlSnapshot{Intents: []controlIntent{i}}).Intents[0]}
}

// Count each retained queued/cleanup execution once unless its creator still
// owns the physical pending unit. Failed cooldowns retain their historical unit;
// attachments add caller interest, never another global execution.
func (r *intentRuntime) admissionOccupancyLocked(target string) (int, error) {
	s := r.owner.store
	failed := map[string]bool{}
	for _, i := range s.snapshot.Intents {
		if i.State == "probe" && r.sessions[i.ID] == nil {
			retained := false
			for q := range r.preparationCleanup {
				retained = retained || q.creator.id == i.ID
			}
			// Failed persistence can leave the old probe row while the exact physical
			// session has returned and its reservation owns cleanup independently.
			if !s.failed || !retained {
				s.poisonLocked()
				return 0, errControlStoreUnavailable
			}
		}
		if i.State != "failed" || !r.now().Before(i.CooldownUntil) {
			continue
		}
		if admissionTarget(i.RequestedOwner, i.RequestedName) == target || i.Identity != nil && admissionTarget(i.Identity.Owner, i.Identity.Name) == target {
			return 0, rejectAdmission("target_cooldown", i.CooldownUntil.Sub(r.now()), false)
		}
		if r.sessions[i.ID] != nil {
			continue
		}
		unit := "intent:" + i.ID
		if i.ExecutionID != "" {
			unit = "execution:" + i.ExecutionID
		}
		failed[unit] = true
	}
	for id, q := range r.queues {
		if r.sessions[q.creator.id] != q.creator {
			failed["execution:"+id] = true
		}
	}
	for q := range r.preparationCleanup {
		if r.sessions[q.creator.id] != q.creator {
			failed["intent:"+q.creator.id] = true
		}
	}
	for _, e := range s.snapshot.Executions {
		if activeExecutionState(e.State) && r.queues[e.ID] == nil {
			s.poisonLocked()
			return 0, errControlStoreUnavailable
		}
	}
	return len(failed), nil
}

func newIntentID(snapshot controlSnapshot) (string, error) {
	ids := map[string]bool{snapshot.StoreID: true, snapshot.LedgerID: true, snapshot.ArtifactStoreID: true}
	keys := map[string]bool{}
	for _, i := range snapshot.Intents {
		ids[i.ID] = true
		if i.ArtifactID != "" {
			ids[i.ArtifactID] = true
		}
	}
	for _, e := range snapshot.Executions {
		ids[e.ID] = true
		if e.ArtifactID != "" {
			ids[e.ArtifactID] = true
		}
		if e.Publication != nil {
			ids[e.Publication.ArtifactID] = true
		}
	}
	claims, err := controlReconciliationClaims(snapshot)
	if err != nil {
		return "", err
	}
	for key := range claims {
		keys[key] = true
	}
	for _, row := range snapshot.Accounting.Entries {
		keys[row.Key] = true
	}
	for _, key := range snapshot.Migration.UnmappedKeys {
		keys[key] = true
	}
	for _, source := range snapshot.Migration.Sources {
		for _, key := range source.Keys {
			keys[key] = true
		}
	}
	for attempt := 0; attempt < 8; attempt++ {
		id, err := artifactRandomID()
		if err != nil {
			return "", errControlStoreUnavailable
		}
		collision := ids[id]
		for ordinal := 1; ordinal <= 16; ordinal++ {
			if keys[controlReservationKey(id, fmt.Sprintf("responses-v1-%d", ordinal))] {
				collision = true
			}
		}
		if !collision {
			return id, nil
		}
	}
	return "", errControlStoreUnavailable
}

func (r *intentRuntime) activeCallerLocked(principal string) int {
	active := 0
	for _, i := range r.owner.store.snapshot.Intents {
		if i.Principal == principal && i.Interest == "attached" && activeExecutionState(executionState(i.State)) && r.sessions[i.ID] == nil {
			active++
		}
	}
	for q := range r.preparationCleanup {
		i := r.intentLocked(q.creator.id)
		if q.creator.principal == principal && r.sessions[q.creator.id] != q.creator && (i == nil || i.Interest != "attached" || !activeExecutionState(executionState(i.State))) {
			active++
		}
	}
	return active
}
func (r *intentRuntime) hasPreparationCleanupLocked(session *probeSession) bool {
	for q := range r.preparationCleanup {
		if q.creator == session {
			return true
		}
	}
	return false
}
