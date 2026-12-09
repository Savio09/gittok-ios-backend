package walkthrough

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

// These are the exact previous canonical policy preimages, not a new policy
// override in production. This historical source1/builder7 boundary is retained
// alongside the later selection-policy boundary below.
func previousContributionPolicy(t *testing.T, limits analysis.Limits) (string, string) {
	t.Helper()
	raw, err := json.Marshal(struct {
		Version, Builder int
		Limits           analysis.Limits
	}{1, 7, limits})
	if err != nil {
		t.Fatal(err)
	}
	source := sha256Digest(raw)
	raw, err = json.Marshal(struct {
		Version            int
		BuilderVersion     int
		SourcePolicySHA256 string
	}{2, 7, source})
	if err != nil {
		t.Fatal(err)
	}
	return source, sha256Digest(raw)
}

func TestContributionPolicyUpgradeRetainsOldSelectedAndAbsentReceiptHistory(t *testing.T) {
	for _, tc := range []struct {
		predecessor string
		selected    bool
	}{
		{"source1-builder7", false}, {"source1-builder7", true},
		{"selection1-source2-builder8", false}, {"selection1-source2-builder8", true},
		{"file-refusal-source3-builder9", false}, {"file-refusal-source3-builder9", true},
		{"standalone-source3-builder10", false}, {"standalone-source3-builder10", true},
	} {
		predecessor, selected := tc.predecessor, tc.selected
		name := "absent"
		if selected {
			name = "selected"
		}
		t.Run(predecessor+"/"+name, func(t *testing.T) {
			_, g, draft, review := engineInvestigation(t)
			transport := &composeTransport{g: g, commit: strings.Repeat("a", 40)}
			sourceService := analysis.NewPublicService(githubclient.WithHTTPClient(&http.Client{Transport: transport}), githubclient.WithMaxRetries(0))
			acquired, err := sourceService.Acquire(context.Background(), g.repo.Owner, g.repo.Name)
			if err != nil {
				t.Fatal(err)
			}
			source, ok := acquired.SourceSnapshot()
			if !ok {
				t.Fatal("missing actual selected source")
			}
			policy, err := analysis.SourceSnapshotPolicySHA256(analysis.DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			calls := new(atomic.Int32)
			o, f := workerFixture(t, g, func(cfg *offlineAdmissionConfig) { cfg.SourcePolicySHA256 = policy }, func(*http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
				}
				return engineHTTP(t, engineMessage(t, review)), nil
			})
			q := workerAdmit(t, o, 1)
			e := waitWorkerClean(t, q)
			if e.State != executionReady || calls.Load() != 2 {
				t.Fatal("actual worker did not publish")
			}
			cfg := offlineAdmissionConfig{LedgerPath: f.ledgerPath, ArtifactPath: f.artifactPath, ControlPath: f.path, LedgerLimits: generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, Engine: o.workers.engine.cfg, Acquisition: o.adapter.limits, Admission: o.runtime.policy.limits, Visibility: githubclient.DefaultVisibilityLimits(), MaxJobs: 8, QueueTimeout: 30 * time.Second, SourcePolicySHA256: policy, OperatorRevision: "offline-v1"}
			if _, err = o.ledger.Reserve("historical-unknown", "responses-v1-1", 20); err != nil {
				t.Fatal(err)
			}
			if err = o.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			artifactPath := filepath.Join(f.artifactPath, e.ArtifactID+".json")
			var envelope artifactEnvelope
			if err = json.Unmarshal(mustControlBytes(t, artifactPath), &envelope); err != nil {
				t.Fatal(err)
			}
			if selected {
				envelope.Payload.Analysis, err = makeArtifactAnalysis(&source, e.Identity, e.Descriptor, envelope.Payload.AcceptedAt)
				if err != nil {
					t.Fatal(err)
				}
			}
			// Establish a real currently valid artifact before applying only historical
			// compatibility preimages to the canonical fixture; calls/source stay intact.
			if _, err = validateArtifactPayload(envelope.Payload, e.Descriptor, time.Now()); err != nil {
				t.Fatal(err)
			}
			oldSource, oldAnalysis := previousContributionPolicy(t, analysis.DefaultLimits())
			oldAcquisition := sha256Digest(mustControlBytes(t, "testdata/contribution_selection_policy/acquisition1.json"))
			if predecessor == "selection1-source2-builder8" {
				oldSource = sha256Digest(mustControlBytes(t, "testdata/contribution_selection_policy/source2_builder8.json"))
				oldAnalysis = sha256Digest(mustControlBytes(t, "testdata/contribution_selection_policy/analysis2_builder8.json"))
				if oldAcquisition == e.Descriptor.AcquisitionSHA256 {
					t.Fatal("selection acquisition policy did not change")
				}
			}
			if predecessor == "file-refusal-source3-builder9" {
				oldAcquisition = sha256Digest(mustControlBytes(t, "testdata/file_refusal_policy/acquisition2.json"))
				oldSource = sha256Digest(mustControlBytes(t, "testdata/file_refusal_policy/source3_builder9.json"))
				oldAnalysis = sha256Digest(mustControlBytes(t, "testdata/file_refusal_policy/analysis2_builder9.json"))
				if oldAcquisition != sha256Digest(mustControlBytes(t, "testdata/standalone_documents_policy/acquisition2.json")) {
					t.Fatal("historical publication repair changed acquisition")
				}
			}
			if predecessor == "standalone-source3-builder10" {
				oldAcquisition = sha256Digest(mustControlBytes(t, "testdata/standalone_documents_policy/acquisition2.json"))
				oldSource = sha256Digest(mustControlBytes(t, "testdata/standalone_documents_policy/source3_builder10.json"))
				oldAnalysis = sha256Digest(mustControlBytes(t, "testdata/standalone_documents_policy/analysis2_builder10.json"))
				if oldAcquisition == e.Descriptor.AcquisitionSHA256 {
					t.Fatal("standalone acquisition identity reused")
				}
			}

			if oldSource == policy || oldAnalysis == e.Descriptor.AnalysisSHA256 {
				t.Fatal("policy did not change")
			}
			oldDescriptor := e.Descriptor
			oldDescriptor.AnalysisSHA256 = oldAnalysis
			oldDescriptor.AcquisitionSHA256 = oldAcquisition
			oldKey, err := contentIdentityKey(oldDescriptor)
			if err != nil {
				t.Fatal(err)
			}
			if oldKey == e.ContentKey {
				t.Fatal("old content key reused")
			}
			envelope.Payload.Descriptor = oldDescriptor
			envelope.Payload.ContentKey = oldKey
			if selected && predecessor == "standalone-source3-builder10" {
				// Literal source was acquired by the exact predecessor in an isolated
				// baseline checkout. Never retag newly selected files into old history.
				frozen := mustControlBytes(t, "testdata/standalone_documents_policy/worker_source3_builder10.json")
				envelope.Payload.Analysis = artifactAnalysis{State: "snapshot", PolicySHA256: oldSource, Snapshot: frozen}
			} else if selected {
				var snapshot struct {
					Payload json.RawMessage `json:"payload"`
					SHA256  string          `json:"sha256"`
				}
				if err = json.Unmarshal(envelope.Payload.Analysis.Snapshot, &snapshot); err != nil {
					t.Fatal(err)
				}
				needle := []byte(`"policy_sha256":"` + policy + `"`)
				if bytes.Count(snapshot.Payload, needle) != 1 {
					t.Fatal("ambiguous policy preimage")
				}
				snapshot.Payload = bytes.Replace(snapshot.Payload, needle, []byte(`"policy_sha256":"`+oldSource+`"`), 1)
				snapshot.SHA256 = sha256Digest(snapshot.Payload)
				envelope.Payload.Analysis.Snapshot, err = json.Marshal(snapshot)
				if err != nil {
					t.Fatal(err)
				}
				envelope.Payload.Analysis.PolicySHA256 = oldSource
			}
			raw, err := json.Marshal(envelope.Payload)
			if err != nil {
				t.Fatal(err)
			}
			envelope.SHA256 = sha256Digest(raw)
			oldArtifact, err := json.Marshal(envelope)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(artifactPath, oldArtifact, 0600); err != nil {
				t.Fatal(err)
			}
			snapshot := reconciledFixtureSnapshot(t, f)
			for n := range snapshot.Executions {
				x := &snapshot.Executions[n]
				if x.ID == e.ID {
					x.Descriptor = oldDescriptor
					x.ContentKey = oldKey
					x.ArtifactSHA256 = envelope.SHA256
					x.Publication.PayloadSHA256 = envelope.SHA256
				}
			}
			for n := range snapshot.Intents {
				i := &snapshot.Intents[n]
				if i.ExecutionID == e.ID {
					d := oldDescriptor
					i.Descriptor = &d
					i.ContentKey = oldKey
				}
			}
			writeReconciledFixture(t, f, snapshot)
			financial := controlLedgerBytes(t, f.ledgerPath)
			forbidden := new(atomic.Int32)
			counted := &receiptReadSource{PublicGitHub: g, poll: func(context.Context, string, string) (githubclient.Repo, error) {
				forbidden.Add(1)
				return githubclient.Repo{}, errors.New("unexpected source acquisition")
			}}
			reopened, err := openOfflineWorkerOwner(context.Background(), offlineWorkerConfig{Admission: cfg, Workers: 1}, counted, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
				forbidden.Add(1)
				return nil, errors.New("unexpected replacement dispatch")
			})}))
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close(context.Background())
			before, err := reopened.runtime.owner.store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			controlBytes := mustControlBytes(t, f.path)
			holds := reopened.runtime.owner.store.accountingBarriers.GlobalKeys()
			if len(holds) != 1 {
				t.Fatal("unknown accounting barrier lost")
			}
			service, err := newDurableService(reopened)
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			mux.Handle("POST /v1/repos/{owner}/{name}/walkthrough", service.Handler())
			mux.Handle("GET /v1/walkthroughs/{id}", service.Handler())
			for _, method := range []string{"GET", "POST"} {
				route := "/v1/walkthroughs/" + q.creator.id
				if method == "POST" {
					route = "/v1/repos/owner/repo/walkthrough"
				}
				req := httptest.NewRequest(method, route, strings.NewReader("{}"))
				req = req.WithContext(intentCaller("operator:test"))
				req.Header.Set("Idempotency-Key", "action-key-0000000000000001")
				rec := httptest.NewRecorder()
				mux.ServeHTTP(reclaimDeadlineRecorder{rec}, req)
				var job Job
				if err = json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
					t.Fatal(err)
				}
				if rec.Code != 200 || job.ID != q.creator.id || job.State != "unavailable" || job.ReasonCode != "artifact_unavailable" || job.Preview != nil {
					t.Fatalf("old policy retry: %d %s", rec.Code, rec.Body.String())
				}
				assertReceiptDigest(t, rec)
			}
			after, _ := reopened.runtime.owner.store.Snapshot()
			if !bytes.Equal(controlBytes, mustControlBytes(t, f.path)) || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(holds, reopened.runtime.owner.store.accountingBarriers.GlobalKeys()) || !bytes.Equal(financial, controlLedgerBytes(t, f.ledgerPath)) || !bytes.Equal(oldArtifact, mustControlBytes(t, artifactPath)) || forbidden.Load() != 0 || calls.Load() != 2 {
				t.Fatal("old key changed history, bytes, charges or caused work")
			}
		})
	}
}

func TestContributionCompositionRetainsGuidanceAndNarrativeSeparation(t *testing.T) {
	accepted, source, transport, g := composeFixture(t, 3)
	before, reads := transport.calls, len(g.reads)
	for _, selected := range []bool{true, false} {
		var pointer *analysis.SourceSnapshot
		if selected {
			pointer = &source
		}
		p, _ := composePreview(accepted, pointer)
		if !reflect.DeepEqual(p.Sections, accepted.Sections()) {
			t.Fatal("contribution changed accepted narrative")
		}
		found := false
		for _, s := range p.SourceContext.Sections {
			if s.Title == "Contribution documents" {
				found = true
				if s.Kind != "decision" {
					t.Fatal("contribution hijacked setup/handoff")
				}
				if selected && (len(s.Claims) != 1 || s.Claims[0].Source.Ref != "CONTRIBUTING.md") {
					t.Fatalf("selected guide lost %+v", s)
				}
			}
		}
		if !found {
			t.Fatal("missing contribution availability")
		}
	}
	if transport.calls != before || len(g.reads) != reads {
		t.Fatal("composition acquired source")
	}
	p := composeFrame(accepted.Identity(), preview.Input{}, compositionMetadataOnly)
	if !strings.Contains(p.SourceContext.Sections[0].Body, "Contribution guidance is unavailable in the inspected sources.") {
		t.Fatal("metadata fallback omitted guidance availability")
	}
}

func TestContributionSelectionChangesOnlyAcquisitionAndAnalysisPolicy(t *testing.T) {
	var prior contentIdentityDescriptor
	raw := mustControlBytes(t, "testdata/contribution_selection_policy/descriptor1.json")
	if err := json.Unmarshal(raw, &prior); err != nil {
		t.Fatal(err)
	}
	engine, err := NewEngine(engineConfig(), engineLedger(t))
	if err != nil {
		t.Fatal(err)
	}
	policy, err := analysis.SourceSnapshotPolicySHA256(analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	current, err := engine.contentDescriptor(prior.Identity, analysis.DefaultLimits(), policy, "release-1")
	if err != nil {
		t.Fatal(err)
	}
	if current.AcquisitionSHA256 == prior.AcquisitionSHA256 || current.AnalysisSHA256 == prior.AnalysisSHA256 {
		t.Fatal("selection reuse policy unchanged")
	}
	if prior.AcquisitionSHA256 != sha256Digest(mustControlBytes(t, "testdata/contribution_selection_policy/acquisition1.json")) || prior.AnalysisSHA256 != sha256Digest(mustControlBytes(t, "testdata/contribution_selection_policy/analysis2_builder8.json")) {
		t.Fatal("prior descriptor/preimage mismatch")
	}
	current.AcquisitionSHA256, current.AnalysisSHA256 = prior.AcquisitionSHA256, prior.AnalysisSHA256
	if current != prior {
		t.Fatal("unrelated generation/presentation/identity policy changed")
	}
}

func TestContributionReservationInvestigationStillWithholdsSecretContent(t *testing.T) {
	g := investigationFixture()
	g.entries = append(g.entries, githubclient.TreeEntry{Path: "CONTRIBUTING.md", Type: "blob", Mode: "100644"})
	g.files["CONTRIBUTING.md"] = "# Guide\n\n" + "gh" + "p_" + strings.Repeat("x", 36) + "\n"
	investigation, err := BeginInvestigation(context.Background(), g, "owner", "project", analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer investigation.Close()
	if err = investigation.Seed(); err != nil {
		t.Fatal(err)
	}
	if _, err = investigation.Read("CONTRIBUTING.md"); !errors.Is(err, ErrSourceUnavailable) {
		t.Fatal("secret guide became evidence", err)
	}
	for _, f := range investigation.Snapshot().Files {
		if f.Path == "CONTRIBUTING.md" {
			t.Fatal("withheld guide retained")
		}
	}
	count := 0
	for _, p := range g.reads {
		if p == "CONTRIBUTING.md" {
			count++
		}
	}
	if count != 1 {
		t.Fatal("withheld guide was retried", count)
	}
}

func TestFileRefusalHistoricalChangeOnlyAnalysisCompatibility(t *testing.T) {
	var prior contentIdentityDescriptor
	if err := json.Unmarshal(mustControlBytes(t, "testdata/file_refusal_policy/descriptor2.json"), &prior); err != nil {
		t.Fatal(err)
	}
	engine, err := NewEngine(engineConfig(), engineLedger(t))
	if err != nil {
		t.Fatal(err)
	}
	source, err := analysis.SourceSnapshotPolicySHA256(analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	current, err := engine.contentDescriptor(prior.Identity, analysis.DefaultLimits(), source, "release-1")
	if err != nil {
		t.Fatal(err)
	}
	if current.AnalysisSHA256 == prior.AnalysisSHA256 {
		t.Fatal("old analysis identity reused")
	}
	if prior.AcquisitionSHA256 != sha256Digest(mustControlBytes(t, "testdata/file_refusal_policy/acquisition2.json")) || prior.AnalysisSHA256 != sha256Digest(mustControlBytes(t, "testdata/file_refusal_policy/analysis2_builder9.json")) {
		t.Fatal("prior descriptor/preimage mismatch")
	}
	// Compare the publication-refusal boundary with its frozen successor;
	// current standalone selection intentionally changes acquisition afterward.
	repaired := current
	repaired.AcquisitionSHA256 = sha256Digest(mustControlBytes(t, "testdata/standalone_documents_policy/acquisition2.json"))
	repaired.AnalysisSHA256 = sha256Digest(mustControlBytes(t, "testdata/standalone_documents_policy/analysis2_builder10.json"))
	if repaired.AnalysisSHA256 == prior.AnalysisSHA256 {
		t.Fatal("historical repair did not change analysis")
	}
	repaired.AnalysisSHA256 = prior.AnalysisSHA256
	if repaired != prior {
		t.Fatal("historical publication refusal changed non-analysis descriptor fields")
	}
}

func TestStandaloneDocumentsChangeOnlyAcquisitionAndAnalysisCompatibility(t *testing.T) {
	var prior contentIdentityDescriptor
	if err := json.Unmarshal(mustControlBytes(t, "testdata/file_refusal_policy/descriptor2.json"), &prior); err != nil {
		t.Fatal(err)
	}
	// Identity, generation and presentation are unchanged across these source-only increments.
	prior.AcquisitionSHA256 = sha256Digest(mustControlBytes(t, "testdata/standalone_documents_policy/acquisition2.json"))
	prior.AnalysisSHA256 = sha256Digest(mustControlBytes(t, "testdata/standalone_documents_policy/analysis2_builder10.json"))
	engine, err := NewEngine(engineConfig(), engineLedger(t))
	if err != nil {
		t.Fatal(err)
	}
	source, err := analysis.SourceSnapshotPolicySHA256(analysis.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	current, err := engine.contentDescriptor(prior.Identity, analysis.DefaultLimits(), source, "release-1")
	if err != nil {
		t.Fatal(err)
	}
	if current.AcquisitionSHA256 == prior.AcquisitionSHA256 || current.AnalysisSHA256 == prior.AnalysisSHA256 {
		t.Fatal("old standalone policies reused")
	}
	current.AcquisitionSHA256, current.AnalysisSHA256 = prior.AcquisitionSHA256, prior.AnalysisSHA256
	if current != prior {
		t.Fatal("unrelated descriptor fields changed")
	}
}
