package walkthrough

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// HTTP composition requires the real worker owner even when no work is admitted.
func successorHTTPFixture(t *testing.T) (*offlineAdmissionOwner, controlOwnersFixture) {
	t.Helper()
	_, source, _, _ := engineInvestigation(t)
	return workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
		t.Error("unexpected provider dispatch")
		return nil, errors.New("unexpected provider dispatch")
	})
}

func TestSuccessorBeginAllowsObservationOnlyOldReceiptWriter(t *testing.T) {
	o, _ := successorHTTPFixture(t)
	parent := successorNoPaidParent(t, o)
	service, err := newDurableService(o)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	writer := adviceBlockedWriter{adviceRecorder{httptest.NewRecorder()}, make(chan struct{}), release}
	req := httptest.NewRequest("GET", "/", nil).WithContext(intentCaller("operator:test"))
	req.SetPathValue("id", parent.intent.ID)
	done := make(chan struct{})
	go func() { service.Handler().ServeHTTP(writer, req); close(done) }()
	select {
	case <-writer.entered:
	case <-time.After(time.Second):
		t.Fatal("old writer not reached")
	}
	got, err := o.beginSuccessor(intentCaller("operator:test"), "while-old-writer-remains", "owner", "repo", intentRequest{2, parent.intent.ID, 43})
	if err != nil || got.probe == nil {
		t.Fatal("observation-only writer blocked child", err)
	}
	unblock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("old writer did not return")
	}
	if writer.Code != 200 || !strings.Contains(writer.Body.String(), parent.intent.ID) {
		t.Fatal("late observation lost original history")
	}
	snap, _ := o.runtime.owner.store.Snapshot()
	if len(snap.Intents) != 2 {
		t.Fatal("late writer created authority")
	}
}
func TestSuccessorHTTPStrictAuthorityRefusalsDoNotAcquireSource(t *testing.T) {
	o, f := successorHTTPFixture(t)
	parent := successorNoPaidParent(t, o)
	service, err := newDurableService(o)
	if err != nil {
		t.Fatal(err)
	}
	valid := fmt.Sprintf(`{"request_version":2,"predecessor_receipt_id":%q,"expected_github_id":43}`, parent.intent.ID)
	before, _ := o.runtime.owner.store.Snapshot()
	ledger := controlLedgerBytes(t, f.ledgerPath)
	for _, tc := range []struct {
		name, principal, owner, body, key string
		status                            int
	}{
		{"foreign", "other", "owner", valid, "foreign-successor-key", 404},
		{"wrong-route", "operator:test", "different", valid, "wrong-route-successor-key", 409},
		{"v1-key-v2-body", "operator:test", "owner", valid, "action-key-0000000000000001", 409},
		{"duplicate", "operator:test", "owner", strings.Replace(valid, `"request_version":2`, `"request_version":2,"request_version":2`, 1), "duplicate-successor-body", 400},
		{"unknown", "operator:test", "owner", strings.Replace(valid, `"request_version":2`, `"request_version":2,"unexpected":0`, 1), "unknown-successor-body", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/", strings.NewReader(tc.body)).WithContext(intentCaller(tc.principal))
			req.SetPathValue("owner", tc.owner)
			req.SetPathValue("name", "repo")
			req.Header.Set("Idempotency-Key", tc.key)
			w := httptest.NewRecorder()
			service.Handler().ServeHTTP(adviceRecorder{w}, req)
			if w.Code != tc.status {
				t.Fatal(w.Code, w.Body.String())
			}
		})
	}
	after, _ := o.runtime.owner.store.Snapshot()
	if !reflect.DeepEqual(before, after) || !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) || o.adapter.gate.Stats().Leases != 0 {
		t.Fatal("refusal acquired or mutated authority")
	}
}
