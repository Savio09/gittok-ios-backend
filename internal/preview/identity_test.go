package preview

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

// Feed, source report and the metadata base inherited by a generated story
// must retain the same stable provider identity even when the slug changes.
func TestBuildPreservesRepositoryIdentity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata bool
		expired  bool
	}{
		{name: "source report"},
		{name: "metadata base used by stories", metadata: true},
		{name: "analysis deadline fallback", expired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := inputForTest()
			in.Repo.ID = 123456789
			if tc.metadata {
				in = Input{Repo: in.Repo}
			}
			ctx := context.Background()
			if tc.expired {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			p := BuildContext(ctx, in)
			if p.GitHubID != in.Repo.ID {
				t.Fatalf("GitHubID = %d, want retained provider ID %d", p.GitHubID, in.Repo.ID)
			}
			if p.ID != in.Repo.Owner+"/"+in.Repo.Name {
				t.Fatalf("slug identity changed: %q", p.ID)
			}
			encoded, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				GitHubID int64 `json:"github_id"`
			}
			if err := json.Unmarshal(encoded, &wire); err != nil || wire.GitHubID != in.Repo.ID {
				t.Fatalf("wire identity = %d, error = %v", wire.GitHubID, err)
			}
		})
	}
}

func TestBuildDoesNotInventMissingRepositoryIdentity(t *testing.T) {
	p := Build(Input{Repo: githubclient.Repo{Owner: "o", Name: "r"}})
	encoded, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	if _, present := wire["github_id"]; present || p.GitHubID != 0 {
		t.Fatalf("missing provider identity became a value: %+v", p)
	}
	if p.Kind != apimodel.KindOther {
		t.Fatal("identity preservation must not invent a classification")
	}
}
