package walkthrough

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestReclaimProcessCutsRestartWithTerminalKeysAndVerifiedNamespace(t *testing.T) {
	for _, cut := range []string{"before_remove", "after_remove"} {
		t.Run(cut, func(t *testing.T) {
			o, _, _, f := receiptWorkerFixture(t, false)
			if err := o.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			snapshot := reconciledFixtureSnapshot(t, f)
			snapshot.Executions[0].ArtifactExpires = snapshot.Executions[0].Updated.Add(time.Nanosecond)
			writeReconciledFixture(t, f, snapshot)
			before := controlLedgerBytes(t, f.ledgerPath)
			run := func(mode string) ([]byte, error) {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReclaimProcessChild$")
				cmd.Env = append(os.Environ(), "RECLAMATION_TEST_CHILD="+mode, "RECLAMATION_TEST_LEDGER="+f.ledgerPath, "RECLAMATION_TEST_ARTIFACTS="+f.artifactPath, "RECLAMATION_TEST_CONTROL="+f.path, "RECLAMATION_TEST_CUT="+cut)
				return cmd.CombinedOutput()
			}
			output, err := run("cut")
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 73 {
				t.Fatalf("child did not reach cut: %v %s", err, output)
			}
			after := reconciledFixtureSnapshot(t, f)
			if after.Executions[0].State != executionUnavailable || after.Executions[0].Reason != "artifact_expired" || after.Intents[0].KeyDigest != snapshot.Intents[0].KeyDigest {
				t.Fatal("crash lost terminal receipt")
			}
			output, err = run("verify")
			if err != nil {
				t.Fatalf("restart verification: %v %s", err, output)
			}
			if !bytes.Equal(before, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("crash/restart changed accounting")
			}
		})
	}
}

func TestReclaimProcessChild(t *testing.T) {
	mode := os.Getenv("RECLAMATION_TEST_CHILD")
	if mode == "" {
		t.Skip("subprocess helper")
	}
	f := controlOwnersFixture{ledgerPath: os.Getenv("RECLAMATION_TEST_LEDGER"), artifactPath: os.Getenv("RECLAMATION_TEST_ARTIFACTS"), path: os.Getenv("RECLAMATION_TEST_CONTROL")}
	limits := generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}
	var err error
	f.ledger, err = generation.OpenLedger(f.ledgerPath, limits, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	f.artifacts, err = openArtifactStore(f.artifactPath, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	s, err := openReconciledControlStore(f.path, f.ledger, f.artifacts, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	cut := os.Getenv("RECLAMATION_TEST_CUT")
	if mode == "cut" {
		f.artifacts.testHook = func(phase artifactStorePhase, _ *os.File) error {
			if string(phase) == cut {
				os.Exit(73)
			}
			return nil
		}
		_, err = s.reclaimArtifacts(time.Now().UTC())
		t.Fatalf("cut not reached: %v", err)
	}
	if mode != "verify" {
		t.Fatal("unknown child mode")
	}
	result, err := s.reclaimArtifacts(time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	want := 0
	if cut == "before_remove" {
		want = 1
	}
	if result.DetachedExecutions != 0 || result.DeletedFiles != 0 || result.RetainedFiles == nil || *result.RetainedFiles != want {
		t.Fatalf("fresh inventory %+v want%d", result, want)
	}
	if err = errors.Join(s.Close(), f.artifacts.Close(), f.ledger.Close()); err != nil {
		t.Fatal(err)
	}
	_, source, _, _ := engineInvestigation(t)
	cfg := offlineAdmissionConfig{LedgerPath: f.ledgerPath, ArtifactPath: f.artifactPath, ControlPath: f.path, LedgerLimits: limits, Engine: engineConfig(), Acquisition: analysis.DefaultLimits(), Admission: DefaultAdmissionLimits(), Visibility: githubclient.DefaultVisibilityLimits(), MaxJobs: 8, QueueTimeout: 30 * time.Second, SourcePolicySHA256: strings.Repeat("a", 64), OperatorRevision: "offline-v1"}
	calls := 0
	o, err := openOfflineWorkerOwner(context.Background(), offlineWorkerConfig{Admission: cfg, Workers: 1}, source, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("forbidden replay") })}))
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close(context.Background())
	service, err := newDurableService(o)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("POST /v1/repos/{owner}/{name}/walkthrough", service.Handler())
	req := httptest.NewRequest("POST", "/v1/repos/owner/repo/walkthrough", strings.NewReader("{}"))
	req = req.WithContext(intentCaller("operator:test"))
	req.Header.Set("Idempotency-Key", "action-key-0000000000000001")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(reclaimDeadlineRecorder{rec}, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"reason_code":"artifact_expired"`)) || calls != 0 {
		t.Fatalf("restart replay: %d %s calls%d", rec.Code, rec.Body.String(), calls)
	}
	assertReceiptDigest(t, rec)
}
