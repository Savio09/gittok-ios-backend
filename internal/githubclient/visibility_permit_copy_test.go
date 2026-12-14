package githubclient_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type permitCopyReader struct{}

func (permitCopyReader) GetRepo(context.Context, string, string) (githubclient.Repo, error) {
	return githubclient.Repo{ID: 12, Owner: "owner", Name: "project", Public: true}, nil
}

func TestVisibilityPublicPermitCopyCannotPublishTwice(t *testing.T) {
	g, err := githubclient.NewVisibilityGate(context.Background(), permitCopyReader{}, githubclient.DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	permit, err := g.Acquire(context.Background(), githubclient.VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "project"})
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Close()
	copied := *permit
	calls := 0
	if err := permit.Publish(func() error { calls++; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := copied.Publish(func() error { calls++; return nil }); err == nil {
		t.Fatalf("copied permit authorized duplicate publication: callbacks=%d", calls)
	}
}

func TestVisibilityPublicPermitCopyCannotReleaseLeaseTwice(t *testing.T) {
	g, err := githubclient.NewVisibilityGate(context.Background(), permitCopyReader{}, githubclient.DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	permit, err := g.Acquire(context.Background(), githubclient.VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "project"})
	if err != nil {
		t.Fatal(err)
	}
	copied := *permit
	permit.Close()
	if err := copied.Publish(func() error { t.Fatal("closed lease published through its copy"); return nil }); err == nil {
		t.Fatal("copied permit survived original Close")
	}
	copied.Close()
	if s := g.Stats(); s != (githubclient.VisibilityStats{}) {
		t.Fatalf("copied permit released one lease twice: %+v", s)
	}
}

func TestVisibilityPublicPermitNilAndZeroRefuseSafely(t *testing.T) {
	for _, permit := range []*githubclient.VisibilityPermit{nil, {}} {
		if err := permit.Publish(func() error { t.Fatal("empty permit published"); return nil }); !errors.Is(err, githubclient.ErrVisibilitySuperseded) {
			t.Fatalf("empty permit outcome: %v", err)
		}
		permit.Close()
		permit.Close()
	}
}

func TestVisibilityPublicPermitConcurrentCopiesShareOneLease(t *testing.T) {
	g, err := githubclient.NewVisibilityGate(context.Background(), permitCopyReader{}, githubclient.DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	permit, err := g.Acquire(context.Background(), githubclient.VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "project"})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var workers sync.WaitGroup
	for range 20 {
		copied := *permit
		workers.Add(1)
		go func() {
			defer workers.Done()
			err := copied.Publish(func() error { calls.Add(1); return nil })
			if err != nil && !errors.Is(err, githubclient.ErrVisibilitySuperseded) {
				t.Errorf("copied publish: %v", err)
			}
			copied.Close()
		}()
	}
	workers.Wait()
	permit.Close()
	if calls.Load() != 1 {
		t.Fatalf("copies published %d times", calls.Load())
	}
	if stats := g.Stats(); stats != (githubclient.VisibilityStats{}) {
		t.Fatalf("copies retained or over-released lease: %+v", stats)
	}
}

func TestVisibilityPublicPermitFailedCallbackConsumesEveryCopy(t *testing.T) {
	g, err := githubclient.NewVisibilityGate(context.Background(), permitCopyReader{}, githubclient.DefaultVisibilityLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	permit, err := g.Acquire(context.Background(), githubclient.VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "project"})
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Close()
	copied := *permit
	failure := errors.New("publication failed")
	if err := permit.Publish(func() error { return failure }); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if err := copied.Publish(func() error { t.Fatal("failed publication was retried through a copy"); return nil }); !errors.Is(err, githubclient.ErrVisibilitySuperseded) {
		t.Fatal(err)
	}
}
