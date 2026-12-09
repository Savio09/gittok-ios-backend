package walkthrough

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

func TestReadyAdmissionMalformedHTTPPrivacyPreservesHistory(t *testing.T) {
	for _, privacy := range []string{"", `,"private":null`, `,"private":false,"visibility":"private"`, `,"private":true,"visibility":"public"`, `,"private":true,"visibility":"unknown"`} {
		t.Run(privacy, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"id":12,"owner":{"login":"owner"},"name":"repo","default_branch":"main"%s}`, privacy)
			}))
			defer server.Close()
			base := githubclient.New("", githubclient.WithBaseURL(server.URL), githubclient.WithMaxRetries(0))
			var calls atomic.Int32
			client := probeRefReader{probeMetadataReader: func(ctx context.Context, owner, name string) (githubclient.Repo, error) {
				if calls.Add(1) == 1 {
					return metadataRepo(), nil
				}
				return base.GetRepo(ctx, owner, name)
			}, resolve: func(context.Context, string, string, string) (string, error) { return strings.Repeat("a", 40), nil }}
			o, f := offlineAdmissionCustom(t, nil, nil, client)
			before, _ := storedReadyFixture(t, o, true)
			ledger := controlLedgerBytes(t, f.ledgerPath)
			fixed, _ := o.runtime.owner.store.Snapshot()
			h := startIntent(t, o.runtime, 709)
			if _, err := o.adapter.acquireAndAdmit(*h.probe); err == nil {
				t.Fatal("malformed privacy admitted")
			}
			after, err := o.runtime.owner.store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if len(after.Executions) != 1 || !reflect.DeepEqual(before, after.Executions[0]) || !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) || !reflect.DeepEqual(fixed.Accounting, after.Accounting) {
				t.Fatal("malformed privacy changed durable execution or ledger")
			}
			if calls.Load() != 2 || len(o.runtime.queues) != 0 || o.adapter.gate.Stats().Leases != 0 {
				t.Fatal("privacy refusal leaked ownership or created fallback")
			}
		})
	}
}

func TestReadyAdmissionMalformedInitialLookupNeverRevokesOrResolves(t *testing.T) {
	for _, body := range []string{`{}`, `{"private":true,"id":12,"owner":{"login":"K"},"name":"repo","default_branch":"main"}`, `{"private":true,"id":0,"owner":{"login":"owner"},"name":"repo","default_branch":"main"}`, `{"private":true,"id":12,"owner":{"login":"owner"},"name":"repo","default_branch":""}`} {
		t.Run(body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
			defer server.Close()
			base := githubclient.New("", githubclient.WithBaseURL(server.URL), githubclient.WithMaxRetries(0))
			var resolved atomic.Int32
			client := probeRefReader{probeMetadataReader: base.GetRepo, resolve: func(context.Context, string, string, string) (string, error) {
				resolved.Add(1)
				return strings.Repeat("a", 40), nil
			}}
			o, f := offlineAdmissionCustom(t, nil, nil, client)
			before, _ := storedReadyFixture(t, o, true)
			ledger := controlLedgerBytes(t, f.ledgerPath)
			fixed, _ := o.runtime.owner.store.Snapshot()
			h := startIntent(t, o.runtime, 710)
			if _, err := o.adapter.acquireAndAdmit(*h.probe); err == nil {
				t.Fatal("malformed lookup admitted")
			}
			after, err := o.runtime.owner.store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if resolved.Load() != 0 || len(after.Executions) != 1 || !reflect.DeepEqual(before, after.Executions[0]) || !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) || !reflect.DeepEqual(fixed.Accounting, after.Accounting) {
				t.Fatal("malformed initial lookup resolved ref or changed durable evidence")
			}
			if len(o.runtime.queues) != 0 || o.adapter.gate.Stats().Leases != 0 {
				t.Fatal("malformed lookup leaked ownership or created fallback")
			}
		})
	}
}
