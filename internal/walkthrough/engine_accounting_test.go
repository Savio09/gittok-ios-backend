package walkthrough

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

func accountingTestLedger(t *testing.T, now func() time.Time) (*generation.Ledger, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ledger.json")
	if err := os.Chmod(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	limits := generation.LedgerLimits{WindowID: "test-window", MaxWindowMicros: 1000000}
	if err := generation.InitializeLedger(path, limits, limits.WindowID); err != nil {
		t.Fatal(err)
	}
	if now == nil {
		now = time.Now
	}
	ledger, err := generation.OpenLedger(path, limits, now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ledger.Close() })
	return ledger, path
}
func accountingObstruct(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path+".pending", []byte("test-owned interrupted write"), 0600); err != nil {
		t.Fatal(err)
	}
}
func accountingEntries(t *testing.T, path string) []struct {
	Maximum int64 `json:"maximum_micros"`
	Actual  int64 `json:"actual_micros"`
	Settled bool  `json:"settled"`
} {
	t.Helper()
	var state struct {
		Entries []struct {
			Maximum int64 `json:"maximum_micros"`
			Actual  int64 `json:"actual_micros"`
			Settled bool  `json:"settled"`
		} `json:"entries"`
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		State json.RawMessage `json:"state"`
	}
	if err = json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(envelope.State, &state); err != nil {
		t.Fatal(err)
	}
	return state.Entries
}
func TestEngineAccountingCopiedUnknownReceiptCannotReplayOrRefund(t *testing.T) {
	for _, action := range []string{"replay", "refund"} {
		t.Run(action, func(t *testing.T) {
			ledger, path := accountingTestLedger(t, nil)
			calls := 0
			e, err := NewEngine(engineConfig(), ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
				calls++
				return nil, errors.New("test-only unknown transport")
			})}))
			if err != nil {
				t.Fatal(err)
			}
			request := responseRequest{Instructions: "copied receipt"}
			prepared, err := e.prepareRequest(&engineBudget{}, request, false)
			if err != nil {
				t.Fatal(err)
			}
			first, second, err := reserveTestRevisionPair(e, "copy-unknown", 0, prepared.maximum, prepared.maximum)
			if err != nil {
				t.Fatal(err)
			}
			defer e.releaseUnused(second)
			alias := *first
			if _, err = e.respondReserved(context.Background(), "copy-unknown", &engineBudget{}, request, false, first); err == nil {
				t.Fatal("unknown response succeeded")
			}
			if action == "replay" {
				_, _ = e.respondReserved(context.Background(), "copy-unknown", &engineBudget{}, request, false, &alias)
			} else {
				e.releaseUnused(&alias)
			}
			entries := accountingEntries(t, path)
			if calls != 1 || entries[0].Settled || entries[0].Maximum != prepared.maximum {
				t.Fatalf("copy replayed/refunded unknown call: calls=%d entry=%+v", calls, entries[0])
			}
		})
	}
}

type accountingCloseBody struct {
	io.ReadCloser
	closeFn func()
}

func (b accountingCloseBody) Close() error { err := b.ReadCloser.Close(); b.closeFn(); return err }
func TestEngineAccountingRunPreservesSettledRewriteAndFailedUnusedCleanup(t *testing.T) {
	inv, _, draft, review := engineInvestigation(t)
	for _, p := range []string{"README.md", "src/report.rs"} {
		if _, err := inv.Read(p); err != nil {
			t.Fatal(err)
		}
	}
	ledger, path := accountingTestLedger(t, nil)
	calls := 0
	e, err := NewEngine(revisionConfig(), ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return engineHTTP(t, engineCall(t, "submit_story", draft, "initial")), nil
		case 2:
			return engineHTTP(t, engineMessage(t, revisionRejected(review))), nil
		case 3:
			invalid := draft
			invalid.Scenes = append([]Scene(nil), draft.Scenes...)
			invalid.Scenes[1].StatementIDs = []string{"a", "m", "m", "r"}
			response := engineHTTP(t, engineCall(t, "submit_story", invalid, "rewrite"))
			response.Body = accountingCloseBody{response.Body, func() { accountingObstruct(t, path) }}
			return response, nil
		default:
			t.Fatal("unexpected final review dispatch")
			return nil, ErrProviderUnavailable
		}
	})}))
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := e.Run(context.Background(), "cleanup-in-run", inv, nil)
	if accepted.ID() != "" || calls != 3 || !errors.Is(err, ErrStoryRejected) || !errors.Is(err, generation.ErrLedgerUnavailable) {
		t.Fatalf("lost real revision cleanup failure: accepted=%s calls=%d err=%v", accepted.ID(), calls, err)
	}
	if err.Error() != ErrProviderUnavailable.Error() {
		t.Fatal("accounting error exposed detail")
	}
	entries := accountingEntries(t, path)
	if len(entries) != 4 || !entries[2].Settled || entries[2].Actual != 2 || entries[3].Settled {
		t.Fatalf("wrong settled rewrite/unknown cleanup: %+v", entries)
	}
}
func TestEngineAccountingReservationErrorsRetainCausesAndFixedText(t *testing.T) {
	for _, cause := range []error{generation.ErrBudgetExceeded, generation.ErrLedgerUnavailable, generation.ErrLedgerBlocked, generation.ErrLedgerLocked, generation.ErrReservationConflict, generation.ErrInvalidReservation} {
		err := providerReservationError(fmt.Errorf("test-sensitive-path: %w", cause))
		if !errors.Is(err, cause) || !errors.Is(err, ErrProviderUnavailable) || err.Error() != ErrProviderUnavailable.Error() {
			t.Errorf("cause lost or text leaked: %v", err)
		}
	}
	if err := providerReservationError(nil); err != ErrProviderUnavailable {
		t.Fatal("duplicate refusal invented accounting failure")
	}
}
func TestEngineAccountingSettlementCausePreserved(t *testing.T) {
	for _, kind := range []string{"ordinary-unavailable", "overcharge-blocked", "overcharge-unavailable", "overflow-unavailable"} {
		t.Run(kind, func(t *testing.T) {
			ledger, path := accountingTestLedger(t, nil)
			cfg := engineConfig()
			calls := 0
			e, err := NewEngine(cfg, ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) {
				calls++
				if strings.HasSuffix(kind, "unavailable") {
					accountingObstruct(t, path)
				}
				input := int64(100)
				if strings.HasPrefix(kind, "overcharge") {
					input = 1000000
				}
				if strings.HasPrefix(kind, "overflow") {
					input = 1 << 62
				}
				raw := fmt.Sprintf(`{"status":"completed","output":[{}],"usage":{"input_tokens":%d,"output_tokens":0,"total_tokens":%d}}`, input, input)
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(raw))}, nil
			})}))
			if err != nil {
				t.Fatal(err)
			}
			_, err = e.respond(context.Background(), "settlement", &engineBudget{}, responseRequest{Instructions: "accounting failure"}, false)
			want := ErrProviderResponse
			if kind == "ordinary-unavailable" {
				want = ErrProviderUnavailable
			}
			ledgerCause := generation.ErrLedgerUnavailable
			if kind == "overcharge-blocked" {
				ledgerCause = generation.ErrLedgerBlocked
			}
			if !errors.Is(err, want) || !errors.Is(err, ledgerCause) || err.Error() != want.Error() || calls != 1 {
				t.Fatalf("settlement classification: %v calls=%d", err, calls)
			}
			if kind == "overcharge-blocked" {
				if _, blocked := ledger.Reserve("future", "call", 1); !errors.Is(blocked, generation.ErrLedgerBlocked) {
					t.Fatal("healthy overcharge did not block future spending")
				}
			}
			entries := accountingEntries(t, path)
			if len(entries) != 1 || entries[0].Settled {
				t.Fatal("failed acknowledgement refunded maximum")
			}
		})
	}
}

func TestEngineAccountingPairReserveAndCleanupFailuresBothSurvive(t *testing.T) {
	var path string
	armed, writes := false, 0
	ledger, ledgerPath := accountingTestLedger(t, func() time.Time {
		if armed {
			writes++
			if writes == 2 {
				accountingObstruct(t, path)
			}
		}
		return time.Now()
	})
	path = ledgerPath
	e, err := NewEngine(engineConfig(), ledger)
	if err != nil {
		t.Fatal(err)
	}
	armed = true
	first, second, err := reserveTestRevisionPair(e, "pair-uncertain", 0, 40, 40)
	if first != nil || second != nil || !errors.Is(err, ErrProviderUnavailable) || !errors.Is(err, generation.ErrLedgerUnavailable) || err.Error() != ErrProviderUnavailable.Error() {
		t.Fatalf("lost pair failure: %v", err)
	}
	outer, ok := err.(*engineAccountingError)
	if !ok || len(outer.causes) != 3 || !errors.Is(outer.causes[1], generation.ErrLedgerUnavailable) || !errors.Is(outer.causes[2], generation.ErrLedgerUnavailable) {
		t.Fatal("lost one of reservation/cleanup failures")
	}
	entries := accountingEntries(t, path)
	if len(entries) != 1 || entries[0].Settled || entries[0].Maximum != 40 || writes != 2 {
		t.Fatal("partial pair refunded or retried")
	}
}
func TestEngineAccountingCleanupCopiesRetireOnceAndRememberFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			writes := 0
			ledger, path := accountingTestLedger(t, func() time.Time { writes++; return time.Now() })
			calls := 0
			e, err := NewEngine(engineConfig(), ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) { calls++; return nil, ErrProviderUnavailable })}))
			if err != nil {
				t.Fatal(err)
			}
			first, second, err := reserveTestRevisionPair(e, "cleanup-once", 0, 40, 40)
			if err != nil {
				t.Fatal(err)
			}
			alias := *first
			if fail {
				accountingObstruct(t, path)
			}
			err = e.releaseUnused(first, &alias, second)
			if (err != nil) != fail {
				t.Fatalf("cleanup=%v", err)
			}
			if fail {
				if !errors.Is(err, generation.ErrLedgerUnavailable) || !first.state.cleanupAttempted || !second.state.cleanupAttempted {
					t.Fatal("cleanup did not attempt both receipts")
				}
				causal := err.(*engineAccountingError)
				if len(causal.causes) != 3 {
					t.Fatal("distinct cleanup failures not joined")
				}
			}
			if fail {
				// Restore only the test-owned accounting dependency to prove an old
				// failed cleanup cannot gain another settlement attempt after repair.
				if err := ledger.Close(); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(path + ".pending"); err != nil {
					t.Fatal(err)
				}
				reopened, err := generation.OpenLedger(path, generation.LedgerLimits{WindowID: "test-window", MaxWindowMicros: 1000000}, time.Now)
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				e.ledger = reopened
			}
			afterWrites := writes
			again := e.releaseUnused(second, &alias, first)
			if (again != nil) != fail || writes != afterWrites {
				t.Fatal("cleanup retried or forgot failure")
			}
			if _, err = e.respondReserved(context.Background(), "cleanup-once", &engineBudget{}, responseRequest{Instructions: "retired"}, false, &alias); err == nil || calls != 0 {
				t.Fatal("cleanup retired only one copy")
			}
			entries := accountingEntries(t, path)
			if entries[0].Settled == fail || entries[1].Settled == fail {
				t.Fatal("wrong cleanup acknowledgement")
			}
		})
	}
}
func TestEngineAccountingRejectsDuplicateForeignAndMissingReceiptAuthority(t *testing.T) {
	ledger, path := accountingTestLedger(t, nil)
	calls := 0
	e, err := NewEngine(engineConfig(), ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) { calls++; return nil, ErrProviderUnavailable })}))
	if err != nil {
		t.Fatal(err)
	}
	first, second, err := reserveTestRevisionPair(e, "invalid-receipt", 0, 40, 40)
	if err != nil {
		t.Fatal(err)
	}
	defer e.releaseUnused(first, second)
	duplicate, err := ledger.Reserve("invalid-receipt", "responses-v1-1", 40)
	if err != nil {
		t.Fatal(err)
	}
	clone := *first.state
	invalid := []*reservedCall{{}, e.freshCall("invalid-receipt", 1, duplicate), {state: &clone}}
	other, err := NewEngine(engineConfig(), ledger)
	if err != nil {
		t.Fatal(err)
	}
	invalid = append(invalid, other.freshCall("invalid-receipt", 1, first.state.reservation))
	for _, receipt := range invalid {
		if _, err = e.respondReserved(context.Background(), "invalid-receipt", &engineBudget{}, responseRequest{Instructions: "invalid"}, false, receipt); err == nil {
			t.Fatal("invalid receipt authorized dispatch")
		}
		if err = e.releaseUnused(receipt); err == nil {
			t.Fatal("invalid receipt authorized refund")
		}
	}
	if calls != 0 || accountingEntries(t, path)[0].Settled {
		t.Fatal("invalid authority changed charge")
	}
	if err = e.releaseUnused(first); err != nil {
		t.Fatal(err)
	}
	settled, err := ledger.Reserve("invalid-receipt", "responses-v1-1", 40)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.releaseUnused(e.freshCall("invalid-receipt", 1, settled)); err == nil {
		t.Fatal("settled duplicate granted authority")
	}
}
func TestEngineAccountingFreshReserveAndReceiptRecheckKeepCause(t *testing.T) {
	for _, recheck := range []bool{false, true} {
		t.Run(fmt.Sprint(recheck), func(t *testing.T) {
			ledger, path := accountingTestLedger(t, nil)
			calls := 0
			e, err := NewEngine(engineConfig(), ledger, WithHTTPClient(&http.Client{Transport: engineRoundTrip(func(*http.Request) (*http.Response, error) { calls++; return nil, ErrProviderUnavailable })}))
			if err != nil {
				t.Fatal(err)
			}
			var receipt, other *reservedCall
			if recheck {
				receipt, other, err = reserveTestRevisionPair(e, "recheck", 0, 40, 40)
				if err != nil {
					t.Fatal(err)
				}
			}
			accountingObstruct(t, path)
			_, err = e.respondReserved(context.Background(), "recheck", &engineBudget{}, responseRequest{Instructions: "recheck"}, false, receipt)
			if !errors.Is(err, generation.ErrLedgerUnavailable) || !errors.Is(err, ErrProviderUnavailable) || err.Error() != ErrProviderUnavailable.Error() || calls != 0 {
				t.Fatalf("lost predispatch cause: %v calls=%d", err, calls)
			}
			if recheck {
				if err = e.releaseUnused(receipt, other); !errors.Is(err, generation.ErrLedgerUnavailable) {
					t.Fatal("lost recheck cleanup cause")
				}
			}
		})
	}
}

func TestEngineAccountingPairDuplicateNeverRefundsPreexistingSecond(t *testing.T) {
	for _, settled := range []bool{false, true} {
		t.Run(fmt.Sprint(settled), func(t *testing.T) {
			ledger, path := accountingTestLedger(t, nil)
			original, err := ledger.Reserve("duplicate-second", "responses-v1-2", 40)
			if err != nil {
				t.Fatal(err)
			}
			if settled {
				if err = ledger.Settle(original, 5); err != nil {
					t.Fatal(err)
				}
			}
			before := accountingEntries(t, path)[0]
			e, err := NewEngine(engineConfig(), ledger)
			if err != nil {
				t.Fatal(err)
			}
			first, second, err := reserveTestRevisionPair(e, "duplicate-second", 0, 40, 40)
			if first != nil || second != nil || !errors.Is(err, ErrProviderUnavailable) {
				t.Fatal("duplicate pair authorized calls")
			}
			after := accountingEntries(t, path)
			if len(after) != 2 || after[0] != before || !after[1].Settled || after[1].Actual != 0 {
				t.Fatalf("pair refunded preexisting charge or retained fresh unused charge: %+v", after)
			}
		})
	}
}
func TestEngineAccountingFailureFacadePreservesContextWithoutTextLeak(t *testing.T) {
	err := accountingFailure(ErrProviderUnavailable, fmt.Errorf("test-sensitive-context: %w", context.Canceled), generation.ErrLedgerUnavailable)
	if err.Error() != ErrProviderUnavailable.Error() || !errors.Is(err, context.Canceled) || !errors.Is(err, generation.ErrLedgerUnavailable) {
		t.Fatal("causal facade changed context identity or leaked text")
	}
}
