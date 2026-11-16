package githubclient

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestVisibilityPollDrainIncludesPostUnlockRevocationCleanup(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	g, err := NewOwnedVisibilityGate(context.Background(), visibilityReaderFunc(func(context.Context, string, string) (Repo, error) {
		repo := publicVisibilityRepo()
		repo.Public = false
		return repo, nil
	}), DefaultVisibilityLimits(), func([]int64) (func(), error) {
		return func() { close(entered); <-release }, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	callerDone := make(chan struct{})
	go func() {
		permit, _ := g.Acquire(context.Background(), visibilityExpected())
		if permit != nil {
			permit.Close()
		}
		close(callerDone)
	}()
	<-entered
	if got := g.Stats().Active; got != 0 {
		t.Fatalf("expected physical poll counter already zero, got %d", got)
	}
	drained := make(chan struct{})
	go func() { g.WaitPolls(); close(drained) }()
	select {
	case <-drained:
		t.Fatal("zero Active released poll before callback returned")
	case <-time.After(30 * time.Millisecond):
	}
	unblock()
	select {
	case <-drained:
	case <-time.After(time.Second):
		t.Fatal("actual callback return did not drain poll")
	}
	<-callerDone
}
