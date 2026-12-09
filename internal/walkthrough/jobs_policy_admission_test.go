package walkthrough

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"testing"
	"time"
)

func admissionServiceConfig(t *testing.T) ServiceConfig {
	cfg := jobConfig(t)
	cfg.RequireIdentity = true
	cfg.AdmissionLimits = DefaultAdmissionLimits()
	return cfg
}
func TestServiceLimitsActiveCallerBeforeProbesAndAllowsOtherCaller(t *testing.T) {
	g := investigationFixture()
	runner := &jobRunner{entered: make(chan struct{}, 1), release: make(chan struct{})}
	cfg := admissionServiceConfig(t)
	cfg.AdmissionLimits.ActivePerCaller = 1
	s, err := NewService(g, runner, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Start(callerContext("a"), "owner", "project"); err != nil {
		t.Fatal(err)
	}
	<-runner.entered
	g.mu.Lock()
	before := g.metadata
	g.mu.Unlock()
	if _, err := s.Start(callerContext("a"), "owner", "project"); !errors.Is(err, ErrAdmissionLimited) {
		t.Fatal("active cap not enforced", err)
	}
	g.mu.Lock()
	after := g.metadata
	g.mu.Unlock()
	if after != before {
		t.Fatal("rejected caller reached provider")
	}
	if _, err := s.Start(callerContext("b"), "owner", "project"); err != nil {
		t.Fatal("other caller blocked", err)
	}
	close(runner.release)
}
func TestServiceFailedProbeCooldownAndHTTPRetryHint(t *testing.T) {
	g := investigationFixture()
	g.repo.Public = false
	s, err := NewService(g, &jobRunner{}, admissionServiceConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Start(callerContext("a"), "owner", "project"); err == nil {
		t.Fatal("private probe accepted")
	}
	g.mu.Lock()
	before := g.metadata
	g.mu.Unlock()
	mux := http.NewServeMux()
	mux.Handle("POST /v1/repos/{owner}/{name}/walkthrough", s.Handler())
	req := httptest.NewRequest("POST", "/v1/repos/OWNER/PROJECT/walkthrough", nil).WithContext(callerContext("b"))
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, req)
	retry, parseErr := strconv.Atoi(response.Header().Get("Retry-After"))
	if response.Code != 429 || parseErr != nil || retry < 1 || retry > 120 || !strings.Contains(response.Body.String(), `"error"`) || !strings.Contains(response.Body.String(), `"code":"target_cooldown"`) {
		t.Fatalf("%d %s", response.Code, response.Body.String())
	}
	g.mu.Lock()
	after := g.metadata
	g.mu.Unlock()
	if after != before {
		t.Fatal("cooldown reached provider")
	}
}

type failedAdmissionRunner struct{}

func (failedAdmissionRunner) Run(context.Context, string, *Investigation, func(string)) (Accepted, error) {
	return Accepted{}, ErrProviderUnavailable
}
func TestServiceRestoresFailedExecutionCooldown(t *testing.T) {
	cfg := admissionServiceConfig(t)
	g := investigationFixture()
	s, err := NewService(g, failedAdmissionRunner{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	job, err := s.Start(callerContext("a"), "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		state := s.records[job.ID].State
		s.mu.Unlock()
		if state == "failed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not fail")
		}
		time.Sleep(time.Millisecond)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewService(g, failedAdmissionRunner{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	g.mu.Lock()
	before := g.metadata
	g.mu.Unlock()
	if _, err := reopened.Start(callerContext("b"), "owner", "project"); !errors.Is(err, ErrAdmissionLimited) {
		t.Fatalf("restart erased failed target cooldown: %v", err)
	}
	g.mu.Lock()
	after := g.metadata
	g.mu.Unlock()
	if before != after {
		t.Fatal("restored cooldown reached provider")
	}
}

type admissionBlockedGitHub struct {
	*investigationFake
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (g *admissionBlockedGitHub) GetRepo(ctx context.Context, owner, name string) (githubclient.Repo, error) {
	g.calls.Add(1)
	select {
	case g.entered <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return githubclient.Repo{}, ctx.Err()
	case <-g.release:
		return g.investigationFake.GetRepo(ctx, owner, name)
	}
}
func TestServicePendingCancellationReleasesCallerSlot(t *testing.T) {
	g := &admissionBlockedGitHub{investigationFake: investigationFixture(), entered: make(chan struct{}, 2), release: make(chan struct{})}
	cfg := admissionServiceConfig(t)
	cfg.AdmissionLimits.ActivePerCaller = 1
	s, err := NewService(g, &jobRunner{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithCancel(callerContext("a"))
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := s.Start(ctx, "owner", "project"); done <- err }()
	<-g.entered
	if _, err := s.Start(callerContext("a"), "owner", "project"); !errors.Is(err, ErrAdmissionLimited) {
		t.Fatalf("pending probe not counted: %v", err)
	}
	if g.calls.Load() != 1 {
		t.Fatal("denied request reached upstream")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled probe accepted")
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled probe blocked")
	}
	close(g.release)
	if _, err := s.Start(callerContext("a"), "owner", "project"); err != nil {
		t.Fatalf("cancelled caller retained slot or cooled target: %v", err)
	}
}
func TestServiceGlobalCapacityReturns503BeforeProbe(t *testing.T) {
	g := investigationFixture()
	runner := &jobRunner{entered: make(chan struct{}, 1), release: make(chan struct{})}
	cfg := admissionServiceConfig(t)
	cfg.MaxJobs = 1
	s, err := NewService(g, runner, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Start(callerContext("a"), "owner", "project"); err != nil {
		t.Fatal(err)
	}
	<-runner.entered
	g.mu.Lock()
	before := g.metadata
	g.mu.Unlock()
	mux := http.NewServeMux()
	mux.Handle("POST /v1/repos/{owner}/{name}/walkthrough", s.Handler())
	request := httptest.NewRequest("POST", "/v1/repos/owner/project/walkthrough", nil).WithContext(callerContext("b"))
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != 503 || response.Header().Get("Retry-After") == "" || !strings.Contains(response.Body.String(), `"code":"admission_capacity"`) {
		t.Fatalf("%d %s", response.Code, response.Body.String())
	}
	g.mu.Lock()
	after := g.metadata
	g.mu.Unlock()
	if before != after {
		t.Fatal("full queue reached provider")
	}
	close(runner.release)
}

type queuedFailureRunner struct {
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (r *queuedFailureRunner) Run(ctx context.Context, _ string, _ *Investigation, _ func(string)) (Accepted, error) {
	if r.calls.Add(1) == 1 {
		close(r.entered)
		select {
		case <-r.release:
		case <-ctx.Done():
			return Accepted{}, ctx.Err()
		}
	}
	return Accepted{}, ErrProviderUnavailable
}
func TestQueuedJobDoesNotDispatchAfterTargetFailure(t *testing.T) {
	g := investigationFixture()
	runner := &queuedFailureRunner{entered: make(chan struct{}), release: make(chan struct{})}
	s, err := NewService(g, runner, admissionServiceConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	first, err := s.Start(callerContext("a"), "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	<-runner.entered
	second, err := s.Start(callerContext("b"), "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	close(runner.release)
	deadline := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		state := s.records[second.ID].State
		s.mu.Unlock()
		if !activeState(state) {
			if state != "cancelled" {
				t.Fatalf("queued target state %s, wanted cancelled", state)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("queued target did not terminate")
		}
		time.Sleep(time.Millisecond)
	}
	if runner.calls.Load() != 1 {
		t.Fatal("failed target dispatched a second provider call")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	failureTime := s.records[first.ID].Completed
	cooldown := s.admission.targets[canonicalAdmissionTarget(s.records[first.ID].Identity.RepoID)].coolUntil
	if cooldown.Sub(failureTime) > s.admission.limits.FailureCooldown+time.Second {
		t.Fatal("queued cancellation extended cooldown")
	}
	if s.admission.targets[canonicalAdmissionTarget(s.records[first.ID].Identity.RepoID)].inFlight != 0 {
		t.Fatal("queued cancellation retained target reservation")
	}
}
