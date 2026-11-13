package walkthrough

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/apimodel"
)

func TestReceiptDigestCoversExactPendingAndReadyHTTPBytes(t *testing.T) {
	runner := &jobRunner{release: make(chan struct{})}
	service, err := NewService(investigationFixture(), runner, jobConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	mux := http.NewServeMux()
	mux.Handle("POST /v1/repos/{owner}/{name}/walkthrough", service.Handler())
	mux.Handle("GET /v1/walkthroughs/{id}", service.Handler())
	send := func(method, route string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequest(method, route, strings.NewReader("{}")))
		return response
	}
	started := send("POST", "/v1/repos/owner/project/walkthrough")
	if started.Code != http.StatusAccepted {
		t.Fatalf("start status %d", started.Code)
	}
	assertReceiptDigest(t, started)
	var job Job
	if err := json.Unmarshal(started.Body.Bytes(), &job); err != nil {
		t.Fatal(err)
	}
	service.mu.Lock()
	service.records[job.ID].Message = "receipt <>&\"\n"
	service.mu.Unlock()
	pending := send("GET", "/v1/walkthroughs/"+job.ID)
	if pending.Code != http.StatusOK || !bytes.Contains(pending.Body.Bytes(), []byte(`\u003c`)) {
		t.Fatal("pending fixture did not retain escaped metadata")
	}
	assertReceiptDigest(t, pending)
	service.mu.Lock()
	service.records[job.ID].Message = ""
	service.mu.Unlock()
	close(runner.release)
	ready := waitJob(t, service, job.ID)
	if ready.State != "ready" {
		t.Fatalf("fixture state %s", ready.State)
	}
	for _, method := range []string{"GET", "POST"} {
		route := "/v1/walkthroughs/" + job.ID
		if method == "POST" {
			route = "/v1/repos/owner/project/walkthrough"
		}
		response := send(method, route)
		if response.Code != http.StatusOK {
			t.Fatalf("ready %s status %d", method, response.Code)
		}
		assertReceiptDigest(t, response)
		var original bytes.Buffer
		if err := json.NewEncoder(&original).Encode(ready); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(response.Body.Bytes(), original.Bytes()) {
			t.Fatal("receipt serialization or newline changed")
		}
	}
	// Even the final HTTP defense must fail before publishing a success digest.
	service.mu.Lock()
	service.records[job.ID].Preview.Description = strings.Repeat("<", maxPublicResponseBytes/6+1)
	service.mu.Unlock()
	for _, route := range []string{"/v1/walkthroughs/" + job.ID, "/v1/walkthroughs/missing"} {
		response := send("GET", route)
		if response.Code < 400 || response.Header().Get("GitTok-Receipt-SHA256") != "" {
			t.Fatal("error carried receipt proof")
		}
	}
	bad := httptest.NewRecorder()
	mux.ServeHTTP(bad, httptest.NewRequest("POST", "/v1/repos/owner/project/walkthrough", strings.NewReader(`{"model":"override"}`)))
	if bad.Code != 400 || bad.Header().Get("GitTok-Receipt-SHA256") != "" {
		t.Fatal("input error carried receipt proof")
	}
}

func assertReceiptDigest(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	body := response.Body.Bytes()
	digest := sha256.Sum256(body)
	if got := response.Header().Get("GitTok-Receipt-SHA256"); got != hex.EncodeToString(digest[:]) {
		t.Fatalf("receipt digest %q does not cover actual bytes", got)
	}
	if response.Header().Get("Content-Length") != strconv.Itoa(len(body)) {
		t.Fatal("declared length differs from encoded buffer")
	}
	if len(body) == 0 || body[len(body)-1] != '\n' || !json.Valid(body) {
		t.Fatal("not a complete JSON response")
	}
	if response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("receipt caching changed")
	}
}

func TestReceiptResponseBoundsIncludeCompleteEnvelope(t *testing.T) {
	job := Job{ID: strings.Repeat("a", 32), State: "queued", Message: "x"}
	base, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	// One existing message byte is replaced; the final newline consumes it.
	job.Message = strings.Repeat("x", maxPublicResponseBytes-len(base))
	encoded, err := encodeReceiptResponse(job)
	if err != nil || len(encoded) != maxPublicResponseBytes {
		t.Fatalf("exact complete-body cap: %d, %v", len(encoded), err)
	}
	job.Message += "x"
	if encoded, err = encodeReceiptResponse(job); !errors.Is(err, errReceiptResponseBounds) || encoded != nil {
		t.Fatal("oversized receipt exposed encoded bytes")
	}
	job.Message = ""
	job.Preview = &apimodel.RepoPreview{Metrics: make([]apimodel.Metric, 10000)}
	if _, err := encodeReceiptResponse(job); err != nil {
		t.Fatal("inclusive collection cap rejected", err)
	}
	job.Preview.Metrics = append(job.Preview.Metrics, apimodel.Metric{})
	if encoded, err = encodeReceiptResponse(job); !errors.Is(err, errReceiptResponseBounds) || encoded != nil {
		t.Fatal("collection overflow exposed encoded bytes")
	}
}
