package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
)

var errCacheIsolation = errors.New("preview cache must be separate from configured persistent storage")

// ValidatedPreviewCacheDir checks separation before cache startup can create,
// chmod or evict anything. Explicit inactive store paths participate only in
// this read-only check; they do not enable generation or open a store.
func (c Config) ValidatedPreviewCacheDir() (string, error) {
	dir := c.PreviewCacheDir
	if dir == "" {
		dir = analysis.DefaultCacheDir()
	}
	cache, err := isolationLocations(dir)
	if err != nil {
		return "", errCacheIsolation
	}
	for _, path := range []string{c.Walkthrough.LedgerPath, c.Walkthrough.JournalPath, c.Walkthrough.ControlPath} {
		if path == "" {
			continue
		}
		for _, suffix := range []string{"", ".lock", ".pending"} {
			file, err := isolationLocations(path + suffix)
			if err != nil || isolationContains(cache, file) {
				return "", errCacheIsolation
			}
		}
	}
	if path := c.Walkthrough.ArtifactPath; path != "" {
		artifact, err := isolationLocations(path)
		if err != nil || isolationContains(cache, artifact) || isolationContains(artifact, cache) {
			return "", errCacheIsolation
		}
	}
	// Keep the lexical leaf: resolving a final cache symlink here would bypass
	// OpenPreviewCache's independent prohibition on symlink directories.
	return cache.paths[0], nil
}

type isolationLocation struct {
	paths    [2]string // lexical entry and resolved target
	ancestor os.FileInfo
	missing  string // lexical suffix relative to the existing ancestor
}

// Retain both directory entries and their resolved targets. Missing suffixes
// are appended only after resolving an existing ancestor without mutation.
// Absent suffixes compare lexically; future case/Unicode aliases are not known.
func isolationLocations(path string) (isolationLocation, error) {
	if path == "" || len(path) > 4096 || strings.ContainsRune(path, 0) {
		return isolationLocation{}, errCacheIsolation
	}
	for _, part := range strings.Split(path, string(filepath.Separator)) {
		if part == ".." { // Clean must not reinterpret symlinks plus parent traversal.
			return isolationLocation{}, errCacheIsolation
		}
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return isolationLocation{}, errCacheIsolation
	}
	prefix := absolute
	var missing []string
	for {
		_, err := os.Lstat(prefix)
		if err == nil {
			resolved, err := filepath.EvalSymlinks(prefix)
			if err != nil {
				return isolationLocation{}, errCacheIsolation
			}
			info, err := os.Stat(resolved)
			if err != nil || len(missing) > 0 && !info.IsDir() {
				return isolationLocation{}, errCacheIsolation
			}
			suffix := "."
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
				suffix = filepath.Join(suffix, missing[i])
			}
			return isolationLocation{paths: [2]string{absolute, resolved}, ancestor: info, missing: suffix}, nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(prefix) == prefix {
			return isolationLocation{}, errCacheIsolation
		}
		missing = append(missing, filepath.Base(prefix))
		prefix = filepath.Dir(prefix)
	}
}

func isolationContains(directory, path isolationLocation) bool {
	// A proven ancestor alias remains the same location even when the equal
	// suffix beneath it is absent and cannot yet be checked with Stat.
	if os.SameFile(directory.ancestor, path.ancestor) && isolationWithin(directory.missing, path.missing) {
		return true
	}
	for _, parent := range directory.paths {
		parentInfo, _ := os.Stat(parent)
		for _, child := range path.paths {
			if isolationWithin(parent, child) {
				return true
			}
			// EvalSymlinks need not normalize case on case-insensitive volumes.
			// Existing directory identity also catches those parent aliases.
			if parentInfo != nil {
				for current := child; ; current = filepath.Dir(current) {
					if info, err := os.Stat(current); err == nil && os.SameFile(parentInfo, info) {
						return true
					}
					if filepath.Dir(current) == current {
						break
					}
				}
			}
		}
	}
	return false
}

func isolationWithin(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}
