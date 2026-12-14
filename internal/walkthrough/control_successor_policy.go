package walkthrough

import "time"

// Probe policy against an independent bounded copy: advice consumes no start,
// changes no cooldown, and reserves neither future capacity nor spending.
func (r *intentRuntime) successorPolicyLocked(i controlIntent, targetID int64) string {
	if r.successorCooldownLocked(i, targetID) != nil {
		return "target_cooldown"
	}
	target := admissionTarget(i.RequestedOwner, i.RequestedName)
	occupied, err := r.admissionOccupancyLocked(target)
	if err != nil {
		return "admission_limited"
	}
	original := r.policy
	p := *original
	p.starts = append([]time.Time(nil), original.starts...)
	p.callers = make(map[string]*callerAdmission, len(original.callers))
	for key, value := range original.callers {
		copy := *value
		copy.starts = append([]time.Time(nil), value.starts...)
		p.callers[key] = &copy
	}
	p.targets = make(map[string]*targetAdmission, len(original.targets))
	for key, value := range original.targets {
		copy := *value
		p.targets[key] = &copy
	}
	if len(r.owner.store.snapshot.Intents) >= maxControlRecords || p.acquire(i.Principal, target, r.activeCallerLocked(i.Principal), occupied, r.maxJobs) != nil {
		return "admission_limited"
	}
	return "eligible"
}

func (r *intentRuntime) successorCooldownLocked(i controlIntent, targetID int64) error {
	if r.now().Before(i.CooldownUntil) {
		return rejectAdmission("target_cooldown", i.CooldownUntil.Sub(r.now()), false)
	}
	if err := r.policy.checkCooldown(canonicalAdmissionTarget(targetID)); err != nil {
		return err
	}
	if i.Identity != nil {
		return r.policy.checkCooldown(canonicalAdmissionTarget(i.Identity.RepoID))
	}
	return nil
}
