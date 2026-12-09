package walkthrough

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type workerMultiSource struct{ *investigationFake }

func (g workerMultiSource) GetRepo(_ context.Context, owner, name string) (githubclient.Repo, error) {
	repo := g.repo
	repo.Owner = owner
	repo.Name = name
	repo.ID = 12
	if name == "other" {
		repo.ID = 13
	}
	return repo, nil
}
func TestWorkerQueueWaitAndExpiryDoNotRenewAcquisitionOrStartExpiredWork(t *testing.T) {
	for _, elapsed := range []time.Duration{25 * time.Second, 31 * time.Second} {
		t.Run(elapsed.String(), func(t *testing.T) {
			_, base, _, _ := engineInvestigation(t)
			entered, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			var logs diagnosticLog
			o, _ := workerFixture(t, workerMultiSource{base}, nil, func(*http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					close(entered)
					<-release
				}
				return engineHTTP(t, engineMessage(t, map[string]bool{"invalid": true})), nil
			}, slog.New(slog.NewJSONHandler(&logs, nil)))
			first := workerAdmit(t, o, 1)
			<-entered
			start, err := o.runtime.BeginIntent(intentCaller("operator:test"), "second-queued-action", "owner", "other")
			if err != nil {
				t.Fatal(err)
			}
			got, err := o.adapter.acquireAndAdmit(*start.probe)
			if err != nil {
				t.Fatal(err)
			}
			s := o.runtime.owner.store
			s.mu.Lock()
			second := o.runtime.queues[got.observation.intent.ExecutionID]
			if second == nil || second.worker != nil {
				s.unlockControl()
				t.Fatal("worker count was bypassed")
			}
			future := second.created.Add(elapsed)
			o.runtime.now = func() time.Time { return future }
			s.unlockControl()
			if _, _, err := first.handle.Terminate(githubclient.QueueCancelled); err != nil {
				t.Fatal(err)
			}
			close(release)
			waitWorkerClean(t, first)
			e := waitWorkerClean(t, second)
			if elapsed > 30*time.Second {
				checkDiagnosticOutcome(t, logs.text(), second.id, "expired", "queue_expired", false)
				if calls.Load() != 1 || e.State != executionExpired || !e.Started.IsZero() || len(e.Calls) != 0 {
					t.Fatalf("expired worker ran: calls=%d %+v", calls.Load(), e)
				}
			} else {
				if calls.Load() != 2 || e.Started != future || e.Deadline.Sub(e.Started) != 2*time.Minute || second.seed.budget != second.seed.owner.budget {
					t.Fatalf("queue consumed/renewed worker budget: %+v calls=%d", e, calls.Load())
				}
			}
		})
	}
}
func TestWorkerActiveAttachmentAtFullCapacityKeepsWinningSeed(t *testing.T) {
	var logs diagnosticLog
	_, source, _, _ := engineInvestigation(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		close(entered)
		<-release
		return engineHTTP(t, engineMessage(t, map[string]bool{"invalid": true})), nil
	}, slog.New(slog.NewJSONHandler(&logs, nil)))
	q := workerAdmit(t, o, 1)
	<-entered
	seed := q.seed
	var extra []artifactReservation
	defer func() {
		for _, lease := range extra {
			if err := o.artifacts.Release(lease); err != nil {
				t.Error(err)
			}
		}
	}()
	for n := 0; n < 64; n++ {
		lease, err := o.artifacts.Reserve(artifactReservationRequest{ExecutionID: fmt.Sprintf("saturate-%d", n), Generation: 1, ContentKey: strings.Repeat("e", 64), MaximumBytes: maxArtifactEncodedBytes, Deadline: time.Now().Add(time.Minute)})
		if errors.Is(err, errArtifactStoreCapacity) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		extra = append(extra, lease)
	}
	if len(extra) == 64 {
		t.Fatal("fixture did not saturate")
	}
	second := startIntent(t, o.runtime, 993)
	result, err := o.adapter.acquireAndAdmit(*second.probe)
	if err != nil || result.kind != githubclient.AdmissionAttached {
		t.Fatalf("saturated active attach: %+v %v", result, err)
	}
	if q.seed != seed || result.observation.intent.ExecutionID != q.id {
		t.Fatal("attachment replaced owner/seed")
	}
	o.artifacts.mu.Lock()
	leases := len(o.artifacts.leases)
	o.artifacts.mu.Unlock()
	if leases != len(extra)+1 {
		t.Fatal("attachment reserved another artifact")
	}
	close(release)
	waitWorkerClean(t, q)
	if calls.Load() != 1 {
		t.Fatal("attachment dispatched twice")
	}
	checkDiagnosticOutcome(t, logs.text(), q.id, "failed", "provider_response", true)
	if strings.Count(logs.text(), `"msg":"walkthrough_queued"`) != 1 {
		t.Fatal("attachment created duplicate lifecycle")
	}
}
func TestWorkerBlockedPublicationCancellationCannotPublishLateBytes(t *testing.T) {
	_, source, draft, review := engineInvestigation(t)
	calls := 0
	entered, release := make(chan struct{}), make(chan struct{})
	o, _ := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	})
	o.artifacts.testHook = func(at artifactStorePhase, _ *os.File) error {
		if at == artifactBeforeDirectorySync {
			close(entered)
			<-release
		}
		return nil
	}
	q := workerAdmit(t, o, 1)
	<-entered
	status, c, err := q.handle.Terminate(githubclient.QueueCancelled)
	if err != nil || status != githubclient.TerminationPending {
		t.Fatalf("publication stop: %v %v", status, err)
	}
	select {
	case <-c.Done():
		t.Fatal("publication drained before fsync return")
	default:
	}
	close(release)
	e := waitWorkerClean(t, q)
	if e.State != executionCancelled || e.ArtifactID != "" || e.Publication != nil {
		t.Fatalf("late publication resurrected: %+v", e)
	}
	inventory, err := o.artifacts.Inventory()
	if err != nil || len(inventory) != 1 {
		t.Fatalf("durable orphan lost: %v %d", err, len(inventory))
	}
}
