package walkthrough

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type admissionGitHub struct {
	*investigationFake
	phase              string
	entered            chan struct{}
	release            chan struct{}
	ignoreCancellation bool
}

func (g *admissionGitHub) wait(ctx context.Context) error {
	close(g.entered)
	if g.ignoreCancellation {
		<-g.release
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-g.release:
		return nil
	}
}

func (g *admissionGitHub) GetRepo(ctx context.Context, owner, name string) (githubclient.Repo, error) {
	if g.phase == "metadata" {
		if err := g.wait(ctx); err != nil {
			return githubclient.Repo{}, err
		}
	}
	return g.investigationFake.GetRepo(ctx, owner, name)
}

func (g *admissionGitHub) ResolveRef(ctx context.Context, owner, name, ref string) (string, error) {
	if g.phase == "ref" {
		if err := g.wait(ctx); err != nil {
			return "", err
		}
	}
	return strings.Repeat("a", 40), nil
}

func TestJobAdmissionCancellationStopsProbeWithoutCreatingWork(t *testing.T) {
	for _, phase := range []string{"metadata", "ref"} {
		for _, lateSuccess := range []bool{false, true} {
			name := phase + "/cancellable"
			if lateSuccess {
				name = phase + "/late-success"
			}
			t.Run(name, func(t *testing.T) {
				g := &admissionGitHub{investigationFake: investigationFixture(), phase: phase, entered: make(chan struct{}), release: make(chan struct{}), ignoreCancellation: lateSuccess}
				runner := &jobRunner{}
				s, err := NewService(g, runner, jobConfig(t))
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				result := make(chan error, 1)
				go func() { _, err := s.Start(ctx, "owner", "project"); result <- err }()
				<-g.entered
				cancel()
				if lateSuccess {
					close(g.release)
				}
				select {
				case err := <-result:
					if !errors.Is(err, context.Canceled) {
						t.Errorf("abandoned admission returned %v, want context.Canceled", err)
					}
				case <-time.After(time.Second):
					close(g.release)
					<-result
					t.Error("caller cancellation did not stop the in-flight identity probe")
				}
				// Close also waits for any incorrectly admitted worker before observing it.
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				s.mu.Lock()
				records, pending := len(s.records), s.pending
				s.mu.Unlock()
				runner.mu.Lock()
				calls := runner.calls
				runner.mu.Unlock()
				if records != 0 || pending != 0 || calls != 0 {
					t.Errorf("abandoned admission retained work: receipts=%d pending=%d runner_calls=%d", records, pending, calls)
				}
			})
		}
	}
}

func TestJobAdmissionKeepsAcceptedWorkAfterCallerDisconnect(t *testing.T) {
	runner := &jobRunner{entered: make(chan struct{}, 1), release: make(chan struct{})}
	s, err := NewService(investigationFixture(), runner, jobConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	job, err := s.Start(ctx, "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	<-runner.entered
	cancel()
	close(runner.release)
	if done := waitJob(t, s, job.ID); done.State != "ready" || done.Preview == nil {
		t.Fatalf("disconnect destroyed admitted work: %+v", done)
	}
}

func TestJobAdmissionProbeStopsWhenServiceCloses(t *testing.T) {
	g := &admissionGitHub{investigationFake: investigationFixture(), phase: "metadata", entered: make(chan struct{}), release: make(chan struct{})}
	s, err := NewService(g, &jobRunner{}, jobConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	result := make(chan error, 1)
	go func() { _, err := s.Start(context.Background(), "owner", "project"); result <- err }()
	<-g.entered
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("closed service admitted a job")
		}
	case <-time.After(time.Second):
		close(g.release)
		<-result
		t.Fatal("service close did not cancel its identity probe")
	}
}
