package walkthrough

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func testAdmission(t *testing.T) (*admissionPolicy, *time.Time) {
	t.Helper()
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	p, err := newAdmissionPolicy(DefaultAdmissionLimits())
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return now }
	return p, &now
}
func TestAdmissionSlidingWindowChargesAttemptsAndRecovers(t *testing.T) {
	p, now := testAdmission(t)
	for i := range 4 {
		target := fmt.Sprint(i)
		if err := p.acquire("a", target, 0, 0, 8); err != nil {
			t.Fatal(err)
		}
		p.release("a", target, false, false)
	}
	if err := p.acquire("a", "new", 0, 0, 8); !errors.Is(err, ErrAdmissionLimited) {
		t.Fatalf("caller burst accepted: %v", err)
	}
	if err := p.acquire("b", "new", 0, 0, 8); err != nil {
		t.Fatalf("other caller starved: %v", err)
	}
	p.release("b", "new", false, false)
	*now = now.Add(time.Minute)
	if err := p.acquire("a", "new", 0, 0, 8); err != nil {
		t.Fatalf("window did not recover: %v", err)
	}
}
func TestAdmissionGlobalRateAndActiveBounds(t *testing.T) {
	p, _ := testAdmission(t)
	for i := range 20 {
		caller := fmt.Sprint(i)
		if err := p.acquire(caller, caller, 0, 0, 8); err != nil {
			t.Fatal(err)
		}
		p.release(caller, caller, false, false)
	}
	if err := p.acquire("another", "target", 0, 0, 8); !errors.Is(err, ErrAdmissionLimited) {
		t.Fatalf("global burst accepted: %v", err)
	}
	p, _ = testAdmission(t)
	if err := p.acquire("a", "target", 1, 1, 8); err != nil {
		t.Fatal(err)
	}
	if err := p.acquire("a", "other", 1, 1, 8); !errors.Is(err, ErrAdmissionLimited) {
		t.Fatalf("pending not included: %v", err)
	}
	if err := p.acquire("b", "target", 0, 7, 8); !errors.Is(err, ErrJobsBusy) {
		t.Fatalf("global pending not included: %v", err)
	}
	p.release("a", "target", false, false)
	if err := p.acquire("a", "target", 1, 1, 8); err != nil {
		t.Fatalf("cancelled slot retained: %v", err)
	}
}
func TestAdmissionCooldownAndCardinalityFailClosed(t *testing.T) {
	p, now := testAdmission(t)
	p.limits.MaxTracked = 2
	for _, target := range []string{"one", "two"} {
		if err := p.acquire("a", target, 0, 0, 8); err != nil {
			t.Fatal(err)
		}
		p.release("a", target, true, false)
	}
	if err := p.acquire("b", "one", 0, 0, 8); !errors.Is(err, ErrAdmissionLimited) {
		t.Fatal("failed target retry accepted")
	}
	if err := p.acquire("b", "three", 0, 0, 8); !errors.Is(err, ErrJobsBusy) {
		t.Fatal("unbounded target table")
	}
	if len(p.targets) != 2 {
		t.Fatal("target cardinality exceeded")
	}
	*now = now.Add(2 * time.Minute)
	if err := p.acquire("b", "three", 0, 0, 8); err != nil {
		t.Fatalf("expired targets did not recover: %v", err)
	}
	p.release("b", "three", false, false)
	if len(p.targets) != 0 || len(p.callers) != 1 {
		t.Fatal("expired policy entries retained")
	}
}
func TestAdmissionRetainsTargetReservationThroughExecution(t *testing.T) {
	p, _ := testAdmission(t)
	p.limits.MaxTracked = 1
	if err := p.acquire("a", "target", 0, 0, 8); err != nil {
		t.Fatal(err)
	}
	p.release("a", "target", false, true)
	if err := p.acquire("a", "other", 1, 1, 8); !errors.Is(err, ErrJobsBusy) {
		t.Fatal("active target reservation lost")
	}
	p.finish("target", true)
	if err := p.acquire("a", "target", 0, 0, 8); !errors.Is(err, ErrAdmissionLimited) {
		t.Fatal("worker failure did not cool down")
	}
}
func TestAdmissionInvalidLimits(t *testing.T) {
	for _, limits := range []AdmissionLimits{{}, {CallerStarts: 1}, {CallerStarts: -1, GlobalStarts: 20, ActivePerCaller: 2, MaxTracked: 1024, Window: time.Minute, FailureCooldown: time.Minute}} {
		if _, err := newAdmissionPolicy(limits); err == nil {
			t.Fatal("invalid limits accepted")
		}
	}
}

func TestAdmissionCallerCardinalityAndLargeIdentityStorm(t *testing.T) {
	p, now := testAdmission(t)
	p.limits.MaxTracked = 2
	for _, caller := range []string{"a", "b"} {
		if err := p.acquire(caller, "target", 0, 0, 8); err != nil {
			t.Fatal(err)
		}
		p.release(caller, "target", false, false)
	}
	for i := range 1000 {
		if err := p.acquire(fmt.Sprint(i), "target", 0, 0, 8); !errors.Is(err, ErrJobsBusy) {
			t.Fatalf("identity table exceeded: %v", err)
		}
	}
	if len(p.callers) != 2 || len(p.targets) != 0 || len(p.starts) != 2 {
		t.Fatal("rejected storm mutated charged state")
	}
	*now = now.Add(time.Minute)
	if err := p.acquire("new", "target", 0, 0, 8); err != nil {
		t.Fatal("expired identity table did not recover", err)
	}
}

func TestAdmissionQueuedCancellationPreservesOriginalCooldown(t *testing.T) {
	p, now := testAdmission(t)
	for _, caller := range []string{"a", "b"} {
		if err := p.acquire(caller, "target", 0, 0, 8); err != nil {
			t.Fatal(err)
		}
		p.release(caller, "target", false, true)
	}
	p.finish("target", true)
	original := p.targets["target"].coolUntil
	*now = now.Add(30 * time.Second)
	if !p.coolingDown("target") {
		t.Fatal("queued target lost failure cooldown")
	}
	p.finish("target", false)
	if !p.targets["target"].coolUntil.Equal(original) || p.targets["target"].inFlight != 0 {
		t.Fatal("queued cancellation extended cooldown or leaked reservation")
	}
}

func TestAdmissionCanonicalPromotionPreservesBoundedReservations(t *testing.T) {
	p, _ := testAdmission(t)
	p.limits.MaxTracked = 1
	for _, caller := range []string{"a", "a"} {
		if err := p.acquire(caller, "owner/old", 0, 0, 8); err != nil {
			t.Fatal(err)
		}
	}
	canonical := canonicalAdmissionTarget(12)
	if err := p.promoteTarget("owner/old", canonical); !errors.Is(err, ErrJobsBusy) {
		t.Fatal("promotion exceeded table capacity")
	}
	if len(p.targets) != 1 || p.targets["owner/old"].inFlight != 2 {
		t.Fatal("denied promotion consumed reservation")
	}
	p.release("a", "owner/old", false, false)
	if err := p.promoteTarget("owner/old", canonical); err != nil {
		t.Fatal("single reservation could not transfer", err)
	}
	p.release("a", canonical, false, true)
	if len(p.targets) != 1 || p.targets["owner/old"] != nil || p.targets[canonical].inFlight != 1 {
		t.Fatal("canonical transfer leaked or lost reservation")
	}
	p.finish(canonical, true)
	if err := p.checkCooldown(canonical); !errors.Is(err, ErrAdmissionLimited) {
		t.Fatal("canonical failure cooldown lost")
	}
}
