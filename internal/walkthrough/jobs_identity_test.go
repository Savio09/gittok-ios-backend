package walkthrough

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/auth"
)

func callerContext(id string) context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{ID: id, Kind: "session"})
}

func TestOwnedJobRejectsAnonymousBeforeUpstream(t *testing.T) {
	g := investigationFixture()
	cfg := jobConfig(t)
	cfg.RequireIdentity = true
	s, err := NewService(g, &jobRunner{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.Start(context.Background(), "owner", "project"); !errors.Is(err, ErrJobUnavailable) {
		t.Fatalf("anonymous start: %v", err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.metadata != 0 {
		t.Fatalf("anonymous admission made %d probes", g.metadata)
	}
}

func TestOwnedJobReceiptsIsolateCallersAndSurviveRestart(t *testing.T) {
	g := investigationFixture()
	cfg := jobConfig(t)
	cfg.RequireIdentity = true
	runner := &jobRunner{entered: make(chan struct{}, 1), release: make(chan struct{})}
	s, err := NewService(g, runner, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a, b := callerContext("clerk:alice"), callerContext("clerk:bob")
	first, err := s.Start(a, "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	<-runner.entered
	for _, ctx := range []context.Context{b, context.Background()} {
		g.mu.Lock()
		before := g.metadata
		g.mu.Unlock()
		if _, err := s.Get(ctx, first.ID); !errors.Is(err, ErrJobUnavailable) {
			t.Fatalf("other caller read receipt: %v", err)
		}
		g.mu.Lock()
		after := g.metadata
		g.mu.Unlock()
		if before != after {
			t.Fatal("unauthorized poll reached provider")
		}
	}
	duplicate, err := s.Start(a, "owner", "project")
	if err != nil || duplicate.ID != first.ID {
		t.Fatalf("same caller lost coalescing: %+v %v", duplicate, err)
	}
	second, err := s.Start(b, "owner", "project")
	if err != nil || second.ID == first.ID {
		t.Fatalf("cross-account receipt coalesced: %+v %v", second, err)
	}
	close(runner.release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		j, err := s.Get(a, first.ID)
		if err != nil {
			t.Fatal(err)
		}
		if j.State == "ready" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job never ready")
		}
		time.Sleep(time.Millisecond)
	}
	g.mu.Lock()
	before := g.metadata
	g.mu.Unlock()
	if _, err := s.Get(b, first.ID); !errors.Is(err, ErrJobUnavailable) {
		t.Fatal("other caller read accepted content")
	}
	g.mu.Lock()
	after := g.metadata
	g.mu.Unlock()
	if before != after {
		t.Fatal("other caller triggered visibility probe")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewService(g, &jobRunner{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := reopened.Get(a, first.ID); err != nil {
		t.Fatalf("owner lost receipt after restart: %v", err)
	}
	if _, err := reopened.Get(b, first.ID); !errors.Is(err, ErrJobUnavailable) {
		t.Fatal("ownership lost on restart")
	}
}

func TestOwnedServiceDoesNotClaimLegacyOwnerlessReceipt(t *testing.T) {
	cfg := jobConfig(t)
	g := investigationFixture()
	legacy, err := NewService(g, &jobRunner{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	job, err := legacy.Start(context.Background(), "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	// Exercise the actual old schema, not only a v2 ownerless record.
	raw, err := os.ReadFile(cfg.JournalPath)
	if err != nil {
		t.Fatal(err)
	}
	var old journalSnapshot
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	old.Version = 1
	raw, err = json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(cfg.JournalPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg.RequireIdentity = true
	s, err := NewService(g, &jobRunner{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Get(callerContext("clerk:alice"), job.ID); !errors.Is(err, ErrJobUnavailable) {
		t.Fatal("first reader claimed ownerless historical receipt")
	}
}
