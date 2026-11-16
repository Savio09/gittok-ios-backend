package walkthrough

import "time"

// Probe policy against an independent bounded copy: advice consumes no start,
// changes no cooldown, and reserves neither future capacity nor spending.
func (r *intentRuntime) successorPolicyLocked(i controlIntent, targetID int64) string {
	if r.now().Before(i.CooldownUntil) {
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
	if p.checkCooldown(canonicalAdmissionTarget(targetID)) != nil || i.Identity != nil && p.checkCooldown(canonicalAdmissionTarget(i.Identity.RepoID)) != nil {
		return "target_cooldown"
	}
	if len(r.owner.store.snapshot.Intents) >= maxControlRecords || p.acquire(i.Principal, target, r.activeCallerLocked(i.Principal), occupied, r.maxJobs) != nil {
		return "admission_limited"
	}
	return "eligible"
}
