package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

func sourceCacheFixture(t *testing.T, limits CacheLimits) (*PreviewCache, SourceSnapshot, apimodel.RepoPreview, *fakeClock) {
	t.Helper()
	snapshot, ok := snapshotAcquire(t, snapshotProvider()).SourceSnapshot()
	if !ok {
		t.Fatal("missing source fixture")
	}
	input, err := snapshot.PreviewInput()
	if err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{time.Now().UTC()}
	cache := openTestCache(t, filepath.Join(t.TempDir(), "cache"), limits, clock)
	return cache, snapshot, preview.Build(input), clock
}
func storeSourceFixture(t *testing.T, c *PreviewCache, s SourceSnapshot, p apimodel.RepoPreview) {
	t.Helper()
	input, _ := s.PreviewInput()
	id := s.Identity()
	if !c.putWithSource(CacheKey{RepoID: id.RepoID, Owner: id.Owner, Name: id.Name}, id.Commit, input.CapturedAt, p, s) {
		t.Fatal("source fixture did not fit")
	}
}
func TestCachedSourceExactIdentityPolicyAndOriginalTime(t *testing.T) {
	c, s, p, clock := sourceCacheFixture(t, testLimits())
	storeSourceFixture(t, c, s, p)
	id := s.Identity()
	raw, _ := s.Encode()
	svc := NewService(nil)
	svc.publicOnly = true
	svc.UseCache(c)
	got, ok := svc.CachedSource(id.RepoID, id.Owner, id.Name, id.Commit, s.PolicySHA256())
	if !ok {
		t.Fatal("exact source miss")
	}
	again, _ := got.Encode()
	if !bytes.Equal(raw, again) {
		t.Fatal("source observation changed")
	}
	for name, change := range map[string]func(*SourceIdentity){"numeric ID": func(id *SourceIdentity) { id.RepoID++ }, "owner": func(id *SourceIdentity) { id.Owner = "other" }, "rename": func(id *SourceIdentity) { id.Name = "other" }, "commit": func(id *SourceIdentity) { id.Commit = strings.Repeat("b", 40) }} {
		t.Run(name, func(t *testing.T) {
			bad := id
			change(&bad)
			if _, ok := svc.CachedSource(bad.RepoID, bad.Owner, bad.Name, bad.Commit, s.PolicySHA256()); ok {
				t.Fatal("served mismatched source")
			}
		})
	}
	if _, ok := svc.CachedSource(id.RepoID, id.Owner, id.Name, id.Commit, strings.Repeat("0", 64)); ok {
		t.Fatal("served old policy")
	}
	if _, ok := c.source(id, s.PolicySHA256()); !ok {
		t.Fatal("mismatch evicted valid source")
	}
	clock.t = clock.t.Add(29 * time.Minute)
	reopened := openTestCache(t, c.dir, testLimits(), clock)
	restored, ok := reopened.source(id, s.PolicySHA256())
	if !ok {
		t.Fatal("restart lost unexpired source")
	}
	originalInput, _ := s.PreviewInput()
	restoredInput, _ := restored.PreviewInput()
	if !reflect.DeepEqual(originalInput, restoredInput) {
		t.Fatal("restart reset observed/captured time")
	}
	clock.t = clock.t.Add(2 * time.Minute)
	if _, ok := reopened.source(id, s.PolicySHA256()); ok {
		t.Fatal("source lookup renewed original expiry")
	}
	if NewService(nil).cache != nil {
		t.Fatal("fixture unexpectedly owns cache")
	}
	if _, ok := NewService(nil).CachedSource(id.RepoID, id.Owner, id.Name, id.Commit, s.PolicySHA256()); ok {
		t.Fatal("absent cache hit")
	}
}
func TestPreviewStoresSourcePairWithoutLookupNetwork(t *testing.T) {
	for _, coalesced := range []bool{false, true} {
		t.Run(map[bool]string{false: "direct", true: "coalesced leader"}[coalesced], func(t *testing.T) {
			f := snapshotProvider()
			service := cachedService(t, f, &fakeClock{time.Now().UTC()})
			if coalesced {
				service.UseAdmission(DefaultAdmissionLimits())
			}
			p, err := service.Preview(context.Background(), "o", "r")
			if err != nil {
				t.Fatal(err)
			}
			calls, resolving := f.calls, f.resolving
			policy, _ := SourceSnapshotPolicySHA256(service.limits)
			source, ok := service.CachedSource(42, "o", "r", strings.Repeat("a", 40), policy)
			if !ok {
				t.Fatal("Preview did not pair raw source")
			}
			input, _ := source.PreviewInput()
			if !reflect.DeepEqual(p, preview.Build(input)) {
				t.Fatal("raw snapshot does not describe paired response")
			}
			if f.calls != calls || f.resolving != resolving {
				t.Fatal("cache-only lookup made an upstream request")
			}
			if _, ok := service.CachedSource(42, "o", "r", strings.Repeat("b", 40), policy); ok {
				t.Fatal("head mismatch hit")
			}
			if f.calls != calls || f.resolving != resolving {
				t.Fatal("miss triggered acquisition")
			}
		})
	}
}

func TestSourcePairOversizePreservesOrdinaryPreview(t *testing.T) {
	c, s, p, clock := sourceCacheFixture(t, testLimits())
	id := s.Identity()
	input, _ := s.PreviewInput()
	k := CacheKey{RepoID: id.RepoID, Owner: id.Owner, Name: id.Name}
	if !c.Put(k, id.Commit, input.CapturedAt, p) {
		t.Fatal("ordinary preview did not fit")
	}
	info, err := os.Stat(filepath.Join(c.dir, k.file()))
	if err != nil {
		t.Fatal(err)
	}
	limits := testLimits()
	limits.MaxEntryBytes = int(info.Size()) + 1
	smaller := openTestCache(t, c.dir, limits, clock)
	storeSourceFixture(t, smaller, s, p)
	if got, ok := smaller.Get(k); !ok || !reflect.DeepEqual(got, p) {
		t.Fatal("paired oversize lost ordinary preview")
	}
	if _, ok := smaller.source(id, s.PolicySHA256()); ok {
		t.Fatal("oversize raw source was retained")
	}
	if smaller.Bytes() > int64(limits.MaxEntryBytes) {
		t.Fatal("pair escaped cache byte cap")
	}
}
func TestSourceCacheRejectsUnsafeFiles(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "directory", "fifo", "permissions", "directory-swap"} {
		t.Run(kind, func(t *testing.T) {
			c, s, p, _ := sourceCacheFixture(t, testLimits())
			storeSourceFixture(t, c, s, p)
			id := s.Identity()
			name := CacheKey{RepoID: id.RepoID, Owner: id.Owner, Name: id.Name}.file()
			path := filepath.Join(c.dir, name)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			external := filepath.Join(t.TempDir(), "untouched")
			if err := os.WriteFile(external, raw, 0600); err != nil {
				t.Fatal(err)
			}
			if kind == "directory-swap" {
				if err := os.Rename(c.dir, c.dir+"-original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(c.dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				switch kind {
				case "symlink":
					err = os.Symlink(external, path)
				case "hardlink":
					err = os.Link(external, path)
				case "directory":
					err = os.Mkdir(path, 0700)
				case "fifo":
					err = syscall.Mkfifo(path, 0600)
				case "permissions":
					err = os.WriteFile(path, raw, 0644)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan bool, 1)
			go func() { _, ok := c.source(id, s.PolicySHA256()); done <- ok }()
			select {
			case ok := <-done:
				if ok {
					t.Fatal("unsafe raw file trusted")
				}
			case <-time.After(time.Second):
				t.Fatal("nonregular cache entry blocked lookup")
			}
			unchanged, err := os.ReadFile(external)
			if err != nil || !bytes.Equal(raw, unchanged) {
				t.Fatal("lookup modified external link target")
			}
		})
	}
}
func TestSourceCacheRejectsLegacyAndCorruptEntries(t *testing.T) {
	for _, kind := range []string{"legacy", "schema", "checksum", "source-checksum", "capture-mismatch", "commit-mismatch", "policy-mismatch", "expiry-corruption"} {
		t.Run(kind, func(t *testing.T) {
			c, s, p, clock := sourceCacheFixture(t, testLimits())
			storeSourceFixture(t, c, s, p)
			id := s.Identity()
			k := CacheKey{RepoID: id.RepoID, Owner: id.Owner, Name: id.Name}
			path := filepath.Join(c.dir, k.file())
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var e cacheEnvelope
			if err := json.Unmarshal(raw, &e); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "legacy":
				raw, _ = json.Marshal(e.Entry)
			case "schema":
				e.Schema++
				raw, _ = json.Marshal(e)
			case "commit-mismatch":
				e.Entry.Commit = strings.Repeat("b", 40)
				raw, _ = encodeCacheEntry(e.Entry)
			case "policy-mismatch":
				e.Entry.SourcePolicy = strings.Repeat("0", 64)
				raw, _ = encodeCacheEntry(e.Entry)
			case "expiry-corruption":
				e.Entry.Expires = e.Entry.Expires.Add(time.Hour)
				raw, _ = json.Marshal(e)
			case "checksum":
				e.Entry.Preview.Description = "changed"
				raw, _ = json.Marshal(e)
			case "source-checksum":
				e.Entry.Source = bytes.Replace(e.Entry.Source, []byte("small"), []byte("false"), 1)
				raw, _ = encodeCacheEntry(e.Entry)
			case "capture-mismatch":
				e.Entry.CapturedAt = e.Entry.CapturedAt.Add(time.Second)
				raw, _ = encodeCacheEntry(e.Entry)
			}
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			if _, ok := c.source(id, s.PolicySHA256()); ok {
				t.Fatal("corrupt or unpaired source trusted")
			}
			reopened := openTestCache(t, c.dir, testLimits(), clock)
			if _, ok := reopened.Get(k); ok {
				t.Fatal("invalid schema/content remained ordinary cache hit")
			}
		})
	}
}

func TestSourceCacheIneligibleRawPreservesOrdinaryResponse(t *testing.T) {
	f := snapshotProvider()
	content := "ghp_" + strings.Repeat("A", 36)
	f.fetched.Files[0].Content = content
	f.fetched.Files[0].Size = len(content)
	f.tree.Entries[0].Size = len(content)
	service := cachedService(t, f, &fakeClock{time.Now().UTC()})
	first, err := service.Preview(context.Background(), "o", "r")
	if err != nil {
		t.Fatal(err)
	}
	policy, _ := SourceSnapshotPolicySHA256(service.limits)
	if _, ok := service.CachedSource(42, "o", "r", strings.Repeat("a", 40), policy); ok {
		t.Fatal("unsafe raw evidence was cached")
	}
	warm, ok := service.cache.Get(key(42, "r"))
	if !ok || !reflect.DeepEqual(first, warm) {
		t.Fatal("raw ineligibility removed ordinary cache response")
	}
}

func TestSourceCacheRetainsOperatingCeilings(t *testing.T) {
	for _, change := range []func(*CacheLimits){func(l *CacheLimits) { l.MaxEntryBytes = (512 << 10) + 1 }, func(l *CacheLimits) { l.MaxBytes = (32 << 20) + 1 }, func(l *CacheLimits) { l.MaxEntries = 129 }} {
		limits := testLimits()
		change(&limits)
		if _, err := OpenPreviewCache(t.TempDir(), limits, time.Now); err == nil {
			t.Fatal("silently increased existing operating ceiling")
		}
	}
}

func TestSourceCacheCountsPairedBytesForEviction(t *testing.T) {
	c, s, p, clock := sourceCacheFixture(t, testLimits())
	storeSourceFixture(t, c, s, p)
	pairedBytes := c.Bytes()
	limits := testLimits()
	limits.MaxBytes = pairedBytes
	limits.MaxEntryBytes = int(pairedBytes)
	bounded := openTestCache(t, c.dir, limits, clock)
	clock.t = clock.t.Add(time.Second)
	if !bounded.Put(key(99, "other"), strings.Repeat("b", 40), clock.t, samplePreview("other")) {
		t.Fatal("replacement ordinary entry failed")
	}
	if _, ok := bounded.source(s.Identity(), s.PolicySHA256()); ok {
		t.Fatal("raw bytes were excluded from eviction")
	}
	if bounded.Bytes() > limits.MaxBytes {
		t.Fatal("paired cache exceeded total byte cap")
	}
}

func TestSourceCacheRejectsContradictoryPreviewIdentity(t *testing.T) {
	for _, kind := range []string{"ID", "Slug", "GitHubID", "missing ID", "missing Slug", "raw missing numeric ID"} {
		t.Run(kind, func(t *testing.T) {
			c, s, p, _ := sourceCacheFixture(t, testLimits())
			storeSourceFixture(t, c, s, p)
			id := s.Identity()
			k := CacheKey{RepoID: id.RepoID, Owner: id.Owner, Name: id.Name}
			filename := filepath.Join(c.dir, k.file())
			raw, err := os.ReadFile(filename)
			if err != nil {
				t.Fatal(err)
			}
			var envelope cacheEnvelope
			if err := json.Unmarshal(raw, &envelope); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "ID":
				envelope.Entry.Preview.ID = "different/project"
			case "Slug":
				envelope.Entry.Preview.Slug = "different/project"
			case "GitHubID":
				envelope.Entry.Source = nil
				envelope.Entry.SourcePolicy = ""
				envelope.Entry.Preview.GitHubID++
			case "missing ID":
				envelope.Entry.Preview.ID = ""
			case "missing Slug":
				envelope.Entry.Preview.Slug = ""
			case "raw missing numeric ID":
				envelope.Entry.Preview.GitHubID = 0
			}
			resealed, err := encodeCacheEntry(envelope.Entry)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filename, resealed, 0600); err != nil {
				t.Fatal(err)
			}
			if _, ok := c.Get(k); ok {
				t.Fatal("metadata-gated cache returned contradictory preview identity")
			}
			if _, ok := c.source(id, s.PolicySHA256()); ok {
				t.Fatal("invalid parent preview retained raw cache hit")
			}
		})
	}
}

func TestSourceCacheOrdinaryZeroNumericIdentityRemainsCompatible(t *testing.T) {
	c, s, p, _ := sourceCacheFixture(t, testLimits())
	id := s.Identity()
	input, _ := s.PreviewInput()
	k := CacheKey{RepoID: id.RepoID, Owner: id.Owner, Name: id.Name}
	p.GitHubID = 0
	if !c.Put(k, id.Commit, input.CapturedAt, p) {
		t.Fatal("ordinary canonical preview without numeric ID rejected")
	}
	if got, ok := c.Get(k); !ok || !reflect.DeepEqual(got, p) {
		t.Fatal("ordinary canonical identity changed")
	}
	if _, ok := c.source(id, s.PolicySHA256()); ok {
		t.Fatal("ordinary zero-ID preview promoted to raw evidence")
	}
}

func TestSourceCacheRejectsContradictoryPreviewWrites(t *testing.T) {
	for _, kind := range []string{"ID", "Slug", "GitHubID", "missing Slug"} {
		t.Run(kind, func(t *testing.T) {
			c, s, p, _ := sourceCacheFixture(t, testLimits())
			id := s.Identity()
			input, _ := s.PreviewInput()
			k := CacheKey{RepoID: id.RepoID, Owner: id.Owner, Name: id.Name}
			switch kind {
			case "ID":
				p.ID = "different/project"
			case "Slug":
				p.Slug = "different/project"
			case "GitHubID":
				p.GitHubID++
			case "missing Slug":
				p.Slug = ""
			}
			if c.Put(k, id.Commit, input.CapturedAt, p) {
				t.Fatal("accepted ordinary write that cannot satisfy parent identity")
			}
			if c.putWithSource(k, id.Commit, input.CapturedAt, p, s) {
				t.Fatal("accepted paired write that cannot satisfy parent identity")
			}
		})
	}
}
