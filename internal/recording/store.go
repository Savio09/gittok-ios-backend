// Package recording reads operator-reviewed runtime captures. The review signature
// is issued after collection and teardown, separately from an in-session observer signature.
package recording

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/sandbox"
)

const MaxMedia = 5 << 20

type Store struct {
	dir string
	key ed25519.PublicKey
}
type artifact struct{ Review, Signature, Video []byte }
type todoState struct {
	State string `json:"state"`
	Text  string `json:"text,omitempty"`
}

type review struct {
	Kind          string
	Slug          string
	RepoID        int64 `json:"repo_id"`
	Scenario      string
	CapturedAt    string `json:"captured_at"`
	DurationMS    int    `json:"duration_ms"`
	ReceiptSHA256 string `json:"receipt_sha256"`
	Observation   struct {
		Attempt, Commit                 string
		Key                             sandbox.Direction
		Before, After, Settled, Control sandbox.Board
		Millis                          []int
		TodoStates                      []todoState `json:"todo_states,omitempty"`
		InitialLoader                   string      `json:"initial_loader,omitempty"`
		ReloadedLoader                  string      `json:"reloaded_loader,omitempty"`
		MediaBytes                      int         `json:"media_bytes"`
		MediaSHA256                     string      `json:"media_sha256"`
	}
}

func (r review) observedInteraction() bool {
	o := r.Observation
	switch r.Scenario {
	case "2048-arrow-v1":
		return o.Key == sandbox.Right && sandbox.ObservedMove(o.Control, o.Before, o.Key, o.After, o.Settled)
	case "todo-persistence-v1":
		const task = "Review the repository"
		expected := [...]todoState{{State: "empty"}, {State: "empty"}, {State: "added", Text: task},
			{State: "complete", Text: task}, {State: "complete", Text: task}}
		if len(o.TodoStates) != len(expected) || !validHex(o.InitialLoader, 32) || !validHex(o.ReloadedLoader, 32) || o.InitialLoader == o.ReloadedLoader {
			return false
		}
		for i, s := range expected {
			if o.TodoStates[i] != s {
				return false
			}
		}
		return true
	}
	return false
}

func Open(dir, keyPath string) (*Store, error) {
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}
	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "PUBLIC KEY" || len(rest) != 0 {
		return nil, errors.New("invalid capture review public key")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("capture review key must be Ed25519")
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("capture directory is not a directory")
	}
	return &Store{dir: dir, key: key}, nil
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
func validHex(value string, n int) bool {
	if len(value) != n || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// Read returns one verified immutable snapshot, including the exact bytes it identifies.
func (s *Store) Read(id int64, slug, commit string) (*apimodel.Recording, []byte) {
	if s == nil || id <= 0 || !githubclient.ValidCommitID(commit) {
		return nil, nil
	}
	f, err := os.Open(filepath.Join(s.dir, fmt.Sprintf("%d-%s.json", id, commit)))
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	const limit = 7 << 20
	body, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(body) > limit {
		return nil, nil
	}
	var a artifact
	if json.Unmarshal(body, &a) != nil || len(a.Review) > 16384 || len(a.Video) == 0 || len(a.Video) > MaxMedia || !ed25519.Verify(s.key, a.Review, a.Signature) {
		return nil, nil
	}
	var r review
	if json.Unmarshal(a.Review, &r) != nil {
		return nil, nil
	}
	o := r.Observation
	if r.Kind != "gittok.capture-review.v1" || r.Slug != slug || r.RepoID != id || o.Commit != commit || !validHex(o.Attempt, 32) || !validHex(r.ReceiptSHA256, 64) || r.DurationMS <= 0 || r.DurationMS > 60000 || o.MediaBytes != len(a.Video) || o.MediaSHA256 != digest(a.Video) || len(o.Millis) != 5 || !r.observedInteraction() {
		return nil, nil
	}
	if _, err = time.Parse(time.RFC3339Nano, r.CapturedAt); err != nil {
		return nil, nil
	}
	for i, t := range o.Millis {
		if t < 0 || t > 60000 || (i > 0 && t <= o.Millis[i-1]) {
			return nil, nil
		}
	}
	if o.Millis[1]-o.Millis[0] < 250 || o.Millis[4]-o.Millis[3] < 250 {
		return nil, nil
	}
	return &apimodel.Recording{ID: digest(a.Review), RepoID: id, Slug: slug, Commit: commit, Scenario: r.Scenario, CapturedAt: r.CapturedAt, DurationMS: r.DurationMS, MediaBytes: o.MediaBytes, MediaSHA256: o.MediaSHA256}, a.Video
}
