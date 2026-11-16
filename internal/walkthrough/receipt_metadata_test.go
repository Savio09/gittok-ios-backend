package walkthrough

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

// Decode through the real wire type: before the change these fields disappear.
func withReadyReceiptMetadata(t *testing.T, job Job) Job {
	t.Helper()
	if err := json.Unmarshal([]byte(`{"retry_until":"9999-12-31T23:59:59.999Z","github_id":9223372036854775807}`), &job); err != nil {
		t.Fatal(err)
	}
	return job
}

func TestReceiptMetadataEncodingAndExactBoundary(t *testing.T) {
	job := readySizeFixture(t)
	before, err := encodeReceiptResponse(job)
	if err != nil {
		t.Fatal(err)
	}
	job = withReadyReceiptMetadata(t, job)
	after, err := encodeReceiptResponse(job)
	if err != nil {
		t.Fatal(err)
	}
	if len(after)-len(before) != 73 || !bytes.Contains(after, []byte(`"github_id":9223372036854775807`)) || !bytes.Contains(after, []byte(`"retry_until":"9999-12-31T23:59:59.999Z"`)) {
		t.Fatal("maximum ready metadata did not add exactly 73 wire bytes")
	}
	job.Preview.Sections = []apimodel.Section{{Kind: apimodel.SectionHow, Title: "Limit", Body: "a"}}
	sections, _ := json.Marshal(job.Preview.Sections)
	job.Preview.Sections[0].Body += strings.Repeat("a", maxRenderedSectionsBytes-len(sections))
	job.Preview.Description = "a"
	whole, sectionSize := actualReadyBytes(t, job)
	job.Preview.Description += strings.Repeat("a", maxPublicRemainderBytes-(len(whole)-sectionSize))
	whole, _ = actualReadyBytes(t, job)
	encoded, err := encodeReceiptResponse(job)
	if err != nil || len(encoded) != maxPublicResponseBytes || !bytes.Equal(encoded, whole) {
		t.Fatalf("extended exact-boundary response: bytes=%d err=%v", len(encoded), err)
	}
	job.Preview.Description += "a"
	if encoded, err = encodeReceiptResponse(job); err == nil || encoded != nil {
		t.Fatal("extended +1 response exposed bytes")
	}
	var terminal Job
	if err := json.Unmarshal([]byte(`{"id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","state":"unavailable","reason_code":"source_unavailable","unavailability_kind":"terminal"}`), &terminal); err != nil {
		t.Fatal(err)
	}
	encoded, err = encodeReceiptResponse(terminal)
	if err != nil || !bytes.Contains(encoded, []byte(`"reason_code":"source_unavailable"`)) || !bytes.Contains(encoded, []byte(`"unavailability_kind":"terminal"`)) {
		t.Fatal("terminal receipt metadata lost")
	}
	legacy, err := encodeReceiptResponse(Job{ID: strings.Repeat("a", 32), State: "queued"})
	if err != nil || string(legacy) != "{\"id\":\"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\",\"state\":\"queued\",\"poll_after_ms\":0}\n" {
		t.Fatalf("absent metadata changed legacy bytes: %s %v", legacy, err)
	}
}

func TestReceiptMetadataRejectsBeforeInitialAndCorrectedReview(t *testing.T) {
	for _, revision := range []bool{false, true} {
		name := "initial"
		headroom := 72 // Old envelope fits; the 73-byte metadata makes it exceed by one.
		if revision {
			name = "corrected"
			headroom += 100
		}
		t.Run(name, func(t *testing.T) {
			inv, _, initial, review := legacyRemainderInvestigation(t, maxPublicRemainderBytes-headroom)
			corrected := initial
			corrected.Statements = append([]Statement(nil), initial.Statements...)
			corrected.Statements[0].Text += " " + strings.Repeat("x", 99)
			cfg := engineConfig()
			if revision {
				cfg = revisionConfig()
			}
			ledger := engineLedger(t)
			calls, reviews := 0, 0
			engine, err := NewEngine(cfg, ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				var request responseRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Fatal(err)
				}
				if request.Instructions == reviewerInstructions {
					reviews++
				}
				switch calls {
				case 1:
					return engineHTTP(t, engineCall(t, "submit_story", initial, "initial")), nil
				case 2:
					if revision {
						return engineHTTP(t, engineMessage(t, revisionRejected(review))), nil
					}
					return engineHTTP(t, engineMessage(t, review)), nil
				case 3:
					return engineHTTP(t, engineCall(t, "submit_story", corrected, "corrected")), nil
				case 4:
					return engineHTTP(t, engineMessage(t, review)), nil
				default:
					return nil, ErrProviderUnavailable
				}
			})}))
			if err != nil {
				t.Fatal(err)
			}
			accepted, err := engine.Run(context.Background(), "receipt-metadata-"+name, inv, nil)
			if !errors.Is(err, ErrStoryRejected) || accepted.ID() != "" {
				t.Fatalf("metadata overflow reached acceptance: %v", err)
			}
			wantCalls, wantReviews := 1, 0
			if revision {
				wantCalls, wantReviews = 3, 1
			}
			if calls != wantCalls || reviews != wantReviews {
				t.Fatalf("calls/reviews=%d/%d want%d/%d", calls, reviews, wantCalls, wantReviews)
			}
			if _, err := ledger.Reserve("remaining-metadata-"+name, "proof", 1000000-int64(wantCalls*2)); err != nil {
				t.Fatalf("unused review funds retained: %v", err)
			}
		})
	}
}

func TestReceiptMetadataHTTPDigestIncludesAllAddedFields(t *testing.T) {
	runner := &jobRunner{release: make(chan struct{})}
	close(runner.release)
	service, err := NewService(investigationFixture(), runner, jobConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	job, err := service.Start(context.Background(), "owner", "project")
	if err != nil {
		t.Fatal(err)
	}
	job = waitJob(t, service, job.ID)
	if job.State != "ready" {
		t.Fatal(job.State)
	}
	service.mu.Lock()
	service.records[job.ID].Job = withReadyReceiptMetadata(t, service.records[job.ID].Job)
	service.mu.Unlock()
	mux := http.NewServeMux()
	mux.Handle("GET /v1/walkthroughs/{id}", service.Handler())
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest("GET", "/v1/walkthroughs/"+job.ID, nil))
	if response.Code != 200 || !bytes.Contains(response.Body.Bytes(), []byte(`"retry_until":"9999-12-31T23:59:59.999Z"`)) {
		t.Fatal("extended ready receipt absent")
	}
	assertReceiptDigest(t, response)
}

func TestReceiptMetadataRequiresNewPresentationPolicy(t *testing.T) {
	engine, err := NewEngine(engineConfig(), engineLedger(t))
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err := engine.contentDescriptor(Identity{RepoID: 1, Owner: "owner", Name: "repo", Commit: strings.Repeat("a", 40)}, analysis.DefaultLimits(), strings.Repeat("a", 64), "receipt-metadata")
	if err != nil {
		t.Fatal(err)
	}
	// Captured from the version-3 builder before the metadata-bound change.
	const oldPresentation = "8ac89d765422aadce34a991e391b2cdcd8a7e05abf2b59f40f605b696dde3cad"
	old := descriptor
	old.PresentationSHA256 = oldPresentation
	oldKey, err := contentIdentityKey(old)
	if err != nil {
		t.Fatal(err)
	}
	newKey, err := contentIdentityKey(descriptor)
	if err != nil || descriptor.PresentationSHA256 == oldPresentation || oldKey == newKey {
		t.Fatal("new envelope reused old content identity", err)
	}

	if presentationPolicyVersion != 4 {
		t.Fatal("receipt envelope change retained old presentation policy")
	}
}
