package walkthrough

import "github.com/Savio09/gittok-ios-backend/internal/githubclient"

// An exact live turn proves the outer accounting sequence is held. No gate or
// control callback acquires that sequence, and intermediate reads never compare
// stale inventory against a legitimately advanced checkpoint.
type admissionAccountingTurn struct {
	closed   bool
	deferred []func()
	owner    *offlineAdmissionOwner
	plan     *probeAdmission
}

func (a *probeAcquisitionAdapter) beginAdmissionAccounting(seed *probeAcquisitionSeed) (*admissionAccountingTurn, error) {
	o := a.runtime.offline
	o.accountingMu.Lock()
	s := a.runtime.owner.store
	s.mu.Lock()
	guard := probeAdmissionGuard{owner: seed.owner, gate: a.gate}
	err := guard.validateStructure()
	cleanup := s.unlockControlDeferred()
	if err != nil {
		o.accountingMu.Unlock()
		if cleanup != nil {
			cleanup()
		}
		return nil, err
	}
	var pending []func()
	if cleanup != nil {
		pending = append(pending, cleanup)
	}
	inventory, err := o.ledger.Inventory()
	s.mu.Lock()
	if err != nil {
		s.poisonLocked()
	} else {
		err = guard.validateStructure()
	}
	var turn *admissionAccountingTurn
	if err == nil {
		if guard.plan.accountingTurn != nil {
			err = errProbeOwner
		} else {
			turn = &admissionAccountingTurn{owner: o, plan: guard.plan, deferred: pending}
			guard.plan.inventory = inventory
			guard.plan.accountingTurn = turn
		}
	}
	cleanup = s.unlockControlDeferred()
	if err != nil {
		o.accountingMu.Unlock()
	}
	if err != nil {
		for _, f := range pending {
			f()
		}
		if cleanup != nil {
			cleanup()
		}
	} else if cleanup != nil {
		turn.deferred = append(turn.deferred, cleanup)
	}
	return turn, err
}
func (t *admissionAccountingTurn) release() {
	if !t.closed {
		t.closed = true
		t.owner.accountingMu.Unlock()
		for _, f := range t.deferred {
			f()
		}
		t.deferred = nil
	}
}
func (t *admissionAccountingTurn) close() {
	s := t.owner.runtime.owner.store
	s.mu.Lock()
	if t.plan.accountingTurn == t {
		t.plan.accountingTurn = nil
	}
	cleanup := s.unlockControlDeferred()
	t.release()
	if cleanup != nil {
		cleanup()
	}
}

// Called with control held. Release the outer sequence before executing any
// cleanup; a callback may itself admit or observe another accounting turn.
func unlockAdmissionAccounting(s *controlStore, p *probeAdmission) func() {
	var turn *admissionAccountingTurn
	if p != nil {
		turn = p.accountingTurn
		p.accountingTurn = nil
	}
	cleanup := s.unlockControlDeferred()
	return func() {
		if turn != nil {
			turn.release()
		}
		if cleanup != nil {
			cleanup()
		}
	}
}
func (a *probeAcquisitionAdapter) admitOwnedAccounted(seed *probeAcquisitionSeed, p *githubclient.AdmissionPreparation) (githubclient.AdmissionResult, error) {
	turn, err := a.beginAdmissionAccounting(seed)
	if err != nil {
		return githubclient.AdmissionResult{}, err
	}
	defer turn.close()
	return a.gate.AdmitOwned(seed.owner, p)
}
func (a *probeAcquisitionAdapter) admitReadyAccounted(seed *probeAcquisitionSeed, p *githubclient.OwnedVisibilityPermit) error {
	turn, err := a.beginAdmissionAccounting(seed)
	if err != nil {
		return err
	}
	defer turn.close()
	return a.gate.AdmitReady(seed.owner, p)
}
