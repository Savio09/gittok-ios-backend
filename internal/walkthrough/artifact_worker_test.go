package walkthrough

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestArtifactWorkerRebindPreservesFullCapacityAfterQueueDeadline(t *testing.T) {
	s, _ := artifactStoreFixture(t)
	req := artifactReservationFixture(maxArtifactEncodedBytes)
	h, err := s.Reserve(req)
	if err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= int(maxArtifactStoreBytes/maxArtifactEncodedBytes); n++ {
		if _, err := s.Reserve(req); errors.Is(err, errArtifactStoreCapacity) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	s.now = func() time.Time { return req.Deadline.Add(time.Second) }
	deadline := s.now().Add(120 * time.Second)
	next, err := s.Rebind(h, req, req.Generation+1, deadline)
	if err != nil {
		t.Fatalf("committed transfer cannot retain its prepaid capacity after old expiry: %v", err)
	}
	if next.artifactID != h.artifactID || next.token == h.token {
		t.Fatal("rebind changed artifact or reused authority")
	}
	if err := s.Release(h); !errors.Is(err, errArtifactStoreLease) {
		t.Fatalf("old copy released new reservation: %v", err)
	}
	replacement := req
	replacement.Generation++
	replacement.Deadline = deadline
	if s.leases[next.token].request != replacement {
		t.Fatal("rebind changed identity or prepaid bounds")
	}
	if _, err := s.Reserve(replacement); !errors.Is(err, errArtifactStoreCapacity) {
		t.Fatalf("rebind opened a capacity gap: %v", err)
	}
	if err := s.Release(next); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reserve(replacement); err != nil {
		t.Fatalf("replacement did not own releasable capacity: %v", err)
	}
}

func TestArtifactWorkerWriteDispositionUsesActualLeaseOutcome(t *testing.T) {
	for _, mode := range []string{"success", "late", "expired", "invalid", "uncertain"} {
		t.Run(mode, func(t *testing.T) {
			s, _ := artifactStoreFixture(t)
			h, data, ref, descriptor := preparedStoreArtifact(t, s)
			expected := artifactWriteDurable
			switch mode {
			case "late":
				s.testHook = func(p artifactStorePhase, _ *os.File) error {
					if p == artifactBeforeDirectorySync {
						s.now = func() time.Time { return ref.Publication.Deadline }
					}
					return nil
				}
			case "expired":
				s.now = func() time.Time { return ref.Publication.Deadline }
				expected = artifactWriteUnstarted
			case "invalid":
				data = []byte("invalid")
				expected = artifactWriteUnstarted
			case "uncertain":
				s.testHook = func(p artifactStorePhase, _ *os.File) error {
					if p == artifactAfterRename {
						return errors.New("injected")
					}
					return nil
				}
				expected = artifactWriteRetained
			}
			disposition, err := s.PutWithDisposition(h, data, ref, descriptor)
			if disposition != expected {
				t.Fatalf("outcome %v, want %v (err %v)", disposition, expected, err)
			}
			if (err == nil) != (mode == "success") {
				t.Fatalf("unexpected error: %v", err)
			}
			switch expected {
			case artifactWriteDurable:
				if len(s.leases) != 0 || s.failed {
					t.Fatal("durable occupancy reported as live lease or poisoned")
				}
				if files, err := s.Inventory(); err != nil || len(files) != 1 {
					t.Fatalf("durable file missing: %v", err)
				}
				if again, err := s.PutWithDisposition(h, data, ref, descriptor); again != artifactWriteRefused || err == nil {
					t.Fatal("duplicate obtained durable acknowledgement")
				}
			case artifactWriteUnstarted:
				if len(s.leases) != 1 || s.failed {
					t.Fatal("unstarted reservation lost")
				}
				if err := s.Release(h); err != nil {
					t.Fatal(err)
				}
			case artifactWriteRetained:
				if len(s.leases) != 1 || !s.failed {
					t.Fatal("uncertain write lost ownership")
				}
				if err := s.Release(h); err == nil {
					t.Fatal("uncertain write refunded")
				}
			}
		})
	}
}

func TestArtifactWorkerRebindRejectsChangedBindingWithoutLosingLease(t *testing.T) {
	for _, name := range []string{"execution", "generation", "key", "maximum", "old deadline", "zero generation", "regression", "expired", "unbounded", "foreign", "copied id"} {
		t.Run(name, func(t *testing.T) {
			s, _ := artifactStoreFixture(t)
			req := artifactReservationFixture(1024)
			req.Generation = 2
			h, err := s.Reserve(req)
			if err != nil {
				t.Fatal(err)
			}
			expected, supplied := req, h
			next, deadline := uint64(3), req.Deadline.Add(time.Second)
			switch name {
			case "execution":
				expected.ExecutionID = "different"
			case "generation":
				expected.Generation++
			case "key":
				expected.ContentKey = "different"
			case "maximum":
				expected.MaximumBytes++
			case "old deadline":
				expected.Deadline = expected.Deadline.Add(time.Second)
			case "zero generation":
				next = 0
			case "regression":
				next = 1
			case "expired":
				deadline = s.now().Add(-time.Second)
			case "unbounded":
				deadline = s.now().Add(maxArtifactTTL + time.Hour)
			case "foreign":
				supplied.store = &artifactStore{}
			case "copied id":
				supplied.artifactID = "different"
			}
			if _, err := s.Rebind(supplied, expected, next, deadline); !errors.Is(err, errArtifactStoreLease) {
				t.Fatalf("changed authority accepted: %v", err)
			}
			if s.failed || len(s.leases) != 1 || s.leases[h.token].request != req {
				t.Fatal("bad caller damaged legitimate reservation")
			}
			if err := s.Release(h); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestArtifactWorkerCopiedRebindHasOneWinner(t *testing.T) {
	s, _ := artifactStoreFixture(t)
	req := artifactReservationFixture(1024)
	h, err := s.Reserve(req)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		handle artifactReservation
		err    error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for n := 0; n < 2; n++ {
		go func() {
			<-start
			next, err := s.Rebind(h, req, 2, req.Deadline.Add(time.Second))
			results <- result{next, err}
		}()
	}
	close(start)
	wins := 0
	for n := 0; n < 2; n++ {
		got := <-results
		if got.err == nil {
			wins++
			if err := s.Release(got.handle); err != nil {
				t.Fatal(err)
			}
		} else if !errors.Is(got.err, errArtifactStoreLease) {
			t.Fatal(got.err)
		}
	}
	if wins != 1 || len(s.leases) != 0 || s.failed {
		t.Fatal("copied handles duplicated/lost ownership")
	}
}

func TestArtifactWorkerPublishesAfterQueueAndPublicationRebind(t *testing.T) {
	s, _ := artifactStoreFixture(t)
	b, d, r := artifactInputsFixture()
	accepted, err := Accept(b, d, r)
	if err != nil {
		t.Fatal(err)
	}
	options := artifactOptionsFixture(accepted)
	key, err := contentIdentityKey(options.Descriptor)
	if err != nil {
		t.Fatal(err)
	}
	req := artifactReservationRequest{ExecutionID: options.Publication.ExecutionID, Generation: 1, ContentKey: key, MaximumBytes: maxArtifactEncodedBytes, Deadline: options.Publication.Deadline}
	queued, err := s.Reserve(req)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := s.Rebind(queued, req, 2, req.Deadline.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	req.Generation = 2
	req.Deadline = req.Deadline.Add(time.Minute)
	deadline := time.Now().Add(10 * time.Second)
	publication, err := s.Rebind(worker, req, 2, deadline)
	if err != nil {
		t.Fatal(err)
	}
	options.Publication.ArtifactID = publication.artifactID
	options.Publication.Generation = 2
	options.Publication.Deadline = deadline
	data, ref, err := encodeAcceptedArtifact(accepted, options)
	if err != nil {
		t.Fatal(err)
	}
	if outcome, err := s.PutWithDisposition(worker, data, ref, options.Descriptor); outcome != artifactWriteRefused || err == nil {
		t.Fatal("stale worker wrote through publication token")
	}
	if outcome, err := s.PutWithDisposition(publication, data, ref, options.Descriptor); outcome != artifactWriteDurable || err != nil {
		t.Fatalf("publication failed: %v %v", outcome, err)
	}
	if restored, err := s.Read(ref, options.Descriptor); err != nil || restored.Accepted.ID() != accepted.ID() {
		t.Fatalf("rebound publication does not restore: %v", err)
	}
}
