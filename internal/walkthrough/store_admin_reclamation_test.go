package walkthrough

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func reclaimAdminOptions(t *testing.T, f controlOwnersFixture) StoreAdminOptions {
	t.Helper()
	s := reconciledFixtureSnapshot(t, f)
	return StoreAdminOptions{Operation: StoreAdminReclaimArtifacts, DeclareHistoryComplete: true, LedgerPath: f.ledgerPath, ArtifactDirectory: f.artifactPath, ControlPath: f.path, ExpectedLedgerID: s.LedgerID, ExpectedArtifactID: s.ArtifactStoreID, WindowID: ".control-test", MaxWindowMicros: 10000, MaxReservations: 1024}
}
func TestReclaimAdminRestoresCapacityAndRetainedKeysNeverDispatchThroughHTTP(t *testing.T) {
	o, q, source, f := receiptWorkerFixture(t, false)
	cfg := offlineAdmissionConfig{LedgerPath: f.ledgerPath, ArtifactPath: f.artifactPath, ControlPath: f.path, LedgerLimits: generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, Engine: o.workers.engine.cfg, Acquisition: o.adapter.limits, Admission: o.runtime.policy.limits, Visibility: githubclient.DefaultVisibilityLimits(), MaxJobs: 8, QueueTimeout: 30 * time.Second, SourcePolicySHA256: strings.Repeat("a", 64), OperatorRevision: "offline-v1"}
	started := startIntent(t, o.runtime, 2)
	shared, err := o.adapter.acquireAndAdmit(*started.probe)
	if err != nil || shared.observation.intent.State != "ready" {
		t.Fatalf("sharing %v %+v", err, shared)
	}
	original, err := o.readReceipt(intentCaller("operator:test"), q.creator.id)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, _ := o.runtime.owner.store.Snapshot()
	originalCalls := snapshot.Executions[0].Calls
	if err = o.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	// First no-op through the real facade preserves an unexpired artifact byte-for-byte.
	options := reclaimAdminOptions(t, f)
	result, err := AdministerStore(options)
	if err != nil || result.Reclamation.DeletedFiles != 0 || result.Reclamation.DetachedExecutions != 0 {
		t.Fatalf("unexpired %+v %v", result, err)
	}
	provider := new(atomic.Int32)
	reopen := func() *offlineAdmissionOwner {
		t.Helper()
		next, err := openOfflineWorkerOwner(context.Background(), offlineWorkerConfig{Admission: cfg, Workers: 1}, source, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
			provider.Add(1)
			return nil, errors.New("unexpected provider dispatch")
		})}))
		if err != nil {
			t.Fatal(err)
		}
		return next
	}
	o2 := reopen()
	freshBefore := source.calls.Load()
	same, err := o2.readReceipt(intentCaller("operator:test"), q.creator.id)
	if err != nil || !bytes.Equal(same.body, original.body) || source.calls.Load() != freshBefore+1 {
		t.Fatal("unexpired content/hash or visibility changed")
	}
	if err = o2.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Shorten only the committed fixture TTL; real accepted artifact and paid call
	// evidence were produced above by the worker using an in-memory transport.
	snapshot = reconciledFixtureSnapshot(t, f)
	snapshot.Executions[0].ArtifactExpires = snapshot.Executions[0].Updated.Add(time.Nanosecond)
	snapshot.Intents[1].Interest = "cancelled"
	writeReconciledFixture(t, f, snapshot)
	recent := reclaimFile(t, f, strings.Repeat("e", 32)+".pending", time.Now())
	future := reclaimFile(t, f, strings.Repeat("f", 32)+".json", time.Now().Add(time.Hour))
	// Reach the exact physical byte cap with private sparse garbage (no content
	// allocation), while keeping every file below the existing per-file cap.
	entries, err := os.ReadDir(f.artifactPath)
	if err != nil {
		t.Fatal(err)
	}
	remaining := maxArtifactStoreBytes
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		remaining -= info.Size()
	}
	for n := 0; remaining > 0; n++ {
		size := int64(maxArtifactEncodedBytes)
		if remaining < size {
			size = remaining
		}
		p := filepath.Join(f.artifactPath, fmt.Sprintf("%032x.pending", 100+n))
		file, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			t.Fatal(err)
		}
		err = file.Truncate(size)
		err = errors.Join(err, file.Close())
		if err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-25 * time.Hour)
		if err = os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		remaining -= size
	}
	a, err := openArtifactStore(f.artifactPath, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	request := artifactReservationFixture(1024)
	request.Deadline = time.Now().Add(time.Minute)
	if _, err = a.Reserve(request); !errors.Is(err, errArtifactStoreCapacity) {
		t.Fatalf("fixture not saturated: %v", err)
	}
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	ledgerBefore := controlLedgerBytes(t, f.ledgerPath)
	result, err = AdministerStore(options)
	if err != nil {
		t.Fatal(err)
	}
	if result.Reclamation.DetachedExecutions != 1 || result.Reclamation.DeletedFiles < 2 || result.Reclamation.RetainedFiles == nil || *result.Reclamation.RetainedFiles != 2 {
		t.Fatalf("reclamation %+v", result)
	}
	for _, path := range []string{recent, future} {
		if _, err = os.Stat(path); err != nil {
			t.Fatal("young orphan deleted")
		}
	}
	if !bytes.Equal(ledgerBefore, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("reclamation changed ledger")
	}
	after := reconciledFixtureSnapshot(t, f)
	if len(after.Intents) != 2 || !reflect.DeepEqual(originalCalls, after.Executions[0].Calls) {
		t.Fatal("lost receipts/call outcomes")
	}
	a, err = openArtifactStore(f.artifactPath, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := a.Reserve(request)
	if err != nil {
		t.Fatalf("capacity still unavailable: %v", err)
	}
	if err = a.Release(reservation); err != nil {
		t.Fatal(err)
	}
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	o3 := reopen()
	defer o3.Close(context.Background())
	service, err := newDurableService(o3)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("POST /v1/repos/{owner}/{name}/walkthrough", service.Handler())
	mux.Handle("GET /v1/walkthroughs/{id}", service.Handler())
	freshBefore = source.calls.Load()
	for n, i := range after.Intents {
		for _, method := range []string{"POST", "GET"} {
			route := "/v1/repos/owner/repo/walkthrough"
			if method == "GET" {
				route = "/v1/walkthroughs/" + i.ID
			}
			req := httptest.NewRequest(method, route, strings.NewReader("{}"))
			req = req.WithContext(intentCaller("operator:test"))
			key := "action-key-0000000000000001"
			if i.ID == shared.observation.intent.ID {
				key = "action-key-0000000000000002"
			}
			req.Header.Set("Idempotency-Key", key)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(reclaimDeadlineRecorder{rec}, req)
			var job Job
			if err = json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusOK || job.ID != i.ID || job.State != "unavailable" || job.ReasonCode != "artifact_expired" || job.Preview != nil {
				t.Fatalf("retry%d %s: %d %s", n, method, rec.Code, rec.Body.String())
			}
			assertReceiptDigest(t, rec)
		}
	}
	if provider.Load() != 0 || source.calls.Load() != freshBefore {
		t.Fatal("old key caused external work")
	}
}

func TestReclaimAdminRefusesIncompleteUnsafeOrOwnedStores(t *testing.T) {
	for _, kind := range []string{"declaration", "missing-control", "pending-control", "wrong-ledger", "wrong-artifact", "collision", "symlink", "hardlink", "unknown-entry", "ledger-owner", "artifact-owner", "control-owner", "old-accounting"} {
		t.Run(kind, func(t *testing.T) {
			f, s, now := reclaimFixture(t, false)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if err := f.artifacts.Close(); err != nil {
				t.Fatal(err)
			}
			if err := f.ledger.Close(); err != nil {
				t.Fatal(err)
			}
			options := reclaimAdminOptions(t, f)
			path := reclaimFile(t, f, strings.Repeat("1", 32)+".pending", now.Add(-25*time.Hour))
			before := controlLedgerBytes(t, f.ledgerPath)
			switch kind {
			case "declaration":
				options.DeclareHistoryComplete = false
			case "missing-control":
				if err := os.Rename(f.path, f.path+".saved"); err != nil {
					t.Fatal(err)
				}
			case "pending-control":
				if err := os.WriteFile(f.path+".pending", []byte("uncertain"), 0600); err != nil {
					t.Fatal(err)
				}
			case "wrong-ledger":
				options.ExpectedLedgerID = strings.Repeat("f", 32)
			case "wrong-artifact":
				options.ExpectedArtifactID = strings.Repeat("f", 32)
			case "collision":
				options.ControlPath = options.LedgerPath
			case "symlink":
				if err := os.Symlink(path, filepath.Join(f.artifactPath, strings.Repeat("2", 32)+".json")); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(path, filepath.Join(f.artifactPath, strings.Repeat("2", 32)+".json")); err != nil {
					t.Fatal(err)
				}
			case "unknown-entry":
				if err := os.WriteFile(filepath.Join(f.artifactPath, "unknown"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "ledger-owner":
				l, err := generation.OpenLedger(f.ledgerPath, generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, time.Now)
				if err != nil {
					t.Fatal(err)
				}
				defer l.Close()
			case "artifact-owner":
				a, err := openArtifactStore(f.artifactPath, time.Now)
				if err != nil {
					t.Fatal(err)
				}
				defer a.Close()
			case "control-owner":
				root, err := openControlRoot(f.path)
				if err != nil {
					t.Fatal(err)
				}
				defer root.Close()
				root.lock, err = root.root.OpenFile(root.name+".lock", os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				if err = syscall.Flock(int(root.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
					t.Fatal(err)
				}
			case "old-accounting":
				snapshot := reconciledFixtureSnapshot(t, f)
				snapshot.Accounting.Entries = []controlAccountingObservation{{Key: strings.Repeat("a", 64), MaximumMicros: 1, ReviewRequired: true, GlobalReviewRequired: true}}
				writeReconciledFixture(t, f, snapshot)
			}
			if _, err := AdministerStore(options); err == nil {
				t.Fatal("accepted invalid recovery boundary")
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatal("deleted without proof")
			}
			if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("changed ledger")
			}
		})
	}
}

// The handler owns deadlines on this bounded in-memory transport; no listener.
type reclaimDeadlineRecorder struct{ *httptest.ResponseRecorder }

func (reclaimDeadlineRecorder) SetReadDeadline(time.Time) error  { return nil }
func (reclaimDeadlineRecorder) SetWriteDeadline(time.Time) error { return nil }
