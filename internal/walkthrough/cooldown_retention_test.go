package walkthrough

import (
	"errors"
	"testing"
	"time"
)

func waitAdmissionTerminal(t *testing.T, s *Service, id string) Job {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		r := s.records[id]
		var job Job
		if r != nil {
			job = r.Job
		}
		s.mu.Unlock()
		if r == nil {
			t.Fatal("receipt disappeared before terminal observation")
		}
		if !activeState(job.State) {
			return job
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not terminate")
		}
		time.Sleep(time.Millisecond)
	}
}
func TestCooldownUsesCanonicalRepositoryAcrossQueuedAliases(t *testing.T) {
	g := investigationFixture()
	runner := &queuedFailureRunner{entered: make(chan struct{}), release: make(chan struct{})}
	cfg := admissionServiceConfig(t)
	s, err := NewService(g, runner, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	first, err := s.Start(callerContext("a"), "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	<-runner.entered
	second, err := s.Start(callerContext("b"), "owner", "old-project")
	if err != nil {
		t.Fatal(err)
	}
	close(runner.release)
	waitAdmissionTerminal(t, s, first.ID)
	if job := waitAdmissionTerminal(t, s, second.ID); job.State != "cancelled" {
		t.Fatalf("alias dispatched after same repository failed: %s", job.State)
	}
	if runner.calls.Load() != 1 {
		t.Fatal("alias dispatched duplicate provider work")
	}
	if _, err := s.Start(callerContext("c"), "owner", "another-alias"); !errors.Is(err, ErrAdmissionLimited) {
		t.Fatalf("fresh alias bypassed verified cooldown: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewService(g, failedAdmissionRunner{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := reopened.Start(callerContext("d"), "owner", "old-project"); !errors.Is(err, ErrAdmissionLimited) {
		t.Fatalf("alias bypassed cooldown after restart: %v", err)
	}
	reopened.mu.Lock()
	defer reopened.mu.Unlock()
	expected := reopened.records[first.ID].Completed.Add(cfg.AdmissionLimits.FailureCooldown)
	actual := reopened.admission.targets[canonicalAdmissionTarget(reopened.records[first.ID].Identity.RepoID)].coolUntil
	if !actual.Equal(expected) {
		t.Fatal("queued cancellation or restart extended original cooldown")
	}
}
func TestCooldownFailureReceiptSurvivesCapacityExpiryAndRestart(t *testing.T) {
	for _, ttl := range []time.Duration{time.Minute, time.Nanosecond} {
		t.Run(ttl.String(), func(t *testing.T) {
			cfg := admissionServiceConfig(t)
			cfg.MaxJobs = 1
			cfg.TTL = ttl
			g := distinctRepoGitHub{investigationFixture()}
			s, err := NewService(g, failedAdmissionRunner{}, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			first, err := s.Start(callerContext("a"), "owner", "project")
			if err != nil {
				t.Fatal(err)
			}
			waitAdmissionTerminal(t, s, first.ID)
			if _, err := s.Get(callerContext("a"), first.ID); err != nil {
				t.Fatalf("TTL erased unexpired failure: %v", err)
			}
			g.mu.Lock()
			before := g.metadata
			g.mu.Unlock()
			if _, err := s.Start(callerContext("b"), "other", "project"); !errors.Is(err, ErrJobsBusy) {
				t.Fatalf("live failure tombstone evicted: %v", err)
			}
			g.mu.Lock()
			after := g.metadata
			g.mu.Unlock()
			if before != after {
				t.Fatal("retained-history capacity did not reject before probe")
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := NewService(g, failedAdmissionRunner{}, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if _, err := reopened.Start(callerContext("c"), "owner", "project"); !errors.Is(err, ErrJobsBusy) && !errors.Is(err, ErrAdmissionLimited) {
				t.Fatalf("restart bypassed unexpired failure: %v", err)
			}
			if _, err := reopened.Get(callerContext("a"), first.ID); err != nil {
				t.Fatal("failure receipt lost across restart", err)
			}
			reopened.mu.Lock()
			later := time.Now().Add(cfg.AdmissionLimits.FailureCooldown + time.Second)
			reopened.admission.now = func() time.Time { return later }
			reopened.mu.Unlock()
			if _, err := reopened.Start(callerContext("d"), "other", "project"); err != nil {
				t.Fatalf("expired cooldown did not release capacity: %v", err)
			}
		})
	}
}
