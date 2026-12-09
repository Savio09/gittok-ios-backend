package walkthrough

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestControlAdmissionAliasRevocationFencesDelayedLookupAndAllowsFreshIdentity(t *testing.T) {
	for _, rename := range []bool{false, true} {
		name := "reused-slug"
		if rename {
			name = "same-id-rename"
		}
		t.Run(name, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			released := false
			defer func() {
				if !released {
					close(release)
				}
			}()
			var aliases atomic.Int32
			var private, fresh atomic.Bool
			client := probeRefReader{probeMetadataReader: func(ctx context.Context, _, slug string) (githubclient.Repo, error) {
				if slug == "repo" && private.Load() {
					return githubclient.Repo{}, githubclient.ErrNotFound
				}
				if slug == "alias-one" && aliases.Add(1) == 2 {
					close(entered)
					<-release
				}
				repo := metadataRepo()
				if fresh.Load() {
					if rename {
						repo.Name = "renamed"
					} else {
						repo.ID = 13
					}
				}
				return repo, nil
			}, resolve: func(context.Context, string, string, string) (string, error) { return strings.Repeat("a", 40), nil }}
			o, _ := offlineAdmissionCustom(t, nil, nil, client)
			r := o.runtime
			s := r.owner.store
			first := metadataIntent(t, r, 241, "alias-one")
			original, err := o.adapter.acquireAndAdmit(first)
			if err != nil {
				t.Fatal(err)
			}
			delayed := metadataIntent(t, r, 242, "alias-one")
			done := make(chan error, 1)
			go func() { _, err := o.adapter.acquireAndAdmit(delayed); done <- err }()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("alias lookup did not dispatch")
			}
			private.Store(true)
			if _, err := o.adapter.gate.Acquire(context.Background(), githubclient.VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "repo"}); err == nil {
				t.Fatal("private poll succeeded")
			}
			close(release)
			released = true
			if err := <-done; !errors.Is(err, githubclient.ErrVisibilitySuperseded) {
				t.Fatalf("delayed result crossed source fence: %v", err)
			}
			deadline := time.Now().Add(time.Second)
			for {
				s.mu.Lock()
				remaining := len(r.queues)
				s.unlockControl()
				if remaining == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("revoked owner did not drain")
				}
				time.Sleep(time.Millisecond)
			}
			private.Store(false)
			fresh.Store(true)
			later := time.Now().Add(3 * time.Minute)
			s.mu.Lock()
			r.now = func() time.Time { return later }
			s.unlockControl()
			next := metadataIntent(t, r, 243, "alias-one")
			got, err := o.adapter.acquireAndAdmit(next)
			if err != nil || got.kind != githubclient.AdmissionQueued {
				t.Fatalf("historical identity permanently denied fresh action: %v", err)
			}
			snapshot, err := s.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			for _, i := range snapshot.Intents {
				if i.ID == original.observation.intent.ID && i.State != "unavailable" {
					t.Fatal("fresh action resurrected revoked receipt")
				}
			}
			if rename && got.observation.intent.Identity.Name != "renamed" || !rename && got.observation.intent.Identity.RepoID != 13 {
				t.Fatal("fresh action lost verified identity")
			}
		})
	}
}
