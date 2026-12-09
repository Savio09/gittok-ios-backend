// Command staticcheck verifies a controller-reviewed static bundle against
// public GitHub. It performs read-only source acquisition and prints a summary.
package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/sandbox"
)

func readReview(input io.Reader) (sandbox.StaticReview, error) {
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(input, limit+1))
	if err != nil {
		return sandbox.StaticReview{}, err
	}
	if len(data) > limit {
		return sandbox.StaticReview{}, sandbox.ErrSourceLimit
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	var r sandbox.StaticReview
	if err := d.Decode(&r); err != nil {
		return r, err
	}
	if err := d.Decode(new(json.RawMessage)); err != io.EOF {
		return r, errors.New("unexpected trailing review data")
	}
	return r, nil
}

// Export only the allowlisted bytes that AcquireStatic validated. A hard link
// publishes the completed archive atomically without overwriting an old bundle.
func exportBundle(dest string, bundle *sandbox.StaticSource) error {
	file, err := os.CreateTemp(filepath.Dir(dest), ".static-bundle-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	w := zip.NewWriter(file)
	for _, name := range slices.Sorted(maps.Keys(bundle.Files)) {
		entry, err := w.Create(name)
		if err != nil {
			return err
		}
		if _, err := io.WriteString(entry, bundle.Files[name]); err != nil {
			return err
		}
	}
	if err := w.Close(); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	return os.Link(file.Name(), dest)
}

func run(reviewPath, dest string) error {
	f, err := os.Open(reviewPath)
	if err != nil {
		return err
	}
	defer f.Close()
	r, err := readReview(f)
	if err != nil {
		return err
	}
	source, err := githubclient.NewPublic("", githubclient.WithMaxRetries(0))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	bundle, err := sandbox.AcquireStatic(ctx, source, r)
	if err != nil {
		return err
	}
	if dest != "" {
		if err := exportBundle(dest, bundle); err != nil {
			return err
		}
	}
	total := 0
	for _, data := range bundle.Files {
		total += len(data)
	}
	return json.NewEncoder(os.Stdout).Encode(struct {
		RepoID int64  `json:"repo_id"`
		Commit string `json:"commit"`
		Entry  string `json:"entry"`
		Files  int    `json:"files"`
		Bytes  int    `json:"bytes"`
		Status string `json:"status"`
	}{bundle.RepoID, bundle.Commit, bundle.Entry, len(bundle.Files), total, "source_verified"})
}

func main() {
	review := flag.String("review", "", "path to the operator's pinned static-web review")
	dest := flag.String("bundle", "", "write verified files to a new ZIP for a sandbox upload")
	flag.Parse()
	if *review == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*review, *dest); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
