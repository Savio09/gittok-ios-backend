package analysis

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

// This file is a bounded on-disk store of public previews. It holds only the
// rendered public preview, provenance, and optional sealed public source.
// Raw source is bounded and validated independently of the rendered preview. It is not a source of truth about visibility: the service
// reconfirms current public metadata before every lookup.

// CacheLimits bounds the store. All values must be positive, and one entry
// may not exceed the total byte bound.
type CacheLimits struct {
	TTL           time.Duration
	MaxEntries    int
	MaxBytes      int64
	MaxEntryBytes int
}

// DefaultCacheLimits are the operating defaults.
func DefaultCacheLimits() CacheLimits {
	return CacheLimits{TTL: 30 * time.Minute, MaxEntries: 128, MaxBytes: 32 << 20, MaxEntryBytes: 512 << 10}
}

// DefaultCacheDir is a dedicated directory under the system temporary
// directory. On an ephemeral filesystem it does not survive a redeploy.
func DefaultCacheDir() string { return filepath.Join(os.TempDir(), "gittok-preview-cache") }

// Validate rejects a non-positive or inconsistent bound.
func (l CacheLimits) Validate() error {
	switch {
	case l.TTL <= 0:
		return errors.New("cache TTL must be positive")
	case l.MaxEntries <= 0 || l.MaxBytes <= 0 || l.MaxEntryBytes <= 0:
		return errors.New("cache capacities must be positive")
	case l.MaxEntryBytes > 512<<10 || l.MaxBytes > 32<<20 || l.MaxEntries > 128:
		return errors.New("cache capacities exceed operating ceilings")
	case int64(l.MaxEntryBytes) > l.MaxBytes:
		return errors.New("a cache entry may not exceed the total cache size")
	}
	return nil
}

// CacheKey is a preview's identity: the stable repository ID together with its
// current canonical owner/name and the builder version. A reused name (new ID),
// a rename (new name) or a newer builder never matches an older entry.
type CacheKey struct {
	RepoID      int64
	Owner, Name string
	version     int // 0 means the current builder version
}

func builderVersion() int { return preview.BuilderVersion }

func (k CacheKey) builder() int {
	if k.version != 0 {
		return k.version
	}
	return builderVersion()
}

func (k CacheKey) file() string {
	sum := sha256.Sum256([]byte(strconv.FormatInt(k.RepoID, 10) + "\x00" + k.Owner + "\x00" + k.Name + "\x00" + strconv.Itoa(k.builder())))
	return hex.EncodeToString(sum[:]) + ".json"
}

const cacheSchemaVersion = 1

type cacheEnvelope struct {
	Schema int        `json:"schema"`
	Entry  cacheEntry `json:"entry"`
	SHA256 string     `json:"sha256"`
}

type cacheEntry struct {
	Version      int                  `json:"version"`
	RepoID       int64                `json:"repo_id"`
	Owner        string               `json:"owner"`
	Name         string               `json:"name"`
	Commit       string               `json:"commit"`
	CapturedAt   time.Time            `json:"captured_at"`
	Expires      time.Time            `json:"expires"`
	Preview      apimodel.RepoPreview `json:"preview"`
	Source       json.RawMessage      `json:"source,omitempty"`
	SourcePolicy string               `json:"source_policy,omitempty"`
	snapshot     SourceSnapshot
}

type indexed struct {
	size    int64
	expires time.Time
}

// previewCacheStore is the shared internal boundary satisfied by both the
// bounded on-disk PreviewCache and the PostgreSQL-backed DBPreviewCache.
type previewCacheStore interface {
	Get(k CacheKey) (apimodel.RepoPreview, bool)
	getEntry(k CacheKey) (cacheEntry, bool)
	putWithSource(k CacheKey, commit string, capturedAt time.Time, p apimodel.RepoPreview, source SourceSnapshot) bool
	source(identity SourceIdentity, policy string) (SourceSnapshot, bool)
}

// PreviewCache is safe for concurrent use within one process.
type PreviewCache struct {
	dir       string
	directory os.FileInfo // original descriptor identity, never a mutable path alias
	limits    CacheLimits
	now       func() time.Time

	mu    sync.Mutex
	index map[string]indexed // owned entry file name -> size and expiry
	bytes int64
}

// OpenPreviewCache opens (creating if needed) a dedicated cache directory and
// indexes the entries it already holds, discarding corrupt, oversized or
// expired ones. The directory must not be a symlink; it is kept at 0700.
func OpenPreviewCache(dir string, limits CacheLimits, now func() time.Time) (*PreviewCache, error) {
	if err := limits.Validate(); err != nil {
		return nil, err
	}
	if now == nil {
		now = time.Now
	}
	if dir == "" {
		return nil, errors.New("cache directory is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create cache directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, errors.New("cache directory must be a real directory, not a symlink")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	directory, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer directory.Close()
	opened, err := directory.Stat()
	if err != nil || !os.SameFile(info, opened) || !cacheOwned(opened) {
		return nil, errors.New("cache directory identity changed")
	}
	if err := directory.Chmod(0700); err != nil {
		return nil, err
	}
	opened, err = directory.Stat()
	if err != nil {
		return nil, err
	}
	c := &PreviewCache{dir: dir, directory: opened, limits: limits, now: now, index: map[string]indexed{}}
	// Read in bounded batches so unrelated directory contents cannot allocate an
	// unbounded inventory. Evict incrementally while rebuilding the bounded index.
	for {
		entries, readErr := directory.ReadDir(128)
		if readErr != nil && readErr != io.EOF {
			return nil, readErr
		}
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasPrefix(name, ".tmp-") {
				_ = root.Remove(name)
				continue
			}
			if !ownedEntryName(name) {
				continue
			}
			e, size, err := c.read(name)
			if err != nil || !now().Before(e.Expires) {
				_ = root.Remove(name)
				continue
			}
			c.index[name] = indexed{size: size, expires: e.Expires}
			c.bytes += size
			c.evictLocked()
		}
		if readErr == io.EOF {
			break
		}
	}
	return c, nil
}

// ownedEntryName matches only the file names this cache writes.
func ownedEntryName(name string) bool {
	hexPart, ok := strings.CutSuffix(name, ".json")
	if !ok || len(hexPart) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(hexPart)
	return err == nil
}

// openRoot anchors each operation to the original directory, even if a parent
// or the configured path is replaced. Handles are short-lived; no new shutdown
// lifecycle is required for this reconstructible cache.
func (c *PreviewCache) openRoot() (*os.Root, error) {
	info, err := os.Lstat(c.dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !os.SameFile(c.directory, info) {
		return nil, errors.New("cache directory changed")
	}
	root, err := os.OpenRoot(c.dir)
	if err != nil {
		return nil, err
	}
	dir, err := root.Open(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	opened, err := dir.Stat()
	_ = dir.Close()
	if err != nil || !cacheOwned(opened) || !opened.IsDir() || opened.Mode().Perm() != 0700 || !os.SameFile(c.directory, opened) {
		_ = root.Close()
		return nil, errors.New("unsafe cache directory")
	}
	return root, nil
}

func cacheOwned(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}

// read decodes one entry with a bounded read.
func (c *PreviewCache) read(name string) (cacheEntry, int64, error) {
	root, err := c.openRoot()
	if err != nil {
		return cacheEntry{}, 0, err
	}
	defer root.Close()
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return cacheEntry{}, 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !cacheOwned(info) || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Sys().(*syscall.Stat_t).Nlink != 1 || info.Size() > int64(c.limits.MaxEntryBytes) {
		return cacheEntry{}, 0, errors.New("unsafe cache file")
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(c.limits.MaxEntryBytes)+1))
	if err != nil {
		return cacheEntry{}, 0, err
	}
	if len(b) > c.limits.MaxEntryBytes {
		return cacheEntry{}, 0, errors.New("cache entry exceeds the size limit")
	}
	e, err := decodeCacheEnvelope(name, b, c.limits)
	if err != nil {
		return cacheEntry{}, 0, err
	}
	return e, int64(len(b)), nil
}

// decodeCacheEnvelope validates a serialized preview cache envelope against
// size, canonical SHA-256, identity, chronology, and optional source-snapshot
// invariants. Both disk and PostgreSQL preview caches call this single path.
func decodeCacheEnvelope(expectedKey string, b []byte, limits CacheLimits) (cacheEntry, error) {
	if len(b) > limits.MaxEntryBytes {
		return cacheEntry{}, errors.New("cache entry exceeds the size limit")
	}
	if !boundedSourceSnapshotJSON(b) {
		return cacheEntry{}, errors.New("invalid cache encoding")
	}
	var envelope cacheEnvelope
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&envelope) != nil || envelope.Schema != cacheSchemaVersion {
		return cacheEntry{}, errors.New("invalid cache schema")
	}
	canonical, err := encodeCacheEntry(envelope.Entry)
	if err != nil || !bytes.Equal(canonical, b) {
		return cacheEntry{}, errors.New("corrupt cache entry")
	}
	e := envelope.Entry
	k := CacheKey{RepoID: e.RepoID, Owner: e.Owner, Name: e.Name, version: e.Version}
	if e.RepoID <= 0 || !preview.ValidIdentity(e.Owner, e.Name) || e.Version <= 0 || k.file() != expectedKey || e.CapturedAt.IsZero() || !e.Expires.After(e.CapturedAt) || !cachePreviewIdentityMatches(k, e.Preview) {
		return cacheEntry{}, errors.New("invalid cache identity or chronology")
	}
	if len(e.Source) > 0 {
		identity := SourceIdentity{RepoID: e.RepoID, Owner: e.Owner, Name: e.Name, Commit: e.Commit}
		e.snapshot, err = DecodeSourceSnapshot(e.Source, identity, e.SourcePolicy)
		if err != nil || e.Version != builderVersion() || e.Preview.GitHubID != e.RepoID || !e.snapshot.payload().CapturedAt.Equal(e.CapturedAt) {
			return cacheEntry{}, errors.New("invalid cached source")
		}
	} else if e.SourcePolicy != "" {
		return cacheEntry{}, errors.New("source policy without source")
	}
	return e, nil
}

// Get returns the cached preview for k while it is current. An entry that is
// expired, corrupt, from another builder version or for another identity is
// removed and reported as a miss.
func (c *PreviewCache) Get(k CacheKey) (apimodel.RepoPreview, bool) {
	e, ok := c.getEntry(k)
	return e.Preview, ok
}

func (c *PreviewCache) getEntry(k CacheKey) (cacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.getLocked(k)
}

func (c *PreviewCache) getLocked(k CacheKey) (cacheEntry, bool) {
	name := k.file()
	if _, ok := c.index[name]; !ok {
		return cacheEntry{}, false
	}
	e, _, err := c.read(name)
	if err != nil || e.Version != k.builder() || e.RepoID != k.RepoID || e.Owner != k.Owner || e.Name != k.Name || !c.now().Before(e.Expires) {
		c.removeLocked(name)
		return cacheEntry{}, false
	}
	return e, true
}

func (c *PreviewCache) source(identity SourceIdentity, policy string) (SourceSnapshot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.getLocked(CacheKey{RepoID: identity.RepoID, Owner: identity.Owner, Name: identity.Name})
	if !ok || e.Commit != identity.Commit || e.SourcePolicy != policy || e.snapshot.encoded == "" {
		return SourceSnapshot{}, false
	}
	return e.snapshot, true
}

// Every known identity field must describe the metadata-gated parent. Ordinary
// previews may omit numeric identity; source pairs require it separately.
func cachePreviewIdentityMatches(k CacheKey, p apimodel.RepoPreview) bool {
	canonical := k.Owner + "/" + k.Name
	return k.RepoID > 0 && preview.ValidIdentity(k.Owner, k.Name) && p.Owner == k.Owner && p.Name == k.Name && p.ID == canonical && p.Slug == canonical && (p.GitHubID == 0 || p.GitHubID == k.RepoID)
}

// The checksum binds expiry, parent identity and optional source as one entry.
// It detects corruption; it is not authentication against a malicious host.
func encodeCacheEntry(e cacheEntry) ([]byte, error) {
	raw, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	return json.Marshal(cacheEnvelope{Schema: cacheSchemaVersion, Entry: e, SHA256: hex.EncodeToString(sum[:])})
}

// Put stores p for k, captured at capturedAt from commit, and reports whether
// it was stored. An entry over the size limit is not stored. Writes are atomic:
// a reader sees the previous entry or the new one, never a partial file.
func (c *PreviewCache) Put(k CacheKey, commit string, capturedAt time.Time, p apimodel.RepoPreview) bool {
	return c.putWithSource(k, commit, capturedAt, p, SourceSnapshot{})
}

// buildCacheEnvelope constructs and encodes a canonical cache entry within
// limits, falling back to omitting raw source when only the source pushes an
// entry over MaxEntryBytes. Shared by disk and PostgreSQL preview caches.
func buildCacheEnvelope(k CacheKey, commit string, capturedAt time.Time, p apimodel.RepoPreview, source SourceSnapshot, limits CacheLimits, now time.Time) (cacheEntry, []byte, bool) {
	if !cachePreviewIdentityMatches(k, p) {
		return cacheEntry{}, nil, false
	}
	e := cacheEntry{Version: k.builder(), RepoID: k.RepoID, Owner: k.Owner, Name: k.Name, Commit: commit, CapturedAt: capturedAt.UTC(), Expires: now.Add(limits.TTL).UTC(), Preview: p}
	identity := SourceIdentity{RepoID: k.RepoID, Owner: k.Owner, Name: k.Name, Commit: commit}
	if source.encoded != "" && k.builder() == builderVersion() && source.Identity() == identity && source.payload().CapturedAt.Equal(capturedAt) && p.GitHubID == k.RepoID {
		e.Source, _ = source.Encode()
		e.SourcePolicy = source.PolicySHA256()
	}
	b, err := encodeCacheEntry(e)
	if err == nil && len(b) > limits.MaxEntryBytes && len(e.Source) > 0 {
		// A raw miss must not destroy an ordinary preview that fits the same cap.
		e.Source = nil
		e.SourcePolicy = ""
		b, err = encodeCacheEntry(e)
	}
	if err != nil || len(b) > limits.MaxEntryBytes {
		return cacheEntry{}, nil, false
	}
	return e, b, true
}

func (c *PreviewCache) putWithSource(k CacheKey, commit string, capturedAt time.Time, p apimodel.RepoPreview, source SourceSnapshot) bool {
	e, b, ok := buildCacheEnvelope(k, commit, capturedAt, p, source, c.limits, c.now())
	if !ok {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	root, err := c.openRoot()
	if err != nil {
		return false
	}
	defer root.Close()
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return false
	}
	tempName := ".tmp-" + hex.EncodeToString(nonce[:])
	tmp, err := root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return false
	}
	defer root.Remove(tempName)
	chmodErr := tmp.Chmod(0600)
	n, writeErr := tmp.Write(b)
	closeErr := tmp.Close()
	name := k.file()
	if chmodErr != nil || writeErr != nil || n != len(b) || closeErr != nil || root.Rename(tempName, name) != nil {
		return false
	}
	if old, ok := c.index[name]; ok {
		c.bytes -= old.size
	}
	c.index[name] = indexed{size: int64(len(b)), expires: e.Expires}
	c.bytes += int64(len(b))
	c.evictLocked()
	_, kept := c.index[name]
	return kept
}

// Bytes reports the indexed size of the stored entries.
func (c *PreviewCache) Bytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bytes
}

func (c *PreviewCache) removeLocked(name string) {
	if e, ok := c.index[name]; ok {
		c.bytes -= e.size
		delete(c.index, name)
	}
	if root, err := c.openRoot(); err == nil {
		_ = root.Remove(name)
		_ = root.Close()
	}
}

// evictLocked drops expired entries, then the entries nearest expiry (the
// oldest writes), until both bounds hold.
func (c *PreviewCache) evictLocked() {
	now := c.now()
	for name, e := range c.index {
		if !now.Before(e.expires) {
			c.removeLocked(name)
		}
	}
	if len(c.index) <= c.limits.MaxEntries && c.bytes <= c.limits.MaxBytes {
		return
	}
	names := make([]string, 0, len(c.index))
	for name := range c.index {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := c.index[names[i]], c.index[names[j]]
		if !a.expires.Equal(b.expires) {
			return a.expires.Before(b.expires)
		}
		return names[i] < names[j]
	})
	for _, name := range names {
		if len(c.index) <= c.limits.MaxEntries && c.bytes <= c.limits.MaxBytes {
			return
		}
		c.removeLocked(name)
	}
}
