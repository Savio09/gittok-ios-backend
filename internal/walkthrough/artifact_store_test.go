package walkthrough

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func artifactStoreFixture(t *testing.T) (*artifactStore, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := initializeArtifactStore(dir); err != nil {
		t.Fatal(err)
	}
	s, err := openArtifactStore(dir, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, dir
}
func artifactReservationFixture(maximum int64) artifactReservationRequest {
	return artifactReservationRequest{ExecutionID: "execution-1", Generation: 1, ContentKey: strings.Repeat("a", 64), MaximumBytes: maximum, Deadline: time.Now().Add(time.Minute)}
}
func TestArtifactStoreExclusivePrivateOwnership(t *testing.T) {
	s, dir := artifactStoreFixture(t)
	if other, err := openArtifactStore(dir, time.Now); !errors.Is(err, errArtifactStoreLocked) {
		if other != nil {
			_ = other.Close()
		}
		t.Fatalf("second owner: %v", err)
	}
	if _, err := s.Reserve(artifactReservationFixture(1024)); err != nil {
		t.Fatal("failed opener released real owner:", err)
	}
	if err := initializeArtifactStore(dir); err == nil {
		t.Fatal("reinitialized existing store")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openArtifactStore(dir, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := s.Reserve(artifactReservationFixture(1)); err == nil {
		t.Fatal("closed owner admitted")
	}
}
func TestArtifactStoreReservationsIncludeDiskAndNeverAutoExpire(t *testing.T) {
	s, dir := artifactStoreFixture(t)
	// Fifteen actual orphan files occupy 120 MiB before any new reservation.
	for i := 0; i < 15; i++ {
		name := strings.Repeat("0", 30) + string("0123456789abcde"[i]) + "f.json"
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if err = f.Truncate(maxArtifactEncodedBytes); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	marker, err := os.Stat(filepath.Join(dir, "store.lock"))
	if err != nil {
		t.Fatal(err)
	}
	remaining := int64(maxArtifactStoreBytes) - 15*int64(maxArtifactEncodedBytes) - marker.Size()
	req := artifactReservationFixture(remaining)
	lease, err := s.Reserve(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reserve(artifactReservationFixture(1)); !errors.Is(err, errArtifactStoreCapacity) {
		t.Fatalf("unreserved bytes: %v", err)
	}
	s.now = func() time.Time { return req.Deadline.Add(time.Second) }
	future := artifactReservationFixture(1)
	future.Deadline = req.Deadline.Add(time.Minute)
	if _, err := s.Reserve(future); !errors.Is(err, errArtifactStoreCapacity) {
		t.Fatalf("expired lease silently released capacity: %v", err)
	}
	if err := s.Release(lease); err != nil {
		t.Fatal(err)
	}
	s.now = time.Now
	if _, err := s.Reserve(artifactReservationFixture(remaining)); err != nil {
		t.Fatal(err)
	}
	files, err := s.Inventory()
	if err != nil || len(files) != 15 {
		t.Fatalf("orphan inventory: %d %v", len(files), err)
	}
}
func TestArtifactStoreConcurrentReservationsAndStaleHandles(t *testing.T) {
	s, dir := artifactStoreFixture(t)
	var admitted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 80; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Reserve(artifactReservationFixture(1)); err == nil {
				admitted.Add(1)
			} else if !errors.Is(err, errArtifactStoreCapacity) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if admitted.Load() != 64 {
		t.Fatalf("active leases=%d", admitted.Load())
	}
	var old artifactReservation
	for token, l := range s.leases {
		old = artifactReservation{store: s, token: token, artifactID: l.artifactID}
		break
	}
	_ = s.Close()
	reopened, err := openArtifactStore(dir, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.Release(old); !errors.Is(err, errArtifactStoreLease) {
		t.Fatalf("cross-instance handle: %v", err)
	}
	for _, maximum := range []int64{0, -1, maxArtifactEncodedBytes + 1, 1 << 62} {
		if _, err := reopened.Reserve(artifactReservationFixture(maximum)); !errors.Is(err, errArtifactStoreLease) {
			t.Fatalf("maximum %d: %v", maximum, err)
		}
	}
}
func TestArtifactStoreRejectsUnsafeEntriesAndLostLock(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink", "permissions", "unknown", "pending"} {
		t.Run(kind, func(t *testing.T) {
			s, dir := artifactStoreFixture(t)
			name := filepath.Join(dir, strings.Repeat("b", 32)+".json")
			switch kind {
			case "symlink":
				if err := os.Symlink("store.lock", name); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(filepath.Join(dir, "store.lock"), name); err != nil {
					t.Fatal(err)
				}
			case "permissions":
				if err := os.WriteFile(name, []byte("bad"), 0644); err != nil {
					t.Fatal(err)
				}
			case "unknown":
				if err := os.WriteFile(filepath.Join(dir, "unexpected"), []byte("bad"), 0600); err != nil {
					t.Fatal(err)
				}
			case "pending":
				if err := os.WriteFile(filepath.Join(dir, strings.Repeat("b", 32)+".pending"), []byte("partial"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := s.Reserve(artifactReservationFixture(1))
			if kind == "pending" {
				if err != nil {
					t.Fatal("unattached pending bytes should be counted, not promoted or erased:", err)
				}
				return
			}
			if err == nil {
				t.Fatal("unsafe store admitted")
			}
			if !s.failed {
				t.Fatal("unsafe store did not fail closed")
			}
		})
	}
	s, dir := artifactStoreFixture(t)
	if err := os.Remove(filepath.Join(dir, "store.lock")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reserve(artifactReservationFixture(1)); err == nil {
		t.Fatal("lost lock admitted")
	}
	_ = s.Close()
	if reopened, err := openArtifactStore(dir, time.Now); err == nil {
		_ = reopened.Close()
		t.Fatal("missing marker recreated")
	}
}
