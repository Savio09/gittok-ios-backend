package walkthrough

import (
	"context"
	"fmt"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestProbeRefRejectsRawCanonicalUnicodeBeforeResolve(t *testing.T) {
	for _, field := range []string{"owner", "name"} {
		t.Run(field, func(t *testing.T) {
			r, _ := revocationRuntimeFixture(t)
			h := metadataIntent(t, r, 110, "unknown-alias")
			refCalls := 0
			client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) {
				repo := metadataRepo()
				repo.ID = 12
				if field == "owner" {
					repo.Owner = "Keeper"
				} else {
					repo.Name = "Kernel"
				}
				return repo, nil
			}, resolve: func(context.Context, string, string, string) (string, error) {
				refCalls++
				return "", githubclient.ErrCredentialPolicy
			}}
			a, err := newProbeAcquisitionAdapter(r, client, analysis.DefaultLimits(), githubclient.DefaultVisibilityLimits())
			if err != nil {
				t.Fatal(err)
			}
			defer a.gate.Close()
			before, _ := r.owner.store.Snapshot()
			if seed, err := a.acquire(h); err == nil || seed != nil {
				t.Fatal("malformed raw canonical identity accepted")
			}
			r.owner.store.mu.Lock()
			associations := len(r.associations)
			r.owner.store.mu.Unlock()
			if refCalls != 0 || associations != 0 || a.gate.Stats() != (githubclient.VisibilityStats{}) {
				t.Fatal("Unicode-folded metadata dispatched or installed identity")
			}
			after, _ := r.owner.store.Snapshot()
			for n, e := range after.Executions {
				if e.State != before.Executions[n].State || e.Generation != before.Executions[n].Generation {
					t.Fatal("unverified response identity revoked historical source")
				}
			}
		})
	}
}
func TestProbeRefRawRequestedAndSourceUnicodeCannotBorrowASCIIIdentity(t *testing.T) {
	for _, boundary := range []string{"requested-owner", "requested-name", "source-owner", "source-name"} {
		t.Run(boundary, func(t *testing.T) {
			r, _ := intentRuntimeFixture(t, 4)
			requested := githubclient.RepositorySlug{Owner: "keeper", Name: "kernel"}
			result, err := r.BeginIntent(intentCaller("operator:test"), fmt.Sprintf("unicode-boundary-%s", boundary), requested.Owner, requested.Name)
			if err != nil {
				t.Fatal(err)
			}
			h := *result.probe
			calls := 0
			a := metadataAdapter(t, r, func(context.Context, string, string) (githubclient.Repo, error) {
				calls++
				repo := metadataRepo()
				repo.Owner, repo.Name = requested.Owner, requested.Name
				return repo, nil
			})
			run, err := r.beginProbe(h)
			if err != nil {
				t.Fatal(err)
			}
			defer run.returned()
			owner, err := a.ownerFor(run)
			if err != nil {
				t.Fatal(err)
			}
			if boundary == "requested-owner" || boundary == "requested-name" {
				bad := requested
				if boundary == "requested-owner" {
					bad.Owner = "Keeper"
				} else {
					bad.Name = "Kernel"
				}
				if _, err := a.gate.LookupOwned(owner, bad); err == nil || calls != 0 {
					t.Fatal("raw Unicode request borrowed normalized durable slug")
				}
				return
			}
			if _, err := a.gate.LookupOwned(owner, requested); err != nil {
				t.Fatal(err)
			}
			identity := githubclient.VisibilityIdentity{RepoID: 12, Owner: requested.Owner, Name: requested.Name}
			if boundary == "source-owner" {
				identity.Owner = "Keeper"
			} else {
				identity.Name = "Kernel"
			}
			if source, err := a.gate.BeginSourceRequest(owner, identity); err == nil {
				_ = source.Finish(nil)
				t.Fatal("raw Unicode source borrowed canonical seed")
			}
			if a.gate.Stats() != (githubclient.VisibilityStats{Leases: 1, Keys: 1}) {
				t.Fatal("invalid source reserved work")
			}
		})
	}
}
