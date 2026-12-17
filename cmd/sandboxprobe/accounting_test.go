package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Savio09/gittok-ios-backend/internal/sandbox"
)

func TestShortIndexRequiresExplicitCumulativeHeadroom(t *testing.T) {
	b := sandbox.BudgetSummary{LimitMicros: 5000000, ReservedMicros: 4500000}
	purpose, amount, err := indexQuote("reserve-short-index", b, 4750000)
	if err != nil || purpose != "source-index-short" || amount != 250000 {
		t.Fatal(purpose, amount, err)
	}
	for _, limit := range []int64{-1, 0, 4749999, 5000000, 5000001} {
		if _, _, err := indexQuote("reserve-short-index", b, limit); err == nil {
			t.Fatalf("invalid ceiling allowed: %d", limit)
		}
	}
	if _, _, err := indexQuote("reserve-index", b, 4750000); err == nil {
		t.Fatal("standard job admitted at short-job price")
	}
	b.ReservedMicros += amount
	if _, _, err := indexQuote("reserve-short-index", b, 4750000); err == nil {
		t.Fatal("second job admitted")
	}
	b.ReservedMicros, b.Unresolved = 0, 1
	if _, _, err := indexQuote("reserve-short-index", b, 4750000); err == nil {
		t.Fatal("admitted with unconfirmed cleanup")
	}
}

func TestReconcileUsesBothReceiptsAndLiveInventory(t *testing.T) {
	dir := t.TempDir()
	ledger, err := sandbox.InitExperiment(filepath.Join(dir, "ledger"))
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	digest := strings.Repeat("a", 64)
	key := "standalone-cleanup-v1"
	const group = "https://example.invalid"
	content, _ := cleanupFingerprint(group, key, digest)
	id, _, err := ledger.Reserve("sav53-operator", key, content, sandbox.Exposure{MaxMicros: 250000, TransferBytes: 16 << 20})
	if err != nil {
		t.Fatal(err)
	}
	const sid = "11111111-2222-3333-4444-555555555555"
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("reservation.json", fmt.Sprintf(`{"attempt":%q,"policy_digest":%q}`, id, digest))
	write("qualification.json", fmt.Sprintf(`{"attempt":%q,"id":%q,"pass":true,"capture_exitcode":-9,"last_running_seconds":114,"first_not_found_seconds":117}`, id, sid))
	saveCleanup := func(age int) {
		write("cleanup.json", fmt.Sprintf(`{"attempt":%q,"id":%q,"age_absent_seconds":%d}`, id, sid, age))
	}
	currentStatus := 200
	a := api{group: group, client: &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		status := 200
		if strings.HasSuffix(r.URL.Path, sid) {
			status = currentStatus
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"value":[]}`))}, nil
	})}}
	test := func() error { return reconcileProcess(context.Background(), a, ledger, dir) }
	saveCleanup(121)
	if test() == nil {
		t.Fatal("late cleanup accepted")
	}
	saveCleanup(116)
	if test() == nil {
		t.Fatal("still-present sandbox accepted")
	}
	currentStatus = 404
	if err := test(); err != nil {
		t.Fatal(err)
	}
}
