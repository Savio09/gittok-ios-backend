// Package sandbox prepares reviewed inputs for isolated runtime observations.
package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

var (
	ErrInvalidReview     = errors.New("invalid_static_review")
	ErrUnsupported       = errors.New("unsupported_runtime")
	ErrSourceUnavailable = errors.New("source_unavailable")
	ErrSourceLimit       = errors.New("source_limit")
)

// These bounds also keep the entire acquisition within the experiment's
// transfer allowance, including JSON/base64 overhead and metadata requests.
const (
	maxAssets      = 32
	maxAssetBytes  = 1 << 20
	maxBundleBytes = 8 << 20
)

// StaticReview is supplied by the controller's operator, who has reviewed
// dependency closure and runtime requirements at this commit. Repository
// contents and client submissions cannot supply or amend the review.
type StaticReview struct {
	Recipe  string            `json:"recipe"`
	Owner   string            `json:"owner"`
	Name    string            `json:"name"`
	RepoID  int64             `json:"repo_id"`
	Commit  string            `json:"commit"`
	Entry   string            `json:"entry"`
	Runtime string            `json:"runtime"`
	Assets  map[string]string `json:"assets"` // canonical relative path → SHA-256
}

// StaticSource contains only bounded, digest-verified bytes. It establishes
// source eligibility; no browser or cloud resource is created here.
type StaticSource struct {
	RepoID int64
	Commit string
	Entry  string
	Files  map[string]string
}

type publicSource interface {
	GetRepo(context.Context, string, string) (githubclient.Repo, error)
	ResolveRef(context.Context, string, string, string) (string, error)
	GetTree(context.Context, string, string, string, githubclient.TreeLimits) (githubclient.FileTree, error)
	GetFileContents(context.Context, string, string, string, []string, githubclient.ContentLimits) (githubclient.FetchedContents, error)
}

var segment = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9._-]{0,127}$`)

func (r StaticReview) paths() ([]string, error) {
	if r.Recipe != "static-web-v1" || r.Runtime != "offline-browser" {
		return nil, ErrUnsupported
	}
	if r.RepoID <= 0 || !segment.MatchString(r.Owner) || !segment.MatchString(r.Name) || !githubclient.ValidCommitID(r.Commit) || r.Commit != strings.ToLower(r.Commit) {
		return nil, ErrInvalidReview
	}
	if len(r.Assets) > maxAssets {
		return nil, ErrSourceLimit
	}
	if _, ok := r.Assets[r.Entry]; !ok || path.Ext(r.Entry) != ".html" {
		return nil, ErrInvalidReview
	}
	var paths []string
	spellings := make(map[string]string)
	for name, digest := range r.Assets {
		if len(name) > 256 || len(digest) != sha256.Size*2 || strings.ToLower(digest) != digest {
			return nil, ErrInvalidReview
		}
		if _, err := hex.DecodeString(digest); err != nil {
			return nil, ErrInvalidReview
		}
		for _, part := range strings.Split(name, "/") {
			if !segment.MatchString(part) || strings.HasSuffix(part, ".") {
				return nil, ErrInvalidReview
			}
		}
		for prefix := name; prefix != "."; prefix = path.Dir(prefix) {
			key := strings.ToLower(prefix)
			if prior, ok := spellings[key]; ok && prior != prefix {
				return nil, ErrInvalidReview
			}
			if _, file := r.Assets[prefix]; file && prefix != name {
				return nil, ErrInvalidReview
			}
			spellings[key] = prefix
		}
		paths = append(paths, name)
	}
	slices.Sort(paths)
	return paths, nil
}

// AcquireStatic reads individual, explicitly reviewed regular files from a
// public immutable revision. There is no archive extractor or checkout on disk.
func AcquireStatic(ctx context.Context, source publicSource, r StaticReview) (*StaticSource, error) {
	paths, err := r.paths()
	if err != nil {
		return nil, err
	}
	ctx = githubclient.NewRequestBudget(len(paths)+4, 2<<20).Context(ctx)
	checkPublic := func() error {
		repo, err := source.GetRepo(ctx, r.Owner, r.Name)
		if err != nil {
			return err
		}
		if !repo.Public || repo.ID != r.RepoID {
			return ErrSourceUnavailable
		}
		return nil
	}
	if err := checkPublic(); err != nil {
		return nil, err
	}
	commit, err := source.ResolveRef(ctx, r.Owner, r.Name, r.Commit)
	if err != nil {
		return nil, err
	}
	if commit != r.Commit {
		return nil, ErrSourceUnavailable
	}
	tree, err := source.GetTree(ctx, r.Owner, r.Name, r.Commit, githubclient.TreeLimits{MaxEntries: 5000})
	if err != nil {
		return nil, err
	}
	if tree.Truncated || tree.DepthLimited {
		return nil, ErrSourceUnavailable
	}
	sizes := make(map[string]int)
	total := 0
	for _, e := range tree.Entries {
		if _, needed := r.Assets[e.Path]; !needed {
			continue
		}
		if _, duplicate := sizes[e.Path]; duplicate || e.Type != "blob" || (e.Mode != "100644" && e.Mode != "100755") {
			return nil, ErrSourceUnavailable
		}
		if e.Size < 0 || e.Size > maxAssetBytes || total+e.Size > maxBundleBytes {
			return nil, ErrSourceLimit
		}
		sizes[e.Path] = e.Size
		total += e.Size
	}
	if len(sizes) != len(paths) {
		return nil, ErrSourceUnavailable
	}
	result, err := source.GetFileContents(ctx, r.Owner, r.Name, r.Commit, paths, githubclient.ContentLimits{MaxFiles: maxAssets, MaxFileBytes: maxAssetBytes, MaxTotalBytes: maxBundleBytes})
	if err != nil {
		return nil, err
	}
	if len(result.Skipped) != 0 || len(result.Files) != len(paths) {
		return nil, ErrSourceUnavailable
	}
	files := make(map[string]string, len(paths))
	for _, file := range result.Files {
		size, ok := sizes[file.Path]
		if !ok || file.Truncated || size != len(file.Content) || size != file.Size {
			return nil, ErrSourceUnavailable
		}
		sum := sha256.Sum256([]byte(file.Content))
		if hex.EncodeToString(sum[:]) != r.Assets[file.Path] {
			return nil, ErrSourceUnavailable
		}
		delete(sizes, file.Path)
		files[file.Path] = file.Content
	}
	if err := checkPublic(); err != nil {
		return nil, err
	}
	return &StaticSource{RepoID: r.RepoID, Commit: r.Commit, Entry: r.Entry, Files: files}, nil
}
