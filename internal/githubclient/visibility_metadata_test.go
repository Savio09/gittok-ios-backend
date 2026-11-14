package githubclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestVisibilityMetadataFailureFencesWithoutInventingRevocation(t *testing.T) {
	const public = `{"id":12,"owner":{"login":"owner"},"name":"repo","private":false}`
	for _, tc := range []struct {
		name, body string
		revokes    bool
	}{
		{"invalid-id-public", `{"id":0,"owner":{"login":"owner"},"name":"repo","private":false}`, false},
		{"invalid-owner-private", `{"id":12,"owner":{"login":"K"},"name":"repo","private":true}`, false},
		{"invalid-name-private", `{"id":12,"owner":{"login":"owner"},"name":"../repo","private":true}`, false},
		{"missing-private", `{"id":12,"owner":{"login":"owner"},"name":"repo"}`, false},
		{"contradictory-private", `{"id":12,"owner":{"login":"owner"},"name":"repo","private":true,"visibility":"public"}`, false},
		{"confirmed-private", `{"id":12,"owner":{"login":"owner"},"name":"repo","private":true}`, true},
		{"confirmed-id-change", `{"id":13,"owner":{"login":"owner"},"name":"repo","private":false}`, true},
		{"confirmed-name-change", `{"id":12,"owner":{"login":"owner"},"name":"renamed","private":false}`, true},
	} {
		for _, owned := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/owned=%t", tc.name, owned), func(t *testing.T) {
				var calls, revoked atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if calls.Add(1) == 2 {
						fmt.Fprint(w, tc.body)
					} else {
						fmt.Fprint(w, public)
					}
				}))
				defer server.Close()
				client := New("", WithBaseURL(server.URL), WithMaxRetries(0))
				var gate *VisibilityGate
				var err error
				if owned {
					gate, err = NewOwnedVisibilityGate(context.Background(), client, DefaultVisibilityLimits(), func(ids []int64) (func(), error) {
						if len(ids) != 1 || ids[0] != 12 {
							t.Error("revocation changed the verified identity")
						}
						revoked.Add(1)
						return nil, nil
					})
				} else {
					gate, err = NewVisibilityGate(context.Background(), client, DefaultVisibilityLimits(), func(id int64) error {
						if id != 12 {
							t.Error("revocation changed the verified identity")
						}
						revoked.Add(1)
						return nil
					})
				}
				if err != nil {
					t.Fatal(err)
				}
				defer gate.Close()
				identity := VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "repo"}
				prior, err := gate.Acquire(context.Background(), identity)
				if err != nil {
					t.Fatal(err)
				}
				defer prior.Close()
				permit, err := gate.Acquire(context.Background(), identity)
				if permit != nil {
					permit.Close()
					t.Fatal("failed metadata authorized publication")
				}
				if err == nil || errors.Is(err, ErrVisibilityChanged) != tc.revokes {
					t.Fatalf("incorrect failure classification: %v", err)
				}
				want := int32(0)
				if tc.revokes {
					want = 1
				}
				if revoked.Load() != want {
					t.Fatalf("permanent callbacks=%d, want %d", revoked.Load(), want)
				}
				published := false
				if err := prior.Publish(func() error { published = true; return nil }); !errors.Is(err, ErrVisibilitySuperseded) || published {
					t.Fatal("failed observation left an old permit usable")
				}
				prior.Close()
				fresh, err := gate.Acquire(context.Background(), identity)
				if err != nil {
					t.Fatal(err)
				}
				defer fresh.Close()
				if err := fresh.Publish(func() error { published = true; return nil }); err != nil || !published {
					t.Fatal("new current observation could not publish", err)
				}
				fresh.Close()
				if calls.Load() != 3 || revoked.Load() != want || gate.Stats().Leases != 0 {
					t.Fatal("unexpected retry, revocation or retained lease")
				}
			})
		}
	}
}
