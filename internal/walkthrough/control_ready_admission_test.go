package walkthrough

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func storedReadyFixture(t *testing.T, o *offlineAdmissionOwner, reusable bool) (controlExecution, artifactReference) {
	t.Helper()
	gh := investigationFixture()
	gh.repo = metadataRepo()
	inv, err := BeginInvestigation(context.Background(), gh, "owner", "repo", analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer inv.Close()
	if _, err := inv.Read("main.go"); err != nil {
		t.Fatal(err)
	}
	if err := inv.Verify(); err != nil {
		t.Fatal(err)
	}
	b := inv.Snapshot()
	_, d, review := artifactInputsFixture()
	for i := range d.Statements {
		d.Statements[i].Sources[0].FileID = b.Files[0].ID
	}
	a, err := Accept(b, d, review)
	if err != nil {
		t.Fatal(err)
	}
	options := artifactOptionsFixture(a)
	options.Publication.ExecutionID = strings.Repeat("e", 32)
	options.Reusable = reusable
	options.Descriptor = o.descriptor
	options.Descriptor.Identity = a.Identity()
	key, err := contentIdentityKey(options.Descriptor)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := o.artifacts.Reserve(artifactReservationRequest{ExecutionID: options.Publication.ExecutionID, Generation: 1, ContentKey: key, MaximumBytes: maxArtifactEncodedBytes, Deadline: options.Publication.Deadline})
	if err != nil {
		t.Fatal(err)
	}
	options.Publication.ArtifactID = lease.artifactID
	encoded, ref, err := encodeAcceptedArtifact(a, options)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.artifacts.Put(lease, encoded, ref, options.Descriptor); err != nil {
		t.Fatal(err)
	}
	now := a.capsule.acceptedAt
	e := controlExecution{ID: ref.Publication.ExecutionID, Identity: a.Identity(), Descriptor: options.Descriptor, ContentKey: key, State: executionReady, Eligible: true, Reusable: reusable, Generation: 1, Created: now.Add(-2 * time.Second), Started: now.Add(-time.Second), Updated: now, QueueDeadline: now.Add(20 * time.Second), Deadline: now.Add(time.Minute), AcquisitionLimits: analysis.DefaultLimits(), MaxCalls: o.maxCalls, MaxGenerationMicros: o.maxGenerationMicros, ArtifactID: ref.Publication.ArtifactID, ArtifactSHA256: ref.PayloadSHA256, ArtifactExpires: options.ExpiresAt, GrowthCeiling: maxControlExecutionBytes, Publication: &publicationPermit{ExecutionID: ref.Publication.ExecutionID, Generation: 1, ArtifactID: ref.Publication.ArtifactID, PayloadSHA256: ref.PayloadSHA256, VisibilityGeneration: ref.Publication.VisibilityGeneration, Deadline: ref.Publication.Deadline}}
	s := o.runtime.owner.store
	s.mu.Lock()
	candidate := cloneControlSnapshot(s.snapshot)
	candidate.Executions = append(candidate.Executions, e)
	err = s.commitRuntimeSnapshotLocked(s.snapshot.Revision, candidate)
	s.unlockControl()
	if err != nil {
		t.Fatal(err)
	}
	return e, ref
}
func TestReadyAdmissionUsesStoredArtifactWithoutExecutionOrAccountingChange(t *testing.T) {
	var metadata atomic.Int32
	client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) {
		metadata.Add(1)
		return metadataRepo(), nil
	}, resolve: func(context.Context, string, string, string) (string, error) { return strings.Repeat("a", 40), nil }}
	o, f := offlineAdmissionCustom(t, nil, nil, client)
	beforeExec, ref := storedReadyFixture(t, o, true)
	ledger := controlLedgerBytes(t, f.ledgerPath)
	h := startIntent(t, o.runtime, 700)
	before, _ := o.runtime.owner.store.Snapshot()
	got, err := o.adapter.acquireAndAdmit(*h.probe)
	if err != nil || got.observation.intent.State != "ready" {
		t.Fatalf("ready reuse: %+v %v", got, err)
	}
	after, err := o.runtime.owner.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if metadata.Load() != 2 || len(after.Executions) != 1 || !reflect.DeepEqual(beforeExec, after.Executions[0]) {
		t.Fatal("reuse redispatched or rewrote execution")
	}
	oldFixed, _ := json.Marshal(before.Accounting)
	newFixed, _ := json.Marshal(after.Accounting)
	if !bytes.Equal(oldFixed, newFixed) || !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("reuse changed financial evidence")
	}
	if got.observation.intent.ArtifactID != ref.Publication.ArtifactID || got.observation.intent.AdmissionAudit == nil {
		t.Fatal("missing ready linkage/audit")
	}
	s := o.runtime.owner.store
	s.mu.Lock()
	pending, queues, targets := o.runtime.policy.pending, len(o.runtime.queues), len(o.runtime.policy.targets)
	s.unlockControl()
	o.artifacts.mu.Lock()
	leases := len(o.artifacts.leases)
	o.artifacts.mu.Unlock()
	if pending != 0 || queues != 0 || targets != 0 || leases != 0 {
		t.Fatal("ready reuse retained execution/target/resource reservation")
	}
	if o.adapter.gate.Stats().Leases != 0 {
		t.Fatal("ready permit leaked")
	}
}

func TestReadyAdmissionRefusesUntrustedOrUnavailableArtifactWithoutFallback(t *testing.T) {
	for _, name := range []string{"missing", "corrupt", "envelope-no-reuse", "control-no-reuse", "expiry-disagreement", "descriptor", "commit", "orphan"} {
		t.Run(name, func(t *testing.T) {
			o, f := offlineAdmissionFixture(t)
			e, ref := storedReadyFixture(t, o, name != "envelope-no-reuse")
			s := o.runtime.owner.store
			switch name {
			case "missing", "orphan":
				if err := os.Rename(filepath.Join(f.artifactPath, ref.Publication.ArtifactID+".json"), filepath.Join(f.artifactPath, strings.Repeat("f", 32)+".json")); err != nil {
					t.Fatal(err)
				}
			case "corrupt":
				if err := os.WriteFile(filepath.Join(f.artifactPath, ref.Publication.ArtifactID+".json"), []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			case "control-no-reuse":
				e.Reusable = false
			case "envelope-no-reuse":
				e.Reusable = true
			case "expiry-disagreement":
				e.ArtifactExpires = e.ArtifactExpires.Add(time.Minute)
			case "descriptor", "commit":
				path := filepath.Join(f.artifactPath, ref.Publication.ArtifactID+".json")
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var envelope artifactEnvelope
				if err := json.Unmarshal(raw, &envelope); err != nil {
					t.Fatal(err)
				}
				if name == "descriptor" {
					envelope.Payload.Descriptor.GenerationSHA256 = strings.Repeat("0", 64)
				} else {
					envelope.Payload.Descriptor.Identity.Commit = strings.Repeat("b", 40)
				}
				payload, _ := json.Marshal(envelope.Payload)
				envelope.SHA256 = sha256Digest(payload)
				e.ArtifactSHA256 = envelope.SHA256
				e.Publication.PayloadSHA256 = envelope.SHA256
				raw, _ = json.Marshal(envelope)
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			s.mu.Lock()
			candidate := cloneControlSnapshot(s.snapshot)
			candidate.Executions[0] = e
			err := s.commitRuntimeSnapshotLocked(s.snapshot.Revision, candidate)
			s.unlockControl()
			if err != nil {
				t.Fatal(err)
			}
			h := startIntent(t, o.runtime, 701)
			before, _ := s.Snapshot()
			ledger := controlLedgerBytes(t, f.ledgerPath)
			if _, err := o.adapter.acquireAndAdmit(*h.probe); err == nil {
				t.Fatal("untrusted ready attachment accepted")
			}
			after, err := s.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before.Executions, after.Executions) || len(o.runtime.queues) != 0 || !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("refusal changed historical execution, accounting or created fallback")
			}
			if o.adapter.gate.Stats().Leases != 0 {
				t.Fatal("refused ready retained gate pin")
			}
		})
	}
}

func TestReadyAdmissionRechecksCanonicalPolicyAcrossAliasAndBlockedCheck(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "existing", true: "during-check"}[late], func(t *testing.T) {
			var calls atomic.Int32
			entered, release := make(chan struct{}), make(chan struct{})
			client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) {
				if calls.Add(1) == 2 && late {
					close(entered)
					<-release
				}
				return metadataRepo(), nil
			}, resolve: func(context.Context, string, string, string) (string, error) { return strings.Repeat("a", 40), nil }}
			o, _ := offlineAdmissionCustom(t, nil, nil, client)
			storedReadyFixture(t, o, true)
			r := o.runtime
			s := r.owner.store
			h := metadataIntent(t, r, 702, "verified-alias")
			setCooldown := func() {
				s.mu.Lock()
				err := r.policy.restoreFailureUntil(canonicalAdmissionTarget(12), r.now().Add(time.Minute))
				s.unlockControl()
				if err != nil {
					t.Fatal(err)
				}
			}
			if !late {
				setCooldown()
			}
			done := make(chan error, 1)
			go func() { _, err := o.adapter.acquireAndAdmit(h); done <- err }()
			if late {
				<-entered
				setCooldown()
				close(release)
			}
			if err := <-done; err == nil {
				t.Fatal("ready reuse bypassed canonical cooldown")
			}
			s.mu.Lock()
			i := observeIntent(*r.intentLocked(h.id))
			pending := r.policy.pending
			starts := len(r.policy.starts)
			raw := r.policy.targets[admissionTarget("owner", "verified-alias")]
			canonical := r.policy.targets[canonicalAdmissionTarget(12)]
			s.unlockControl()
			if i.intent.State == "ready" || pending != 0 || starts != 1 || raw != nil && raw.inFlight != 0 || canonical == nil || canonical.inFlight != 0 {
				t.Fatal("refused promotion changed pending/rate/target ownership")
			}
		})
	}
}

func TestReadyAdmissionBlockedReadRetainsPhysicalPendingThroughCancellation(t *testing.T) {
	entered := make(chan struct{})
	client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) { return metadataRepo(), nil }, resolve: func(context.Context, string, string, string) (string, error) {
		return strings.Repeat("a", 40), nil
	}}
	o, _ := offlineAdmissionCustom(t, nil, nil, client)
	before, _ := storedReadyFixture(t, o, true)
	r := o.runtime
	s := r.owner.store
	caller, cancel := context.WithCancel(intentCaller("operator:ready"))
	h, err := r.BeginIntent(caller, "ready-blocked-read", "owner", "repo")
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	notified := false
	r.now = func() time.Time {
		if !notified && h.probe.session.run != nil && h.probe.session.run.admission != nil {
			notified = true
			s.afterUnlock = append(s.afterUnlock, func() { close(entered) })
		}
		return time.Now()
	}
	s.unlockControl()
	o.artifacts.mu.Lock()
	locked := true
	defer func() {
		if locked {
			o.artifacts.mu.Unlock()
		}
	}()
	done := make(chan error, 1)
	go func() { _, err := o.adapter.acquireAndAdmit(*h.probe); done <- err }()
	<-entered
	cancel()
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer stop()
	if err := o.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked artifact read escaped drain: %v", err)
	}
	s.mu.Lock()
	pending, physical := r.policy.pending, h.probe.session.physical
	s.unlockControl()
	if pending != 1 || physical != probeInFlight {
		t.Fatal("cancelled Read released physical pending")
	}
	o.artifacts.mu.Unlock()
	locked = false
	if err := <-done; err == nil {
		t.Fatal("cancelled artifact read admitted")
	}
	ctx2, stop2 := context.WithTimeout(context.Background(), time.Second)
	defer stop2()
	if err := o.Close(ctx2); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	after := cloneControlSnapshot(s.snapshot)
	s.unlockControl()
	if !reflect.DeepEqual(after.Executions[0], before) {
		t.Fatal("cancelled read changed historical ready execution")
	}
}

func TestReadyAdmissionEveryWriteUncertaintyReleasesOriginalTarget(t *testing.T) {
	for _, phase := range []controlStorePhase{controlBeforeWrite, controlBeforeFileSync, controlBeforeClose, controlBeforeRename, controlAfterRename, controlBeforeDirectorySync, controlBeforeReadback, controlBeforeReturn} {
		t.Run(string(phase), func(t *testing.T) {
			o, f := offlineAdmissionFixture(t)
			storedReadyFixture(t, o, true)
			r := o.runtime
			s := r.owner.store
			h := startIntent(t, r, 703)
			ledger := controlLedgerBytes(t, f.ledgerPath)
			s.mu.Lock()
			s.testHook = func(at controlStorePhase, _ *os.File) error {
				if at == phase {
					return errors.New("ready uncertainty")
				}
				return nil
			}
			s.unlockControl()
			if _, err := o.adapter.acquireAndAdmit(*h.probe); err == nil {
				t.Fatal("uncertain ready commit succeeded")
			}
			s.mu.Lock()
			s.testHook = nil
			failed, pending, queues := s.failed, r.policy.pending, len(r.queues)
			targets := 0
			for _, target := range r.policy.targets {
				targets += target.inFlight
			}
			starts := len(r.policy.starts)
			s.unlockControl()
			if !failed || pending != 0 || queues != 0 || targets != 0 || starts != 1 || o.adapter.gate.Stats().Leases != 0 {
				t.Fatal("uncertainty leaked target/pin or granted execution")
			}
			if !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("ready uncertainty changed ledger")
			}
		})
	}
}

func TestReadyAdmissionRechecksCandidateAndExpiryAfterFreshCheck(t *testing.T) {
	for _, change := range []string{"candidate", "expiry", "revocation"} {
		t.Run(change, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) {
				n := calls.Add(1)
				if n == 2 {
					close(entered)
					<-release
				}
				if n > 2 {
					return githubclient.Repo{}, githubclient.ErrNotFound
				}
				return metadataRepo(), nil
			}, resolve: func(context.Context, string, string, string) (string, error) { return strings.Repeat("a", 40), nil }}
			o, _ := offlineAdmissionCustom(t, nil, nil, client)
			e, _ := storedReadyFixture(t, o, true)
			r := o.runtime
			s := r.owner.store
			h := startIntent(t, r, 705)
			done := make(chan error, 1)
			go func() { _, err := o.adapter.acquireAndAdmit(*h.probe); done <- err }()
			<-entered
			switch change {
			case "candidate":
				s.mu.Lock()
				candidate := cloneControlSnapshot(s.snapshot)
				candidate.Executions[0].Updated = candidate.Executions[0].Updated.Add(time.Nanosecond)
				err := s.commitRuntimeSnapshotLocked(s.snapshot.Revision, candidate)
				s.unlockControl()
				if err != nil {
					t.Fatal(err)
				}
			case "expiry":
				s.mu.Lock()
				r.now = func() time.Time { return e.ArtifactExpires }
				s.unlockControl()
			case "revocation":
				if permit, err := o.adapter.gate.Acquire(context.Background(), githubclient.VisibilityIdentity{RepoID: 12, Owner: "owner", Name: "repo"}); err == nil {
					permit.Close()
					t.Fatal("private poll succeeded")
				}
			}
			close(release)
			if err := <-done; err == nil {
				t.Fatal("changed ready candidate attached")
			}
			s.mu.Lock()
			i := observeIntent(*r.intentLocked(h.probe.id))
			execution := s.snapshot.Executions[0]
			s.unlockControl()
			if i.intent.State == "ready" || i.intent.ExecutionID != "" {
				t.Fatal("failed candidate gained linkage")
			}
			if change == "revocation" && execution.State != executionUnavailable {
				t.Fatal("late check revived revoked history")
			}
			if o.adapter.gate.Stats().Leases != 0 {
				t.Fatal("candidate failure leaked pin")
			}
		})
	}
}

func TestReadyAdmissionAcknowledgementWinsLateCancellation(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	e, _ := storedReadyFixture(t, o, true)
	r := o.runtime
	s := r.owner.store
	caller, cancel := context.WithCancel(intentCaller("operator:late-ready"))
	defer cancel()
	h, err := r.BeginIntent(caller, "ready-late-cancel", "owner", "repo")
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.testHook = func(at controlStorePhase, _ *os.File) error {
		if at == controlBeforeFileSync {
			cancel()
		}
		return nil
	}
	s.unlockControl()
	got, err := o.adapter.acquireAndAdmit(*h.probe)
	s.mu.Lock()
	s.testHook = nil
	pending := r.policy.pending
	targets := len(r.policy.targets)
	execution := s.snapshot.Executions[0]
	s.unlockControl()
	if err != nil || got.kind != githubclient.AdmissionReady || got.observation.intent.State != "ready" || pending != 0 || targets != 0 || !reflect.DeepEqual(e, execution) {
		t.Fatalf("late cancellation lost ready acknowledgement: %v", err)
	}
	if got.observation.intent.AdmissionAudit.MetadataObservedAt != h.probe.session.run.seed.metadataObservedAt {
		t.Fatal("fresh check retimestamped original metadata")
	}
}

func TestReadyAdmissionCooldownArrivingDuringReadIsNotBypassed(t *testing.T) {
	o, _ := offlineAdmissionFixture(t)
	storedReadyFixture(t, o, true)
	r := o.runtime
	s := r.owner.store
	h := startIntent(t, r, 706)
	entered := make(chan struct{})
	s.mu.Lock()
	notified := false
	r.now = func() time.Time {
		if !notified && h.probe.session.run != nil && h.probe.session.run.admission != nil {
			notified = true
			s.afterUnlock = append(s.afterUnlock, func() { close(entered) })
		}
		return time.Now()
	}
	s.unlockControl()
	o.artifacts.mu.Lock()
	locked := true
	defer func() {
		if locked {
			o.artifacts.mu.Unlock()
		}
	}()
	done := make(chan error, 1)
	go func() { _, err := o.adapter.acquireAndAdmit(*h.probe); done <- err }()
	<-entered
	s.mu.Lock()
	err := r.policy.restoreFailureUntil(canonicalAdmissionTarget(12), time.Now().Add(time.Minute))
	s.unlockControl()
	if err != nil {
		t.Fatal(err)
	}
	o.artifacts.mu.Unlock()
	locked = false
	if err := <-done; err == nil {
		t.Fatal("read delay bypassed final canonical policy")
	}
	s.mu.Lock()
	pending := r.policy.pending
	target := r.policy.targets[canonicalAdmissionTarget(12)]
	s.unlockControl()
	if pending != 0 || target == nil || target.inFlight != 0 {
		t.Fatal("refused ready promotion leaked pending")
	}
}

func TestReadyAdmissionFreshCheckRevokesOnlyCurrentConcreteFailures(t *testing.T) {
	for _, name := range []string{"private", "404", "credential", "identity", "canonical", "malformed", "empty", "invalid-id-private", "invalid-canonical-private", "missing-branch-private", "transport", "late-private"} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			ctx, cancel := context.WithCancel(intentCaller("operator:ready-check"))
			defer cancel()
			client := probeRefReader{probeMetadataReader: func(context.Context, string, string) (githubclient.Repo, error) {
				repo := metadataRepo()
				if calls.Add(1) == 1 {
					return repo, nil
				}
				switch name {
				case "private":
					repo.Public = false
				case "404":
					return githubclient.Repo{}, githubclient.ErrNotFound
				case "credential":
					return githubclient.Repo{}, githubclient.ErrCredentialPolicy
				case "identity":
					repo.ID++
				case "canonical":
					repo.Name = "renamed"
				case "malformed":
					repo.Owner = "\u212A"
				case "empty":
					return githubclient.Repo{}, nil
				case "invalid-id-private":
					repo.ID, repo.Public = 0, false
				case "invalid-canonical-private":
					repo.Owner, repo.Public = "\u212A", false
				case "missing-branch-private":
					repo.DefaultBranch, repo.Public = "", false
				case "transport":
					return githubclient.Repo{}, errors.New("offline transport failure")
				case "late-private":
					cancel()
					repo.Public = false
				}
				return repo, nil
			}, resolve: func(context.Context, string, string, string) (string, error) { return strings.Repeat("a", 40), nil }}
			o, f := offlineAdmissionCustom(t, nil, nil, client)
			e, _ := storedReadyFixture(t, o, true)
			ledger := controlLedgerBytes(t, f.ledgerPath)
			h, err := o.runtime.BeginIntent(ctx, "ready-fresh-check", "owner", "repo")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := o.adapter.acquireAndAdmit(*h.probe); err == nil {
				t.Fatal("failed fresh check admitted")
			}
			snapshot, err := o.runtime.owner.store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			concrete := name == "private" || name == "404" || name == "credential" || name == "identity" || name == "canonical"
			if concrete {
				if snapshot.Executions[0].State != executionUnavailable || snapshot.Executions[0].Reason != "source_unavailable" {
					t.Fatal("current concrete failure did not revoke historical serving authority")
				}
			} else if !reflect.DeepEqual(snapshot.Executions[0], e) {
				t.Fatal("unverified or late failure changed historical execution")
			}
			if len(o.runtime.queues) != 0 || !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) || o.adapter.gate.Stats().Leases != 0 {
				t.Fatal("fresh check failure leaked capacity, wrote ledger or created queue")
			}
		})
	}
}
