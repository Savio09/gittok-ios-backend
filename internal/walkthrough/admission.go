package walkthrough

import (
	"errors"
	"strconv"
	"strings"
	"time"
)

var ErrAdmissionLimited = errors.New("walkthrough admission limited")

// AdmissionLimits bound starts, including failed probes. They do not replace
// the independent durable spending ledger or per-execution provider budgets.
type AdmissionLimits struct {
	CallerStarts    int
	GlobalStarts    int
	ActivePerCaller int
	MaxTracked      int
	Window          time.Duration
	FailureCooldown time.Duration
}

func DefaultAdmissionLimits() AdmissionLimits {
	return AdmissionLimits{CallerStarts: 4, GlobalStarts: 20, ActivePerCaller: 2, MaxTracked: 1024, Window: time.Minute, FailureCooldown: 2 * time.Minute}
}
func (l AdmissionLimits) Validate() error {
	if l.CallerStarts < 1 || l.CallerStarts > 60 || l.GlobalStarts < l.CallerStarts || l.GlobalStarts > 1000 || l.ActivePerCaller < 1 || l.ActivePerCaller > 16 || l.MaxTracked < 1 || l.MaxTracked > 4096 || l.Window < time.Second || l.Window > time.Hour || l.FailureCooldown < time.Second || l.FailureCooldown > time.Hour {
		return errors.New("walkthrough admission limits are outside supported bounds")
	}
	return nil
}

type AdmissionError struct {
	Code       string
	RetryAfter time.Duration
	Capacity   bool
}

func (e *AdmissionError) Error() string { return "walkthrough admission temporarily limited" }
func (e *AdmissionError) Unwrap() error {
	if e.Capacity {
		return ErrJobsBusy
	}
	return ErrAdmissionLimited
}
func rejectAdmission(code string, retry time.Duration, capacity bool) error {
	if retry < time.Second {
		retry = time.Second
	}
	if retry > 2*time.Minute {
		retry = 2 * time.Minute
	}
	return &AdmissionError{Code: code, RetryAfter: retry, Capacity: capacity}
}

type callerAdmission struct {
	starts  []time.Time
	pending int
}
type targetAdmission struct {
	inFlight  int
	coolUntil time.Time
}

// Each policy has one exclusive owner mutex: legacy Service.mu or the new
// controlStore.mu, never both. There are no policy locks or goroutines, and
// neither caller IDs nor target slugs appear in error text.
type admissionPolicy struct {
	limits  AdmissionLimits
	now     func() time.Time
	callers map[string]*callerAdmission
	targets map[string]*targetAdmission
	starts  []time.Time
	pending int
}

func newAdmissionPolicy(limits AdmissionLimits) (*admissionPolicy, error) {
	if err := limits.Validate(); err != nil {
		return nil, err
	}
	return &admissionPolicy{limits: limits, now: time.Now, callers: map[string]*callerAdmission{}, targets: map[string]*targetAdmission{}}, nil
}
func admissionTarget(owner, name string) string    { return strings.ToLower(owner + "/" + name) }
func canonicalAdmissionTarget(repoID int64) string { return "repo:" + strconv.FormatInt(repoID, 10) }

func (p *admissionPolicy) checkCooldown(target string) error {
	if entry := p.targets[target]; entry != nil && p.now().Before(entry.coolUntil) {
		return rejectAdmission("target_cooldown", entry.coolUntil.Sub(p.now()), false)
	}
	return nil
}

// promoteTarget transfers one already-bounded probe reservation to its verified
// repository identity. Aliases share execution cooldown without an alias cache.
func (p *admissionPolicy) promoteTarget(raw, canonical string) error {
	if err := p.checkCooldown(raw); err != nil {
		return err
	}
	if err := p.checkCooldown(canonical); err != nil {
		return err
	}
	source := p.targets[raw]
	destination := p.targets[canonical]
	if source == nil || source.inFlight < 1 {
		return rejectAdmission("admission_capacity", 2*time.Second, true)
	}
	if destination == nil && len(p.targets) >= p.limits.MaxTracked && source.inFlight > 1 {
		return rejectAdmission("admission_capacity", 2*time.Second, true)
	}
	source.inFlight--
	if source.inFlight == 0 {
		delete(p.targets, raw)
	}
	if destination == nil {
		destination = &targetAdmission{}
		p.targets[canonical] = destination
	}
	destination.inFlight++
	return nil
}
func recentStarts(starts []time.Time, cutoff time.Time) []time.Time {
	first := 0
	for first < len(starts) && !starts[first].After(cutoff) {
		first++
	}
	// Reuse the bounded slice rather than retaining an ever-growing prefix.
	copy(starts, starts[first:])
	return starts[:len(starts)-first]
}
func (p *admissionPolicy) cleanup(now time.Time) {
	cutoff := now.Add(-p.limits.Window)
	p.starts = recentStarts(p.starts, cutoff)
	for id, c := range p.callers {
		c.starts = recentStarts(c.starts, cutoff)
		if c.pending == 0 && len(c.starts) == 0 {
			delete(p.callers, id)
		}
	}
	for key, target := range p.targets {
		if target.inFlight == 0 && !now.Before(target.coolUntil) {
			delete(p.targets, key)
		}
	}
}
func (p *admissionPolicy) acquire(caller, target string, active, globalActive, maxJobs int) error {
	now := p.now()
	p.cleanup(now)
	c := p.callers[caller]
	pending := 0
	if c != nil {
		pending = c.pending
	}
	if active+pending >= p.limits.ActivePerCaller {
		return rejectAdmission("caller_busy", 2*time.Second, false)
	}
	if globalActive+p.pending >= maxJobs {
		return rejectAdmission("admission_capacity", 2*time.Second, true)
	}
	if c != nil && len(c.starts) >= p.limits.CallerStarts {
		return rejectAdmission("admission_rate_limited", c.starts[0].Add(p.limits.Window).Sub(now), false)
	}
	if len(p.starts) >= p.limits.GlobalStarts {
		return rejectAdmission("admission_rate_limited", p.starts[0].Add(p.limits.Window).Sub(now), false)
	}
	entry := p.targets[target]
	if entry != nil && now.Before(entry.coolUntil) {
		return rejectAdmission("target_cooldown", entry.coolUntil.Sub(now), false)
	}
	if (c == nil && len(p.callers) >= p.limits.MaxTracked) || (entry == nil && len(p.targets) >= p.limits.MaxTracked) {
		return rejectAdmission("admission_capacity", 2*time.Second, true)
	}
	if c == nil {
		c = &callerAdmission{}
		p.callers[caller] = c
	}
	if entry == nil {
		entry = &targetAdmission{}
		p.targets[target] = entry
	}
	c.starts = append(c.starts, now)
	p.starts = append(p.starts, now)
	c.pending++
	p.pending++
	entry.inFlight++
	return nil
}

// release transfers a target reservation to a newly created worker when keep
// is true; caller pending always ends when admission returns. Cancellation is
// still a charged attempt, but does not create a failed-target cooldown.
func (p *admissionPolicy) release(caller, target string, failed, keep bool) {
	p.callers[caller].pending--
	p.pending--
	if !keep {
		p.finish(target, failed)
	}
}
func (p *admissionPolicy) coolingDown(target string) bool {
	entry := p.targets[target]
	return entry != nil && p.now().Before(entry.coolUntil)
}
func (p *admissionPolicy) finish(target string, failed bool) {
	p.finishAt(target, failed, p.now())
}
func (p *admissionPolicy) finishAt(target string, failed bool, completed time.Time) {
	entry := p.targets[target]
	if entry == nil {
		return
	}
	if entry.inFlight > 0 {
		entry.inFlight--
	}
	if failed {
		entry.coolUntil = completed.Add(p.limits.FailureCooldown)
	}
	if entry.inFlight == 0 && !p.now().Before(entry.coolUntil) {
		delete(p.targets, target)
	}
}

// restoreFailure recovers the still-live cooldown from a durable failed receipt.
// If configured bounds cannot retain those records, startup fails closed.
func (p *admissionPolicy) restoreFailure(target string, completed time.Time) error {
	return p.restoreFailureUntil(target, completed.Add(p.limits.FailureCooldown))
}

// Restore the original durable deadline; physical retirement must not extend it.
func (p *admissionPolicy) restoreFailureUntil(target string, until time.Time) error {
	if !p.now().Before(until) {
		return nil
	}
	entry := p.targets[target]
	if entry == nil {
		if len(p.targets) >= p.limits.MaxTracked {
			return errors.New("walkthrough cooldown history exceeds configured capacity")
		}
		entry = &targetAdmission{}
		p.targets[target] = entry
	}
	if until.After(entry.coolUntil) {
		entry.coolUntil = until
	}
	return nil
}

// Admission preflights promotion while control is held, before persistence.
// Applying this exact prepared delta after acknowledgement cannot fail or
// reacquire capacity and does not consume another rate start.
type targetPromotion struct {
	raw, canonical      string
	source, destination *targetAdmission
}

func (p *admissionPolicy) preparePromotion(raw, canonical string) (*targetPromotion, error) {
	if err := p.checkCooldown(raw); err != nil {
		return nil, err
	}
	if err := p.checkCooldown(canonical); err != nil {
		return nil, err
	}
	source, destination := p.targets[raw], p.targets[canonical]
	if source == nil || source.inFlight < 1 {
		return nil, rejectAdmission("admission_capacity", 2*time.Second, true)
	}
	if destination == nil && len(p.targets) >= p.limits.MaxTracked && source.inFlight > 1 {
		return nil, rejectAdmission("admission_capacity", 2*time.Second, true)
	}
	if destination == nil {
		destination = &targetAdmission{}
	}
	return &targetPromotion{raw, canonical, source, destination}, nil
}
func (v *targetPromotion) apply(p *admissionPolicy) {
	if v.raw == v.canonical {
		return
	}
	v.source.inFlight--
	if v.source.inFlight == 0 {
		delete(p.targets, v.raw)
	}
	p.targets[v.canonical] = v.destination
	v.destination.inFlight++
}
