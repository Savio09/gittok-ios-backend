package sandbox

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type sourceFixture struct {
	repo            githubclient.Repo
	file            githubclient.FileContent
	tree            githubclient.FileTree
	fetches         int
	revokeAfterRead bool
	resolved        string
}

func (f *sourceFixture) ResolveRef(_ context.Context, _, _, ref string) (string, error) {
	if f.resolved != "" {
		return f.resolved, nil
	}
	return ref, nil
}

func (f *sourceFixture) GetRepo(context.Context, string, string) (githubclient.Repo, error) {
	if f.revokeAfterRead && f.fetches > 0 {
		return githubclient.Repo{}, nil
	}
	return f.repo, nil
}
func (f *sourceFixture) GetTree(context.Context, string, string, string, githubclient.TreeLimits) (githubclient.FileTree, error) {
	return f.tree, nil
}
func (f *sourceFixture) GetFileContents(context.Context, string, string, string, []string, githubclient.ContentLimits) (githubclient.FetchedContents, error) {
	f.fetches++
	return githubclient.FetchedContents{Files: []githubclient.FileContent{f.file}}, nil
}

func sample() (StaticReview, *sourceFixture) {
	const page = "<html>test</html>"
	r := StaticReview{Recipe: "static-web-v1", Owner: "example", Name: "game", RepoID: 7, Commit: strings.Repeat("b", 40), Entry: "index.html", Runtime: "offline-browser", Assets: map[string]string{"index.html": fmt.Sprintf("%x", sha256.Sum256([]byte(page)))}}
	entry := githubclient.TreeEntry{Path: "index.html", Type: "blob", Mode: "100644", Size: len(page)}
	return r, &sourceFixture{repo: githubclient.Repo{ID: 7, Public: true}, tree: githubclient.FileTree{Entries: []githubclient.TreeEntry{entry}}, file: githubclient.FileContent{Path: "index.html", Content: page, Size: len(page)}}
}

func TestAcquireReviewedStaticSource(t *testing.T) {
	for _, test := range []struct {
		name      string
		change    func(*StaticReview, *sourceFixture)
		want      error
		wantFetch int
	}{
		{"eligible", func(*StaticReview, *sourceFixture) {}, nil, 1},
		{"renamed public repo", func(r *StaticReview, f *sourceFixture) { r.Name = "different-name" }, nil, 1},
		{"private", func(_ *StaticReview, f *sourceFixture) { f.repo.Public = false }, ErrSourceUnavailable, 0},
		{"revoked after read", func(_ *StaticReview, f *sourceFixture) { f.revokeAfterRead = true }, ErrSourceUnavailable, 1},
		{"reused slug", func(_ *StaticReview, f *sourceFixture) { f.repo.ID++ }, ErrSourceUnavailable, 0},
		{"mutable ref", func(r *StaticReview, _ *sourceFixture) { r.Commit = "master" }, ErrInvalidReview, 0},
		{"object is not the reviewed commit", func(_ *StaticReview, f *sourceFixture) { f.resolved = strings.Repeat("c", 40) }, ErrSourceUnavailable, 0},
		{"requires network", func(r *StaticReview, _ *sourceFixture) { r.Runtime = "external-api" }, ErrUnsupported, 0},
		{"requires build", func(r *StaticReview, _ *sourceFixture) { r.Runtime = "npm-build" }, ErrUnsupported, 0},
		{"requires credentials", func(r *StaticReview, _ *sourceFixture) { r.Runtime = "login" }, ErrUnsupported, 0},
		{"unreviewed", func(r *StaticReview, _ *sourceFixture) { r.Runtime = "" }, ErrUnsupported, 0},
		{"path traversal", func(r *StaticReview, _ *sourceFixture) { r.Entry = "../index.html" }, ErrInvalidReview, 0},
		{"mixed case collision", func(r *StaticReview, _ *sourceFixture) { r.Assets["INDEX.html"] = r.Assets["index.html"] }, ErrInvalidReview, 0},
		{"path prefix collision", func(r *StaticReview, _ *sourceFixture) { r.Assets["INDEX.HTML/file.js"] = r.Assets["index.html"] }, ErrInvalidReview, 0},
		{"extra asset", func(r *StaticReview, _ *sourceFixture) { r.Assets["missing.js"] = r.Assets["index.html"] }, ErrSourceUnavailable, 0},
		{"incomplete tree", func(_ *StaticReview, f *sourceFixture) { f.tree.Truncated = true }, ErrSourceUnavailable, 0},
		{"large blob", func(_ *StaticReview, f *sourceFixture) { f.tree.Entries[0].Size = 2 << 20 }, ErrSourceLimit, 0},
		{"symlink", func(_ *StaticReview, f *sourceFixture) { f.tree.Entries[0].Mode = "120000" }, ErrSourceUnavailable, 0},
		{"changed bytes", func(_ *StaticReview, f *sourceFixture) { f.file.Content = strings.Repeat("x", f.file.Size) }, ErrSourceUnavailable, 1},
		{"partial bytes", func(_ *StaticReview, f *sourceFixture) { f.file.Truncated = true }, ErrSourceUnavailable, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, source := sample()
			test.change(&r, source)
			bundle, err := AcquireStatic(context.Background(), source, r)
			if err != test.want || source.fetches != test.wantFetch {
				t.Fatalf("got err=%v fetches=%d", err, source.fetches)
			}
			if err == nil && (bundle.Files["index.html"] != source.file.Content || bundle.Commit != r.Commit || bundle.RepoID != r.RepoID) {
				t.Fatal("wrong pinned contents")
			}
			if err != nil && bundle != nil {
				t.Fatal("partial bundle returned")
			}
		})
	}
}
