package githubclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
)

func TestGetRepoRejectsIncompleteOrContradictoryPrivacy(t *testing.T) {
	for _, privacy := range []string{"", `,"private":null`, `,"private":false,"visibility":"private"`, `,"private":true,"visibility":"public"`, `,"private":false,"visibility":"unknown"`, `,"private":true,"visibility":"internal"`} {
		t.Run(privacy, func(t *testing.T) {
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"id":12,"owner":{"login":"owner"},"name":"repo","default_branch":"main"%s}`, privacy)
			})
			repo, err := c.GetRepo(context.Background(), "owner", "repo")
			if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrCredentialPolicy) {
				t.Fatalf("incomplete privacy must return ordinary metadata error: %+v %v", repo, err)
			}
			if repo.ID != 0 || repo.Owner != "" || repo.Public || repo.Metadata != nil {
				t.Fatal("metadata error returned partial trusted repository")
			}
		})
	}
}

func TestGetRepoRetainsExplicitPrivacyWithoutInventingOptionalVisibility(t *testing.T) {
	for _, tc := range []struct {
		private    bool
		visibility string
	}{{false, ""}, {true, ""}, {false, `,"visibility":"public"`}, {true, `,"visibility":"private"`}, {false, `,"visibility":null`}, {true, `,"visibility":""`}} {
		t.Run(fmt.Sprintf("%t%s", tc.private, tc.visibility), func(t *testing.T) {
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"id":12,"owner":{"login":"owner"},"name":"repo","default_branch":"main","private":%t%s}`, tc.private, tc.visibility)
			})
			repo, err := c.GetRepo(context.Background(), "owner", "repo")
			if err != nil || repo.Public == tc.private || repo.ID != 12 {
				t.Fatalf("explicit privacy lost: %+v %v", repo, err)
			}
		})
	}
}
