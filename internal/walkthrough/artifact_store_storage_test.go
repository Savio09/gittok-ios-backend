package walkthrough

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func preparedStoreArtifact(t *testing.T, s *artifactStore) (artifactReservation, []byte, artifactReference, contentIdentityDescriptor) {
	t.Helper()
	b, d, r := artifactInputsFixture()
	a, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	options := artifactOptionsFixture(a)
	key, err := contentIdentityKey(options.Descriptor)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := s.Reserve(artifactReservationRequest{ExecutionID: options.Publication.ExecutionID, Generation: options.Publication.Generation, ContentKey: key, MaximumBytes: maxArtifactEncodedBytes, Deadline: options.Publication.Deadline})
	if err != nil {
		t.Fatal(err)
	}
	options.Publication.ArtifactID = lease.artifactID
	encoded, ref, err := encodeAcceptedArtifact(a, options)
	if err != nil {
		t.Fatal(err)
	}
	return lease, encoded, ref, options.Descriptor
}
func TestArtifactStorePutReadAndExplicitDetachDeletion(t *testing.T) {
	s, dir := artifactStoreFixture(t)
	lease, data, ref, descriptor := preparedStoreArtifact(t, s)
	if err := s.Put(lease, data, ref, descriptor); err != nil {
		t.Fatal(err)
	}
	accepted, err := s.Read(ref, descriptor)
	if err != nil || accepted.Accepted.ID() == "" {
		t.Fatalf("read: %v", err)
	}
	if err := s.Put(lease, data, ref, descriptor); !errors.Is(err, errArtifactStoreLease) {
		t.Fatalf("duplicate publication: %v", err)
	}
	if err := s.Release(lease); !errors.Is(err, errArtifactStoreLease) {
		t.Fatalf("consumed lease released: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, ref.Publication.ArtifactID+".json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("private file: %v", err)
	}
	_ = s.Close()
	reopened, err := openArtifactStore(dir, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if restored, err := reopened.Read(ref, descriptor); err != nil || restored.Accepted.ID() != accepted.Accepted.ID() {
		t.Fatalf("restart read: %v", err)
	}
	wrong := ref
	wrong.PayloadSHA256 = strings.Repeat("0", 64)
	if _, err := reopened.Read(wrong, descriptor); err == nil {
		t.Fatal("untrusted reference restored")
	}
	// Expiry never deletes bytes or renews acceptance/metadata timestamps.
	reopened.now = func() time.Time { return accepted.Accepted.capsule.acceptedAt.Add(2 * time.Hour) }
	if _, err := reopened.Read(ref, descriptor); err == nil {
		t.Fatal("expired artifact read")
	}
	files, err := reopened.Inventory()
	if err != nil || len(files) != 1 {
		t.Fatalf("TTL silently deleted storage: %v", err)
	}
	if !bytes.Equal(mustReadArtifactFile(t, dir, ref), data) {
		t.Fatal("read/TTL modified source bytes")
	}
	// The caller's durable control detach precedes this explicit operation.
	if err := reopened.DeleteDetached(files[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ref.Publication.ArtifactID+".json")); !os.IsNotExist(err) {
		t.Fatalf("detached file retained: %v", err)
	}
}
func mustReadArtifactFile(t *testing.T, dir string, ref artifactReference) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, ref.Publication.ArtifactID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestArtifactStoreExpiredLeaseRetainsCapacityAndNoWrite(t *testing.T) {
	s, dir := artifactStoreFixture(t)
	lease, data, ref, descriptor := preparedStoreArtifact(t, s)
	s.now = func() time.Time { return ref.Publication.Deadline }
	if err := s.Put(lease, data, ref, descriptor); !errors.Is(err, errArtifactStoreLease) {
		t.Fatalf("expired Put: %v", err)
	}
	if len(s.leases) != 1 {
		t.Fatal("expired lease released its reservation")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatal("expired Put wrote bytes")
	}
	if err := s.Release(lease); err != nil {
		t.Fatal(err)
	}
}

func TestArtifactStorePublicationFailuresPoisonAndRetainOccupancy(t *testing.T) {
	for _, phase := range []artifactStorePhase{artifactAfterCreate, artifactBeforeWrite, artifactBeforeFileSync, artifactBeforeClose, artifactBeforeRename, artifactAfterRename, artifactBeforeDirectorySync} {
		t.Run(string(phase), func(t *testing.T) {
			s, dir := artifactStoreFixture(t)
			lease, data, ref, descriptor := preparedStoreArtifact(t, s)
			s.testHook = func(at artifactStorePhase, file *os.File) error {
				if at == phase {
					if at == artifactBeforeWrite {
						_, _ = file.Write([]byte("partial"))
					}
					return errors.New("injected storage failure")
				}
				return nil
			}
			if err := s.Put(lease, data, ref, descriptor); err == nil {
				t.Fatal("ambiguous write acknowledged")
			}
			if !s.failed || len(s.leases) != 1 {
				t.Fatal("failure did not retain reservation and poison store")
			}
			if _, err := s.Reserve(artifactReservationFixture(1)); err == nil {
				t.Fatal("broken store admitted")
			}
			if err := s.Release(lease); err == nil {
				t.Fatal("ambiguous reservation refunded")
			}
			_ = s.Close()
			reopened, err := openArtifactStore(dir, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			files, err := reopened.Inventory()
			if err != nil || len(files) != 1 {
				t.Fatalf("orphan bytes erased: %d %v", len(files), err)
			}
			if files[0].artifactID != ref.Publication.ArtifactID {
				t.Fatal("unexpected orphan")
			}
			// Inventory exposes no reference, readiness or Accepted content. A pending
			// file cannot be served even if its complete bytes happen to validate.
			if files[0].pending {
				if _, err := reopened.Read(ref, descriptor); err == nil {
					t.Fatal("pending file promoted")
				}
			}
		})
	}
}

func TestArtifactStoreCapacityAtEveryWritePhaseAndCallerCopy(t *testing.T) {
	s, _ := artifactStoreFixture(t)
	lease, data, ref, descriptor := preparedStoreArtifact(t, s)
	original := append([]byte(nil), data...)
	before, bytesBefore, entriesBefore, err := s.inventoryLocked()
	if err != nil {
		t.Fatal(err)
	}
	chargeBefore, slotsBefore, err := s.chargeLocked(before, bytesBefore, entriesBefore)
	if err != nil {
		t.Fatal(err)
	}
	phases := 0
	s.testHook = func(at artifactStorePhase, file *os.File) error {
		files, disk, entries, err := s.inventoryLocked()
		if err != nil {
			return err
		}
		charge, slots, err := s.chargeLocked(files, disk, entries)
		if err != nil {
			return err
		}
		if charge != chargeBefore || slots != slotsBefore {
			t.Errorf("%s: charge/slots=%d/%d, want %d/%d", at, charge, slots, chargeBefore, slotsBefore)
		}
		if at == artifactBeforeWrite {
			for i := range data {
				data[i] = 'x'
			}
		}
		phases++
		return nil
	}
	if err := s.Put(lease, data, ref, descriptor); err != nil {
		t.Fatal(err)
	}
	if phases < 6 {
		t.Fatal("missing phase coverage")
	}
	restored, err := s.Read(ref, descriptor)
	if err != nil || restored.Accepted.ID() == "" {
		t.Fatalf("caller data remained aliased: %v", err)
	}
	if bytes.Equal(original, data) {
		t.Fatal("test did not mutate caller buffer")
	}
}

func TestArtifactStoreLateFsyncNeverAuthorizesPublication(t *testing.T) {
	s, _ := artifactStoreFixture(t)
	lease, data, ref, descriptor := preparedStoreArtifact(t, s)
	entered, release := make(chan struct{}), make(chan struct{})
	s.testHook = func(at artifactStorePhase, file *os.File) error {
		if at == artifactBeforeDirectorySync {
			close(entered)
			<-release
			s.now = func() time.Time { return ref.Publication.Deadline }
		}
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- s.Put(lease, data, ref, descriptor) }()
	<-entered
	reserve := make(chan error, 1)
	go func() {
		req := artifactReservationFixture(1)
		req.Deadline = ref.Publication.Deadline.Add(time.Minute)
		_, err := s.Reserve(req)
		reserve <- err
	}()
	select {
	case err := <-reserve:
		t.Fatalf("admission escaped in-flight capacity ownership: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err := <-done; !errors.Is(err, errArtifactStoreLease) {
		t.Fatalf("late publication acknowledged: %v", err)
	}
	if err := <-reserve; err != nil {
		t.Fatal(err)
	}
	if s.failed {
		t.Fatal("fully durable but late file is an orphan, not ambiguous I/O")
	}
	files, err := s.Inventory()
	if err != nil || len(files) != 1 || files[0].size != int64(len(data)) {
		t.Fatal("late orphan not accounted")
	}
}

func TestArtifactStoreDeletionFailureNeverReturnsCapacity(t *testing.T) {
	for _, phase := range []artifactStorePhase{artifactBeforeRemove, artifactAfterRemove, artifactBeforeDeleteSync} {
		t.Run(string(phase), func(t *testing.T) {
			s, _ := artifactStoreFixture(t)
			lease, data, ref, descriptor := preparedStoreArtifact(t, s)
			if err := s.Put(lease, data, ref, descriptor); err != nil {
				t.Fatal(err)
			}
			files, err := s.Inventory()
			if err != nil {
				t.Fatal(err)
			}
			s.testHook = func(at artifactStorePhase, file *os.File) error {
				if at == phase {
					return errors.New("injected deletion failure")
				}
				return nil
			}
			if err := s.DeleteDetached(files[0]); err == nil || !s.failed {
				t.Fatal("ambiguous delete acknowledged")
			}
			if _, err := s.Reserve(artifactReservationFixture(1)); err == nil {
				t.Fatal("ambiguous deletion freed capacity")
			}
		})
	}
}

func TestArtifactStoreRefusesPathAndMetadataAttacks(t *testing.T) {
	for _, kind := range []string{"lock replacement", "directory replacement", "file symlink", "file hardlink", "file permissions", "file oversized", "file fifo", "corrupt bytes"} {
		t.Run(kind, func(t *testing.T) {
			s, dir := artifactStoreFixture(t)
			lease, data, ref, descriptor := preparedStoreArtifact(t, s)
			if err := s.Put(lease, data, ref, descriptor); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, ref.Publication.ArtifactID+".json")
			switch kind {
			case "lock replacement":
				marker, err := os.ReadFile(filepath.Join(dir, "store.lock"))
				if err != nil {
					t.Fatal(err)
				}
				if err = os.Rename(filepath.Join(dir, "store.lock"), filepath.Join(dir, "old-lock")); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(filepath.Join(dir, "store.lock"), marker, 0600); err != nil {
					t.Fatal(err)
				}
			case "directory replacement":
				moved := dir + "-moved"
				if err := os.Rename(dir, moved); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(moved) })
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
			case "file symlink":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("store.lock", path); err != nil {
					t.Fatal(err)
				}
			case "file hardlink":
				if err := os.Link(path, filepath.Join(dir, strings.Repeat("f", 32)+".json")); err != nil {
					t.Fatal(err)
				}
			case "file permissions":
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			case "file oversized":
				if err := os.Truncate(path, maxArtifactEncodedBytes+1); err != nil {
					t.Fatal(err)
				}
			case "file fifo":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := syscall.Mkfifo(path, 0600); err != nil {
					t.Fatal(err)
				}
			case "corrupt bytes":
				if err := os.WriteFile(path, []byte("corrupt"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.Read(ref, descriptor); err == nil {
				t.Fatal("unsafe source read")
			}
			if kind != "corrupt bytes" && !s.failed {
				t.Fatal("unsafe store remained usable")
			}
			if kind == "corrupt bytes" {
				if _, err := os.Stat(path); err != nil {
					t.Fatal("corruption auto-erased")
				}
				if s.failed {
					t.Fatal("corrupt selected envelope should be unavailable without changing unrelated storage")
				}
			}
		})
	}
	s, dir := artifactStoreFixture(t)
	_ = s.Close()
	link := filepath.Join(t.TempDir(), "indirect")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if other, err := openArtifactStore(link, time.Now); err == nil {
		_ = other.Close()
		t.Fatal("symlink directory opened")
	}
	if other, err := openArtifactStore("relative", time.Now); err == nil {
		_ = other.Close()
		t.Fatal("relative store opened")
	}
	if err := os.WriteFile(filepath.Join(dir, "store.lock"), []byte(`{"version":99,"store_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if other, err := openArtifactStore(dir, time.Now); err == nil {
		_ = other.Close()
		t.Fatal("unknown marker schema opened")
	}
}

func TestArtifactStoreEntrySlotsAndDetachedCandidateIdentity(t *testing.T) {
	s, dir := artifactStoreFixture(t)
	for i := 0; i < maxArtifactStoreEntries-1; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%032x.json", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Reserve(artifactReservationFixture(1)); !errors.Is(err, errArtifactStoreCapacity) {
		t.Fatalf("unreserved entry slot: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, strings.Repeat("f", 32)+".pending"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Inventory(); err == nil || !s.failed {
		t.Fatal("unbounded directory inventory")
	}
	s, dir = artifactStoreFixture(t)
	lease, data, ref, descriptor := preparedStoreArtifact(t, s)
	if err := s.Put(lease, data, ref, descriptor); err != nil {
		t.Fatal(err)
	}
	files, err := s.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ref.Publication.ArtifactID+".json")
	if err = os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.DeleteDetached(files[0]); err == nil {
		t.Fatal("stale inode candidate deleted replacement")
	}
	if _, err = os.Stat(path); err != nil {
		t.Fatal("replacement file erased")
	}
}

func TestArtifactStoreLockProbeChild(t *testing.T) {
	if os.Getenv("ARTIFACT_LOCK_PROBE") != "1" {
		return
	}
	s, err := openArtifactStore(os.Getenv("ARTIFACT_LOCK_DIR"), time.Now)
	if s != nil {
		_ = s.Close()
	}
	if !errors.Is(err, errArtifactStoreLocked) {
		t.Fatalf("child lock check: %v", err)
	}
}
func TestArtifactStoreLockHeldAcrossProcesses(t *testing.T) {
	s, dir := artifactStoreFixture(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestArtifactStoreLockProbeChild$")
	cmd.Env = append(os.Environ(), "ARTIFACT_LOCK_PROBE=1", "ARTIFACT_LOCK_DIR="+dir)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child lock probe: %s %v", output, err)
	}
	if _, err := s.Reserve(artifactReservationFixture(1)); err != nil {
		t.Fatal("child released owner lock:", err)
	}
}

func TestArtifactStoreActualDescriptorFailuresFailClosed(t *testing.T) {
	for _, phase := range []artifactStorePhase{artifactBeforeWrite, artifactBeforeFileSync, artifactBeforeClose, artifactBeforeDirectorySync} {
		t.Run(string(phase), func(t *testing.T) {
			s, _ := artifactStoreFixture(t)
			lease, data, ref, descriptor := preparedStoreArtifact(t, s)
			s.testHook = func(at artifactStorePhase, file *os.File) error {
				if at == phase {
					return file.Close()
				}
				return nil
			}
			if err := s.Put(lease, data, ref, descriptor); err == nil || !s.failed {
				t.Fatal("real file operation error acknowledged")
			}
			if err := s.Release(lease); err == nil {
				t.Fatal("failed I/O reservation released")
			}
		})
	}
	s, _ := artifactStoreFixture(t)
	lease, data, ref, descriptor := preparedStoreArtifact(t, s)
	if err := s.Put(lease, data, ref, descriptor); err != nil {
		t.Fatal(err)
	}
	files, err := s.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	s.testHook = func(at artifactStorePhase, file *os.File) error {
		if at == artifactBeforeDeleteSync {
			return file.Close()
		}
		return nil
	}
	if err := s.DeleteDetached(files[0]); err == nil || !s.failed {
		t.Fatal("real deletion directory-sync failure acknowledged")
	}
}

func TestArtifactStoreRejectsSameInodeWriteMutation(t *testing.T) {
	for _, phase := range []artifactStorePhase{artifactBeforeFileSync, artifactBeforeClose, artifactBeforeRename, artifactAfterRename, artifactBeforeDirectorySync} {
		for _, restoreMtime := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restore_mtime=%v", phase, restoreMtime), func(t *testing.T) {
				s, dir := artifactStoreFixture(t)
				lease, data, ref, descriptor := preparedStoreArtifact(t, s)
				s.testHook = func(at artifactStorePhase, file *os.File) error {
					if at != phase {
						return nil
					}
					suffix := ".pending"
					if at == artifactAfterRename || at == artifactBeforeDirectorySync {
						suffix = ".json"
					}
					path := filepath.Join(dir, lease.artifactID+suffix)
					before, err := os.Stat(path)
					if err != nil {
						return err
					}
					changed := append([]byte(nil), data...)
					changed[0] = '['
					if err = os.WriteFile(path, changed, 0600); err != nil {
						return err
					}
					stamp := before.ModTime().Add(time.Hour)
					if restoreMtime {
						stamp = before.ModTime()
					}
					if err = os.Chtimes(path, stamp, stamp); err != nil {
						return err
					}
					after, err := os.Stat(path)
					if err != nil {
						return err
					}
					if !os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(stamp) {
						t.Fatal("mutation probe did not preserve its intended inode/size/mtime")
					}
					return nil
				}
				if err := s.Put(lease, data, ref, descriptor); err == nil {
					t.Fatal("corrupted durable bytes acknowledged")
				}
				if !s.failed || len(s.leases) != 1 {
					t.Fatal("detected mutation did not poison and retain reservation")
				}
				if err := s.Release(lease); err == nil {
					t.Fatal("mutation refunded reservation")
				}
				if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
					t.Fatal("mutation auto-erased retained bytes")
				}
			})
		}
	}
}
