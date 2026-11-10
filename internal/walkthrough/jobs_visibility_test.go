package walkthrough

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// Delay delivery after the real shared probe completes. A later request must
// start a fresh probe and can fence this already-issued publication permit.
type delayedVisibilityDelivery struct {
	visibilityChecker
	mu               sync.Mutex
	entered, release chan struct{}
}

func (d *delayedVisibilityDelivery) Acquire(ctx context.Context, id githubclient.VisibilityIdentity) (*githubclient.VisibilityPermit, error) {
	permit, err := d.visibilityChecker.Acquire(ctx, id)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	entered, release := d.entered, d.release
	d.entered = nil
	d.release = nil
	d.mu.Unlock()
	if entered != nil {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			permit.Close()
			return nil, ctx.Err()
		}
	}
	return permit, nil
}
func TestJobsVisibilityFailureFencesDifferentCallerReceipt(t *testing.T) {
	g := &visibilityGitHub{investigationFake: investigationFixture()}
	s, err := NewService(g, &jobRunner{}, admissionServiceConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a, b := callerContext("a"), callerContext("b")
	first, err := s.Start(a, "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	waitAdmissionTerminal(t, s, first.ID)
	second, err := s.Start(b, "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	waitAdmissionTerminal(t, s, second.ID)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	s.visibility = &delayedVisibilityDelivery{visibilityChecker: s.visibility, entered: entered, release: release}
	older := make(chan Job, 1)
	go func() { j, _ := s.Get(a, first.ID); older <- j }()
	<-entered
	g.mu.Lock()
	g.deny = true
	g.mu.Unlock()
	denied, err := s.Get(b, second.ID)
	if err != nil || denied.Preview != nil || denied.State != "unavailable" {
		t.Fatalf("newer private observation: %+v %v", denied, err)
	}
	s.mu.Lock()
	firstEpoch := s.records[first.ID].visibilityEpoch
	s.mu.Unlock()
	if firstEpoch == 0 {
		t.Fatal("permanent revocation did not invalidate the other receipt")
	}
	unblock()
	if result := <-older; result.Preview != nil || result.State != "unavailable" {
		t.Fatal("old public result crossed another receipt's revocation")
	}
}
func TestJobsTwentyReadyPollsShareProbeAndSequentialPollIsFresh(t *testing.T) {
	g := &visibilityGitHub{investigationFake: investigationFixture()}
	s, err := NewService(g, &jobRunner{}, admissionServiceConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	caller := callerContext("a")
	job, err := s.Start(caller, "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	waitAdmissionTerminal(t, s, job.ID)
	gate := s.visibility.(*githubclient.VisibilityGate)
	entered, release := make(chan struct{}), make(chan struct{})
	g.mu.Lock()
	g.entered = entered
	g.release = release
	g.mu.Unlock()
	results := make(chan Job, 20)
	for range 20 {
		go func() { j, _ := s.Get(caller, job.ID); results <- j }()
	}
	<-entered
	deadline := time.Now().Add(time.Second)
	for gate.Stats().Leases != 20 {
		if time.Now().After(deadline) {
			t.Fatal("ready polls did not join current probe")
		}
		runtime.Gosched()
	}
	close(release)
	for range 20 {
		result := <-results
		if result.Preview == nil || result.State != "ready" {
			t.Fatal("overlapping ready poll lost valid source")
		}
	}
	// A later private observation must be fetched; no completed result is cached.
	g.mu.Lock()
	g.deny = true
	g.mu.Unlock()
	result, err := s.Get(caller, job.ID)
	if err != nil || result.Preview != nil || result.State != "unavailable" {
		t.Fatal("sequential ready poll reused positive visibility")
	}
	if stats := gate.Stats(); stats.Active != 0 || stats.Leases != 0 || stats.Keys != 0 {
		t.Fatalf("publication retained gate state: %+v", stats)
	}
}

func TestJobsObservedRevocationClearsAllReceiptsAcrossPublicRecovery(t *testing.T) {
	assertRevocationClearsAllReceiptsAcrossPublicRecovery(t, nil)
}

func TestJobsNotFoundRevocationClearsAllReceiptsAcrossPublicRecovery(t *testing.T) {
	assertRevocationClearsAllReceiptsAcrossPublicRecovery(t, githubclient.ErrNotFound)
}

func assertRevocationClearsAllReceiptsAcrossPublicRecovery(t *testing.T, unavailable error) {
	t.Helper()
	g := &visibilityGitHub{investigationFake: investigationFixture()}
	cfg := admissionServiceConfig(t)
	s, err := NewService(g, &jobRunner{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a, b := callerContext("a"), callerContext("b")
	first, err := s.Start(a, "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	waitAdmissionTerminal(t, s, first.ID)
	second, err := s.Start(b, "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	waitAdmissionTerminal(t, s, second.ID)
	// Seed a separate repository receipt as the control for journal isolation.
	s.mu.Lock()
	other := *s.records[second.ID]
	other.ID = strings.Repeat("c", 32)
	other.Identity.RepoID++
	other.Identity.Name = "unrelated"
	other.executionPending, other.executionRunning = false, false
	other.session, other.admissionTarget = nil, ""
	s.records[other.ID] = &other
	persistErr := s.persistLocked()
	s.mu.Unlock()
	if persistErr != nil {
		t.Fatal(persistErr)
	}
	before := readVisibilityJournal(t, cfg.JournalPath)
	g.mu.Lock()
	g.deny = unavailable == nil
	g.repoErr = unavailable
	g.mu.Unlock()
	if result, err := s.Get(a, first.ID); err != nil || result.Preview != nil {
		t.Fatal("private observation exposed source", err)
	}
	// Inspect durable state before Close or startup can rewrite ready records.
	after := readVisibilityJournal(t, cfg.JournalPath)
	for _, id := range []string{first.ID, second.ID} {
		if record, ok := after[id]; !ok || record.State != "unavailable" {
			t.Fatalf("revocation was not durably written for receipt %s: %+v", id, record)
		}
	}
	if len(after) != len(before) || after[other.ID] != before[other.ID] || after[other.ID].State != "ready" {
		t.Fatal("revocation changed the unrelated repository's durable receipt")
	}
	g.mu.Lock()
	g.deny = false
	g.repoErr = nil
	g.mu.Unlock()
	if result, err := s.Get(b, second.ID); err != nil || result.State != "unavailable" || result.Preview != nil {
		t.Fatalf("another caller's old artifact resurrected: %s %v", result.State, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewService(g, &jobRunner{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if result, err := reopened.Get(b, second.ID); err != nil || result.State != "unavailable" || result.Preview != nil {
		t.Fatal("revocation did not persist for every receipt", err)
	}
	// This scripted fixture has no provider dispatch or unknown spending outcome.
	// A new explicit request may produce new content after fresh public checks.
	fresh, err := reopened.Start(b, "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.ID == second.ID {
		t.Fatal("explicit request reused revoked receipt")
	}
	waitAdmissionTerminal(t, reopened, fresh.ID)
	if result, err := reopened.Get(b, fresh.ID); err != nil || result.Preview == nil {
		t.Fatal("fresh public content unavailable", err)
	}
	if old, err := reopened.Get(b, second.ID); err != nil || old.Preview != nil || old.State != "unavailable" {
		t.Fatal("fresh generation resurrected old artifact", err)
	}
}

type revocationBlockingRunner struct {
	calls                      atomic.Int32
	base                       jobRunner
	entered, canceled, release chan struct{}
}

func (r *revocationBlockingRunner) Run(ctx context.Context, id string, inv *Investigation, stage func(string)) (Accepted, error) {
	if r.calls.Add(1) == 2 {
		close(r.entered)
		<-ctx.Done()
		close(r.canceled)
		<-r.release
		return Accepted{}, ctx.Err()
	}
	return r.base.Run(ctx, id, inv, stage)
}
func TestJobsRevocationRetainsRunningAndQueuedSlotsUntilExit(t *testing.T) {
	g := &visibilityGitHub{investigationFake: investigationFixture()}
	cfg := admissionServiceConfig(t)
	cfg.AdmissionLimits.ActivePerCaller = 1
	runner := &revocationBlockingRunner{entered: make(chan struct{}), canceled: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	release := func() { once.Do(func() { close(runner.release) }) }
	defer release()
	s, err := NewService(g, runner, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	defer release()
	a, b, c := callerContext("a"), callerContext("b"), callerContext("c")
	ready, err := s.Start(a, "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	waitAdmissionTerminal(t, s, ready.ID)
	running, err := s.Start(b, "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	<-runner.entered
	queued, err := s.Start(c, "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	g.deny = true
	g.mu.Unlock()
	if result, err := s.Get(a, ready.ID); err != nil || result.Preview != nil {
		t.Fatal("revocation did not withhold source", err)
	}
	select {
	case <-runner.canceled:
	case <-time.After(time.Second):
		t.Fatal("revocation did not cancel active work")
	}
	s.mu.Lock()
	target := s.admission.targets[canonicalAdmissionTarget(12)]
	held := target != nil && target.inFlight == 2 && s.records[running.ID].executionRunning && s.records[queued.ID].executionPending
	s.mu.Unlock()
	if !held {
		t.Fatal("revocation released reservations before worker exit/queue skip")
	}
	if _, err := s.Start(b, "owner", "project"); !errors.Is(err, ErrAdmissionLimited) {
		t.Fatalf("still-running caller slot was recycled: %v", err)
	}
	release()
	deadline := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		target := s.admission.targets[canonicalAdmissionTarget(12)]
		done := target == nil && !holdsExecution(s.records[running.ID]) && !holdsExecution(s.records[queued.ID])
		s.mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker exit/queue skip leaked target reservations")
		}
		runtime.Gosched()
	}
	if runner.calls.Load() != 2 {
		t.Fatal("revoked queued job dispatched")
	}
}

func readVisibilityJournal(t *testing.T, path string) map[string]journalRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot journalSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatal(err)
	}
	records := make(map[string]journalRecord, len(snapshot.Records))
	for _, record := range snapshot.Records {
		records[record.ID] = record
	}
	return records
}

func TestJobsRevocationPersistenceFailureBreaksServiceAndFencesOldPreview(t *testing.T) {
	g := &visibilityGitHub{investigationFake: investigationFixture()}
	s, err := NewService(g, &jobRunner{}, admissionServiceConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a, b := callerContext("a"), callerContext("b")
	first, err := s.Start(a, "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	waitAdmissionTerminal(t, s, first.ID)
	second, err := s.Start(b, "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	waitAdmissionTerminal(t, s, second.ID)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	s.visibility = &delayedVisibilityDelivery{visibilityChecker: s.visibility, entered: entered, release: release}
	older := make(chan Job, 1)
	go func() { job, _ := s.Get(a, first.ID); older <- job }()
	<-entered
	// Force the revocation control write to fail at actual filesystem I/O.
	s.mu.Lock()
	s.journal.path = filepath.Join(t.TempDir(), "missing", "jobs.json")
	s.mu.Unlock()
	g.mu.Lock()
	g.deny = true
	g.mu.Unlock()
	if result, err := s.Get(b, second.ID); !errors.Is(err, ErrJobUnavailable) || result.Preview != nil {
		t.Fatal("failed durable revocation did not fail closed", err)
	}
	s.mu.Lock()
	broken := s.broken
	s.mu.Unlock()
	if !broken {
		t.Fatal("failed revocation write did not break service")
	}
	unblock()
	if result := <-older; result.Preview != nil {
		t.Fatal("old permit published after persistence failure")
	}
	if result, err := s.Get(a, first.ID); !errors.Is(err, ErrJobUnavailable) || result.Preview != nil {
		t.Fatal("broken service authorized another read", err)
	}
}
