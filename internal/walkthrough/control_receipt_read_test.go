package walkthrough

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type receiptReadSource struct {
	PublicGitHub
	calls atomic.Int32
	poll  func(context.Context, string, string) (githubclient.Repo, error)
}

func (s *receiptReadSource) GetRepo(ctx context.Context, owner, name string) (githubclient.Repo, error) {
	s.calls.Add(1)
	if s.poll != nil {
		return s.poll(ctx, owner, name)
	}
	return s.PublicGitHub.GetRepo(ctx, owner, name)
}
func receiptWorkerFixture(t *testing.T, partial bool, loggers ...*slog.Logger) (*offlineAdmissionOwner, *queuedExecution, *receiptReadSource, controlOwnersFixture) {
	t.Helper()
	_, source, draft, review := engineInvestigation(t)
	if partial {
		source.entries = append(source.entries, githubclient.TreeEntry{Path: "package.json", Type: "blob", Mode: "100644"})
		for n := range draft.Statements {
			for k := range draft.Statements[n].Sources {
				if draft.Statements[n].Sources[k].FileID == "source-2" {
					draft.Statements[n].Sources[k].FileID = "source-3"
				}
			}
		}
	}
	counted := &receiptReadSource{PublicGitHub: source}
	calls := 0
	o, f := workerFixture(t, counted, nil, func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	}, loggers...)
	q := workerAdmit(t, o, 1)
	e := waitWorkerClean(t, q)
	if e.State != executionReady || calls != 2 {
		t.Fatalf("fixture not ready: %+v calls=%d", e, calls)
	}
	if partial && e.Reusable {
		t.Fatal("fixture unexpectedly reusable")
	}
	return o, q, counted, f
}
func decodeDurableReceipt(t *testing.T, response durableReceiptResponse) Job {
	t.Helper()
	var job Job
	if err := json.Unmarshal(response.body, &job); err != nil {
		t.Fatal(err)
	}
	if response.state != job.State {
		t.Fatal("response state disagrees")
	}
	if response.association.receiptID != job.ID || response.association.state != job.State || !validArtifactID(response.association.executionID) {
		t.Fatal("authorized association disagrees with projection")
	}
	if job.State == "ready" {
		if !validArtifactID(response.association.artifactID) {
			t.Fatal("released artifact association missing")
		}
	} else if response.association.artifactID != "" {
		t.Fatal("sanitized receipt retained artifact association")
	}
	return job
}
func TestReceiptReadWorkerArtifactAndPartialUseOriginalSourceFrame(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete", true: "partial"}[partial], func(t *testing.T) {
			o, q, source, _ := receiptWorkerFixture(t, partial)
			s := o.runtime.owner.store
			s.mu.Lock()
			intent := observeIntent(*o.runtime.intentLocked(q.creator.id)).intent
			e := *executionIn(&s.snapshot, q.id)
			s.unlockControl()
			ref := artifactReference{Publication: artifactPublication{ArtifactID: e.ArtifactID, ExecutionID: e.ID, Generation: e.Generation, Deadline: e.Publication.Deadline, VisibilityGeneration: e.Publication.VisibilityGeneration}, ContentKey: e.ContentKey, PayloadSHA256: e.ArtifactSHA256}
			restored, err := o.artifacts.Read(ref, e.Descriptor)
			if err != nil {
				t.Fatal(err)
			}
			a := restored.Accepted
			p, disposition := composePreview(a, restored.SourceSnapshot)
			if disposition != compositionLimitedStorySource {
				t.Fatal("missing story scope")
			}
			expected := Job{ID: intent.ID, State: "ready", Preview: &p, RetryUntil: intent.RetryUntil.UTC().Truncate(time.Millisecond).Format("2006-01-02T15:04:05.000Z"), GitHubID: e.Identity.RepoID}
			want, err := encodeReceiptResponse(expected)
			if err != nil {
				t.Fatal(err)
			}
			before := source.calls.Load()
			source.poll = func(ctx context.Context, owner, name string) (githubclient.Repo, error) {
				current, err := source.PublicGitHub.GetRepo(ctx, owner, name)
				current.Description = "new metadata must never replace original capture"
				current.Stars = 9999999
				return current, err
			}
			response, err := o.readReceipt(intentCaller(intent.Principal), intent.ID)
			if err != nil {
				t.Fatal(err)
			}
			if response.association.receiptID != intent.ID || response.association.executionID != e.ID || response.association.artifactID != e.ArtifactID {
				t.Fatal("released attachment correlation mismatch")
			}
			if response.state != "ready" || !bytes.Equal(response.body, want) {
				t.Fatalf("receipt differs from original accepted source frame: %s", response.body)
			}
			if source.calls.Load() != before+1 {
				t.Fatal("ready read must make exactly one fresh visibility poll")
			}
			if !bytes.Contains(response.body, []byte(`"source_context"`)) || bytes.Contains(response.body, []byte(`"reason_code"`)) || bytes.Contains(response.body, []byte(`"unavailability_kind"`)) {
				t.Fatal("missing context or ready failure metadata")
			}
		})
	}
}
func TestReceiptReadForeignMissingCopiedOwnerDoNoArtifactOrGitHubIO(t *testing.T) {
	o, q, source, _ := receiptWorkerFixture(t, false)
	before := source.calls.Load()
	copyOwner := *o
	cases := []struct {
		owner *offlineAdmissionOwner
		ctx   context.Context
		id    string
		want  error
	}{
		{o, intentCaller("foreign"), q.creator.id, ErrJobUnavailable},
		{o, context.Background(), q.creator.id, ErrJobUnavailable},
		{o, intentCaller("operator:test"), strings.Repeat("f", 32), ErrJobUnavailable},
		{&copyOwner, intentCaller("operator:test"), q.creator.id, errProbeOwner},
	}
	// Any artifact access would block, proving denial occurs before it.
	o.artifacts.mu.Lock()
	defer o.artifacts.mu.Unlock()
	for _, tc := range cases {
		done := make(chan error, 1)
		go func() {
			response, err := tc.owner.readReceipt(tc.ctx, tc.id)
			if len(response.body) != 0 || response.association != (receiptAssociation{}) {
				done <- errors.New("denied read returned bytes")
				return
			}
			done <- err
		}()
		select {
		case err := <-done:
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
		case <-time.After(time.Second):
			t.Fatal("denied read reached artifact lock")
		}
	}
	if source.calls.Load() != before {
		t.Fatal("denied read called GitHub")
	}
}

func TestReceiptReadArtifactFailuresStaySourceFreeWithoutReplay(t *testing.T) {
	for _, mode := range []string{"missing", "corrupt", "policy", "expired"} {
		t.Run(mode, func(t *testing.T) {
			o, q, source, f := receiptWorkerFixture(t, false)
			s := o.runtime.owner.store
			s.mu.Lock()
			e := *executionIn(&s.snapshot, q.id)
			before := cloneControlSnapshot(s.snapshot)
			s.unlockControl()
			switch mode {
			case "missing":
				if err := os.Remove(filepath.Join(f.artifactPath, e.ArtifactID+".json")); err != nil {
					t.Fatal(err)
				}
			case "corrupt":
				if err := os.WriteFile(filepath.Join(f.artifactPath, e.ArtifactID+".json"), []byte(`{}`), 0600); err != nil {
					t.Fatal(err)
				}
			case "policy":
				o.descriptor.PresentationSHA256 = strings.Repeat("f", 64)
			case "expired":
				o.runtime.now = func() time.Time { return e.ArtifactExpires }
			}
			calls := source.calls.Load()
			response, err := o.readReceipt(intentCaller("operator:test"), q.creator.id)
			if err != nil {
				t.Fatal(err)
			}
			job := decodeDurableReceipt(t, response)
			if job.State != "unavailable" || job.UnavailabilityKind != "terminal" || job.Preview != nil {
				t.Fatalf("source escaped %s: %+v", mode, job)
			}
			if source.calls.Load() != calls {
				t.Fatal("unavailable artifact performed GitHub acquisition")
			}
			after, err := s.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Fatal("read changed durable history")
			}
		})
	}
}
func TestReceiptReadMalformedPrivacyTransientAndConcreteRevocationTerminal(t *testing.T) {
	for _, response := range []struct {
		body string
		kind string
	}{
		{`{"id":12,"owner":{"login":"owner"},"name":"repo","default_branch":"main"}`, "transient"},
		{`{"id":12,"owner":{"login":"owner"},"name":"repo","default_branch":"main","private":null}`, "transient"},
		{`{"id":12,"owner":{"login":"owner"},"name":"repo","default_branch":"main","private":true}`, "terminal"},
	} {
		t.Run(response.kind+response.body, func(t *testing.T) {
			o, q, source, _ := receiptWorkerFixture(t, false)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, response.body) }))
			defer server.Close()
			client := githubclient.New("", githubclient.WithBaseURL(server.URL), githubclient.WithMaxRetries(0))
			source.poll = client.GetRepo
			before, err := o.runtime.owner.store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			got, err := o.readReceipt(intentCaller("operator:test"), q.creator.id)
			if err != nil {
				t.Fatal(err)
			}
			job := decodeDurableReceipt(t, got)
			if job.State != "unavailable" || job.Preview != nil || job.UnavailabilityKind != response.kind {
				t.Fatalf("incorrect privacy projection: %+v", job)
			}
			after, err := o.runtime.owner.store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if response.kind == "transient" {
				if job.ReasonCode != "visibility_unverified" || !reflect.DeepEqual(before, after) {
					t.Fatal("malformed visibility mutated history")
				}
			} else {
				if job.ReasonCode != "source_unavailable" || after.Intents[0].State != "unavailable" {
					t.Fatal("revocation did not reread terminal receipt")
				}
				// The original valid artifact is now an orphan and must not restore source.
				calls := source.calls.Load()
				o.artifacts.mu.Lock()
				got, err = o.readReceipt(intentCaller("operator:test"), q.creator.id)
				o.artifacts.mu.Unlock()
				if err != nil || decodeDurableReceipt(t, got).State != "unavailable" || source.calls.Load() != calls {
					t.Fatal("orphan promoted or polled")
				}
			}
		})
	}
}
func TestReceiptReadFinalReleaseRechecksExpiryRevocationAndCancellation(t *testing.T) {
	for _, mode := range []string{"expiry", "revocation", "cancellation", "unrelated-revision", "deferred-cleanup", "attachment-change"} {
		t.Run(mode, func(t *testing.T) {
			o, q, source, _ := receiptWorkerFixture(t, false)
			entered, release := make(chan struct{}), make(chan struct{})
			source.poll = func(ctx context.Context, owner, name string) (githubclient.Repo, error) {
				close(entered)
				<-release
				return source.PublicGitHub.GetRepo(ctx, owner, name)
			}
			s := o.runtime.owner.store
			s.mu.Lock()
			e := *executionIn(&s.snapshot, q.id)
			s.unlockControl()
			var advanced atomic.Bool
			realNow := time.Now
			o.runtime.now = func() time.Time {
				if advanced.Load() {
					return e.ArtifactExpires
				}
				return realNow()
			}
			ctx, cancel := context.WithCancel(intentCaller("operator:test"))
			defer cancel()
			type result struct {
				response durableReceiptResponse
				err      error
			}
			done := make(chan result, 1)
			go func() { r, err := o.readReceipt(ctx, q.creator.id); done <- result{r, err} }()
			<-entered
			switch mode {
			case "expiry":
				advanced.Store(true)
			case "revocation":
				s.mu.Lock()
				err := o.runtime.revokeRepositoriesLocked([]int64{e.Identity.RepoID})
				s.unlockControl()
				if err != nil {
					t.Fatal(err)
				}
			case "attachment-change":
				s.mu.Lock()
				o.runtime.intentLocked(q.creator.id).Interest = "cancelled"
				s.unlockControl()
			case "cancellation":
				cancel()
			case "unrelated-revision":
				startIntent(t, o.runtime, 999)
			case "deferred-cleanup":
				s.mu.Lock()
				s.afterUnlock = append(s.afterUnlock, func() { o.adapter.gate.Stats() })
				// Leave this transaction-owned test callback for final Publish.
				s.mu.Unlock()
			}
			close(release)
			got := <-done
			if mode == "cancellation" {
				if !errors.Is(got.err, context.Canceled) || len(got.response.body) != 0 {
					t.Fatalf("cancel released bytes: %v", got.err)
				}
				return
			}
			if got.err != nil {
				t.Fatal(got.err)
			}
			job := decodeDurableReceipt(t, got.response)
			if mode == "unrelated-revision" || mode == "deferred-cleanup" {
				if job.State != "ready" {
					t.Fatal("unrelated revision fenced receipt")
				}
				return
			}
			if job.Preview != nil || job.State != "unavailable" || job.UnavailabilityKind != "terminal" {
				t.Fatalf("late source release: %+v", job)
			}
		})
	}
}
func TestReceiptReadProjectionFixedWireMetadata(t *testing.T) {
	original := time.Date(2026, 11, 15, 12, 13, 14, 123999999, time.FixedZone("offset", 3600))
	for _, tc := range []struct {
		state, want string
		pending     bool
	}{{"probe", "queued", true}, {"queued", "queued", true}, {"publishing", "reviewing", true}, {"reading", "reading", true}, {"failed", "failed", false}, {"interrupted", "interrupted", false}, {"expired", "unavailable", false}, {"unavailable", "unavailable", false}} {
		i := controlIntent{ID: strings.Repeat("1", 32), State: tc.state, RetryUntil: original, Reason: "interrupted", Identity: &Identity{RepoID: 12}}
		job := receiptProjection(i, original.Add(-time.Hour))
		if job.State != tc.want || (job.PollAfterMS == 1000) != tc.pending || job.RetryUntil != "2026-11-15T11:13:14.123Z" || len(job.RetryUntil) != 24 || job.GitHubID != 12 {
			t.Fatalf("bad projection: %+v", job)
		}
		if job.State == "unavailable" && job.UnavailabilityKind != "terminal" {
			t.Fatal("unavailable lost terminal kind")
		}
	}
	legacy := receiptProjection(controlIntent{State: "interrupted"}, time.Now())
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"retry_until", "github_id", "reason_code", "unavailability_kind"} {
		if bytes.Contains(data, []byte(field)) {
			t.Fatalf("invented legacy metadata %s", data)
		}
	}
}

func TestReceiptReadArtifactPoisonStopsOwner(t *testing.T) {
	o, q, source, f := receiptWorkerFixture(t, false)
	s := o.runtime.owner.store
	s.mu.Lock()
	e := *executionIn(&s.snapshot, q.id)
	s.unlockControl()
	path := filepath.Join(f.artifactPath, e.ArtifactID+".json")
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(path, 0600)
	before := source.calls.Load()
	got, err := o.readReceipt(intentCaller("operator:test"), q.creator.id)
	if !errors.Is(err, errControlStoreUnavailable) || len(got.body) != 0 {
		t.Fatalf("poison released receipt: %v", err)
	}
	if source.calls.Load() != before || o.runtime.ctx.Err() == nil {
		t.Fatal("poison did not stop owner before further source I/O")
	}
}
func TestReceiptReadAbsentHistoricalProvenanceIsUnavailable(t *testing.T) {
	o, q, source, f := receiptWorkerFixture(t, false)
	s := o.runtime.owner.store
	s.mu.Lock()
	e := *executionIn(&s.snapshot, q.id)
	s.unlockControl()
	path := filepath.Join(f.artifactPath, e.ArtifactID+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var envelope artifactEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.Fatal(err)
	}
	envelope.Payload.Acquisition = artifactAcquisition{State: "absent"}
	envelope.Payload.Reusable = false
	envelope.Payload.SourceSHA256 = artifactSourceDigest(envelope.Payload)
	payload, err := json.Marshal(envelope.Payload)
	if err != nil {
		t.Fatal(err)
	}
	envelope.SHA256 = sha256Digest(payload)
	data, err = json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	candidate := cloneControlSnapshot(s.snapshot)
	updated := executionIn(&candidate, q.id)
	updated.ArtifactSHA256 = envelope.SHA256
	updated.Publication.PayloadSHA256 = envelope.SHA256
	updated.Reusable = false
	err = s.commitRuntimeSnapshotLocked(s.snapshot.Revision, candidate)
	s.unlockControl()
	if err != nil {
		t.Fatal(err)
	}
	ref := artifactReference{Publication: envelope.Payload.Publication, ContentKey: e.ContentKey, PayloadSHA256: envelope.SHA256}
	restored, err := o.artifacts.Read(ref, e.Descriptor)
	if err != nil || restored.Accepted.capsule.inputs.Bundle.provenance != nil {
		t.Fatalf("absent fixture invalid: %v", err)
	}
	before := source.calls.Load()
	got, err := o.readReceipt(intentCaller("operator:test"), q.creator.id)
	if err != nil {
		t.Fatal(err)
	}
	job := decodeDurableReceipt(t, got)
	if job.State != "unavailable" || job.UnavailabilityKind != "terminal" || job.Preview != nil || source.calls.Load() != before {
		t.Fatal("invented provenance or refreshed historical metadata")
	}
}
