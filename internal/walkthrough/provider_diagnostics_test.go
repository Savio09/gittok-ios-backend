package walkthrough

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
	"github.com/Savio09/gittok-ios-backend/internal/githubclient"
)

type timedProviderBody struct {
	data          []byte
	now           *time.Time
	reads, closes int
	fail          bool
}

func (b *timedProviderBody) Read(p []byte) (int, error) {
	b.reads++
	*b.now = b.now.Add(3 * time.Millisecond)
	n := copy(p, b.data)
	b.data = b.data[n:]
	if len(b.data) == 0 {
		if b.fail {
			return n, io.ErrUnexpectedEOF
		}
		return n, io.EOF
	}
	return n, nil
}
func (b *timedProviderBody) Close() error {
	b.closes++
	*b.now = b.now.Add(19 * time.Second)
	return nil
}

type timedProviderAccounting struct {
	directEngineCalls
	now    *time.Time
	cancel context.CancelFunc
}

func (d timedProviderAccounting) BeforeDispatch(ctx context.Context, r generation.Reservation, p enginePreparedCall) error {
	*d.now = d.now.Add(11 * time.Second)
	err := d.directEngineCalls.BeforeDispatch(ctx, r, p)
	if d.cancel != nil {
		d.cancel()
	}
	return err
}
func (d timedProviderAccounting) Finish(r generation.Reservation, actual *int64) error {
	*d.now = d.now.Add(17 * time.Second)
	return d.directEngineCalls.Finish(r, actual)
}

func TestProviderDiagnosticsExactHTTPBoundaryAndAccountingEquivalence(t *testing.T) {
	valid := `{"status":"completed","output":[{"type":"message","text":"é"}],"usage":{"input_tokens":100,"output_tokens":10,"total_tokens":110}}`
	for _, scenario := range []string{"valid", "transport", "non-200", "redirect", "partial-read", "malformed", "missing-usage", "invalid-usage", "oversized", "overcharge", "pre-cancel", "post-authorization-cancel"} {
		t.Run(scenario, func(t *testing.T) {
			var previousEntries any
			var previousBudget engineBudget
			var previousCalls int
			for _, enabled := range []bool{false, true} {
				ledger, path := accountingTestLedger(t, nil)
				now := time.Unix(100, 0)
				stats := &providerHTTPStats{now: func() time.Time { return now }}
				payload, status := valid, 200
				switch scenario {
				case "non-200":
					status = 429
					payload = "PRIVATE_BODY"
				case "redirect":
					status = 302
					payload = "PRIVATE_REDIRECT"
				case "malformed":
					payload = "PRIVATE_MALFORMED"
				case "missing-usage":
					payload = `{"status":"completed","output":[{}]}`
				case "invalid-usage":
					payload = `{"status":"completed","output":[{}],"usage":{"input_tokens":-1,"output_tokens":10,"total_tokens":9}}`
				case "oversized":
					payload = strings.Repeat("x", (1<<20)+50)
				case "overcharge":
					payload = `{"status":"completed","output":[{}],"usage":{"input_tokens":2000000000,"output_tokens":10,"total_tokens":2000000010}}`
				}
				body := &timedProviderBody{data: []byte(payload), now: &now, fail: scenario == "partial-read"}
				calls, offered := 0, 0
				e, err := NewEngine(engineConfig(), ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(r *http.Request) (*http.Response, error) {
					calls++
					offered += int(r.ContentLength)
					now = now.Add(7 * time.Millisecond)
					if scenario == "transport" {
						return nil, errors.New("PRIVATE_TRANSPORT_ERROR")
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Location": []string{"https://private.invalid/secret"}}, Body: body, ContentLength: 987654321}, nil
				})}))
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				if scenario == "pre-cancel" {
					cancel()
				}
				driver := timedProviderAccounting{directEngineCalls: directEngineCalls{ledger}, now: &now}
				if scenario == "post-authorization-cancel" {
					driver.cancel = cancel
				}
				e.driver = driver
				e.callPolicySHA256 = strings.Repeat("a", 64)
				if enabled {
					e.providerHTTP = stats
				}
				budget := engineBudget{}
				_, err = e.respond(ctx, "private-job-key", &budget, responseRequest{Instructions: "PRIVATE_PROMPT"}, false)
				cancel()
				if (err == nil) != (scenario == "valid") {
					t.Fatalf("wrong outcome %s %v", scenario, err)
				}
				entries := accountingEntries(t, path)
				if !enabled {
					previousEntries = entries
					previousBudget = budget
					previousCalls = calls
					continue
				}
				if !reflect.DeepEqual(entries, previousEntries) || budget != previousBudget || calls != previousCalls {
					t.Fatal("diagnostics changed accounting/HTTP behavior")
				}
				wantAttempts, wantBytes := int64(1), int64(len(payload))
				switch scenario {
				case "pre-cancel", "post-authorization-cancel":
					wantAttempts = 0
					wantBytes = 0
				case "transport", "non-200", "redirect":
					wantBytes = 0
				case "oversized":
					wantBytes = (1 << 20) + 1
				}
				wantTime := time.Duration(calls)*7*time.Millisecond + time.Duration(body.reads)*3*time.Millisecond
				if stats.attempts != wantAttempts || stats.requestBytes != int64(offered) || stats.readBytes != wantBytes || stats.elapsed != wantTime {
					t.Fatalf("wrong HTTP aggregates: %+v want attempts%d read%d elapsed%s", stats, wantAttempts, wantBytes, wantTime)
				}
				if wantAttempts == 1 && scenario != "transport" && body.closes != 1 {
					t.Fatal("response close changed")
				}
				if wantBytes == 0 && body.reads != 0 {
					t.Fatal("read forbidden error body")
				}
				if scenario == "post-authorization-cancel" && (len(entries) != 1 || entries[0].Settled) {
					t.Fatal("zero HTTP attempts erased authorized unknown hold")
				}
			}
		})
	}
}

func TestProviderDiagnosticsOwnedCopiesDoNotShareCounters(t *testing.T) {
	e, err := NewEngine(engineConfig(), engineLedger(t), WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) { return nil, errors.New("PRIVATE_FAILED_RESPONSE") })}))
	if err != nil {
		t.Fatal(err)
	}
	var done sync.WaitGroup
	var stats [2]providerHTTPStats
	for n := range stats {
		inv, _, _, _ := engineInvestigation(t)
		p := ownedPresentationTest(t, e, inv)
		done.Add(1)
		go func(n int) {
			defer done.Done()
			_, err := e.runOwned(inv.Context(), "private-job-"+string(rune('a'+n)), inv, nil, directEngineCalls{e.ledger}, p, &stats[n])
			if err == nil {
				t.Error("expected provider failure")
			}
		}(n)
	}
	done.Wait()
	if e.providerHTTP != nil || stats[0].attempts != 1 || stats[1].attempts != 1 {
		t.Fatalf("shared pool/counters changed: %+v", stats)
	}
}

func TestProviderDiagnosticsClampBackwardClock(t *testing.T) {
	now := time.Unix(100, 0)
	s := providerHTTPStats{now: func() time.Time { return now }}
	started := s.beginAttempt(7)
	now = now.Add(-time.Second)
	s.endWait(started)
	started = s.start()
	now = now.Add(-time.Second)
	s.endRead(started, 3)
	if s.elapsed != 0 || s.attempts != 1 || s.requestBytes != 7 || s.readBytes != 3 {
		t.Fatal("backward clock corrupted observations")
	}
}

type timedProviderSource struct {
	*investigationFake
	now   *time.Time
	calls int
}

func (s *timedProviderSource) GetFileContents(ctx context.Context, owner, name, ref string, paths []string, limits githubclient.ContentLimits) (githubclient.FetchedContents, error) {
	s.calls++
	*s.now = s.now.Add(time.Hour)
	return s.investigationFake.GetFileContents(ctx, owner, name, ref, paths, limits)
}
func TestProviderDiagnosticsExcludeActualSourceWork(t *testing.T) {
	inv, source, draft, review := engineInvestigation(t)
	now := time.Unix(100, 0)
	timedSource := &timedProviderSource{investigationFake: source, now: &now}
	inv.github = timedSource
	stats := providerHTTPStats{now: func() time.Time { return now }}
	calls := 0
	ledger := engineLedger(t)
	e, err := NewEngine(engineConfig(), ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return engineHTTP(t, engineCall(t, "submit_story", draft, "story")), nil
		}
		return engineHTTP(t, engineMessage(t, review)), nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := e.runOwned(inv.Context(), "private-source-job", inv, nil, directEngineCalls{ledger}, ownedPresentationTest(t, e, inv), &stats)
	if err != nil || accepted.ID() == "" || timedSource.calls == 0 || stats.attempts != 2 || stats.elapsed != 0 {
		t.Fatalf("source time attributed to provider: calls%d stats%+v err%v", timedSource.calls, stats, err)
	}
}

type blockedProviderBody struct {
	io.ReadCloser
	blockRead bool
	block     func()
}

func (b blockedProviderBody) Read(p []byte) (int, error) {
	if b.blockRead {
		b.block()
	}
	return b.ReadCloser.Read(p)
}
func (b blockedProviderBody) Close() error {
	if !b.blockRead {
		b.block()
	}
	return b.ReadCloser.Close()
}
func TestProviderDiagnosticsBlockedBodyRetainsPhysicalOwner(t *testing.T) {
	for _, blockRead := range []bool{true, false} {
		t.Run(map[bool]string{true: "read", false: "close"}[blockRead], func(t *testing.T) {
			_, source, draft, _ := engineInvestigation(t)
			var logs diagnosticLog
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			block := sync.OnceFunc(func() { close(entered); <-release })
			o, f := workerFixture(t, source, nil, func(*http.Request) (*http.Response, error) {
				response := engineHTTP(t, engineCall(t, "submit_story", draft, "story"))
				response.Body = blockedProviderBody{ReadCloser: response.Body, blockRead: blockRead, block: block}
				return response, nil
			}, slog.New(slog.NewJSONHandler(&logs, nil)))
			q := workerAdmit(t, o, 1)
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("body boundary not reached")
			}
			if strings.Contains(logs.text(), "walkthrough_execution_observed") {
				t.Fatal("final event preceded body return")
			}
			boundedLifecycleClose(t, o.Close, unblock)
			if next, err := generation.OpenLedger(f.ledgerPath, generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".control-test"}, time.Now); !errors.Is(err, generation.ErrLedgerLocked) {
				if next != nil {
					next.Close()
				}
				t.Fatalf("blocked body lost owner: %v", err)
			}
			if strings.Contains(logs.text(), "walkthrough_execution_observed") {
				t.Fatal("shutdown fabricated final event")
			}
			unblock()
			e := waitWorkerClean(t, q)
			if len(e.Calls) != 1 || e.Calls[0].Disposition != "settled" {
				t.Fatalf("late verified usage lost: %+v", e.Calls)
			}
			records := diagnosticRecords(t, logs.text())
			final := records[len(records)-1]
			if final["msg"] != "walkthrough_execution_observed" || final["provider_http_attempts"] != float64(1) || final["provider_body_bytes_read"].(float64) <= 0 {
				t.Fatalf("late aggregate lost: %+v", final)
			}
			if err := o.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
