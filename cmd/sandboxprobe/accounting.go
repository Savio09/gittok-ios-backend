package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/Savio09/gittok-ios-backend/internal/sandbox"
)

// The receipt is kept by the operator. It records positive identification
// and explicit deletion, which an empty group alone cannot establish.
func reconcileManual(ctx context.Context, a api, ledger *sandbox.Experiment, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	var r struct {
		Attempt       string
		Instance      string `json:"sandbox_id"`
		Region        string
		Group         string `json:"sandbox_group"`
		ResourceGroup string `json:"resource_group"`
		Deleted       int    `json:"emergency_delete_http"`
		After         string `json:"subsequent_exact_get_error"`
	}
	if err := json.NewDecoder(io.LimitReader(f, 16384)).Decode(&r); err != nil {
		return err
	}
	if r.Group != "gittok-sav53" || r.Region != "northcentralus" || r.ResourceGroup != "rg-gittok-sav53" || !uuid.MatchString(r.Instance) || r.Deleted != 204 || r.After != "SandboxNotFound" {
		return errors.New("missing scoped manual deletion evidence")
	}
	content := fmt.Sprintf("%x", sha256.Sum256(append([]byte(a.group+"\n"), probeBody...)))
	attempt, err := ledger.ReservationID("sav53-operator", "azure-expiry-v1", content)
	if err != nil || attempt != r.Attempt {
		return errors.New("receipt does not match the original reserved operation")
	}
	status, _ := a.call(ctx, http.MethodGet, "sandboxes/"+r.Instance, nil, nil)
	if status != 404 && status != 410 {
		return fmt.Errorf("previously deleted sandbox returned HTTP %d", status)
	}
	if err := a.emptyInventory(ctx); err != nil {
		return err
	}
	return ledger.ConfirmTeardown(attempt)
}

func cleanupFingerprint(group, key, digest string) (string, error) {
	d, err := hex.DecodeString(digest)
	if err != nil || len(d) != sha256.Size {
		return "", errors.New("invalid cleanup policy digest")
	}
	sum := sha256.Sum256(append([]byte(group+"\n"+key+"\n"+digest+"\n"), probeBody...))
	return fmt.Sprintf("%x", sum), nil
}

func reserveCleanup(ctx context.Context, a api, ledger *sandbox.Experiment, digest, key string, amount int64) error {
	content, err := cleanupFingerprint(a.group, key, digest)
	if err != nil {
		return err
	}
	if err := a.emptyInventory(ctx); err != nil {
		return err
	}
	transfer := int64(16 << 20)
	if strings.HasPrefix(key, "2048-runtime-") {
		transfer = 250 << 20
	}
	id, fresh, err := ledger.Reserve("sav53-operator", key, content, sandbox.Exposure{MaxMicros: amount, TransferBytes: transfer})
	if err != nil {
		return err
	}
	if !fresh {
		return errors.New("attempt already reserved; recover the existing run")
	}
	fmt.Println(id)
	return nil
}

// The operator records an explicitly rejected launch while the prearmed
// qualification process has never been allowed to start. Such a cancellation
// still retains the full reservation; it cannot be used for an ambiguous POST.
func reconcileRejected(ctx context.Context, a api, ledger *sandbox.Experiment, file, digest string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	var r struct {
		Attempt                          string
		Workflow, Definition, Assignment int
		CreationCommandExecuted          *bool `json:"creation_command_executed"`
		Empty                            bool  `json:"empty_group"`
	}
	if err := json.NewDecoder(io.LimitReader(f, 8192)).Decode(&r); err != nil {
		return err
	}
	if r.CreationCommandExecuted == nil || *r.CreationCommandExecuted || !r.Empty || r.Workflow != 404 || r.Assignment != 404 || r.Definition != 404 {
		return errors.New("deployment cancellation unverified")
	}
	key := "independent-cleanup-v1"
	content, err := cleanupFingerprint(a.group, key, digest)
	if err != nil {
		return err
	}
	id, err := ledger.ReservationID("sav53-operator", key, content)
	if err != nil || r.Attempt != id {
		return errors.New("unknown cancelled reservation")
	}
	if err := a.emptyInventory(ctx); err != nil {
		return err
	}
	return ledger.ConfirmTeardown(id)
}

// Run artifacts originate in the operator's private state directory. The
// observer and watchdog have separate receipts and independent Azure reads.
func reconcileProcess(ctx context.Context, a api, ledger *sandbox.Experiment, dir string) error {
	var booking struct {
		Attempt string
		Digest  string `json:"policy_digest"`
	}
	var result struct {
		Pass        bool
		Attempt, ID string
		Exit        int     `json:"capture_exitcode"`
		Active      float64 `json:"last_running_seconds"`
		Absent      float64 `json:"first_not_found_seconds"`
	}
	var cleanup struct {
		Attempt, ID string
		Age         float64 `json:"age_absent_seconds"`
	}
	for _, record := range []struct {
		name   string
		target any
	}{
		{"reservation.json", &booking}, {"qualification.json", &result}, {"cleanup.json", &cleanup},
	} {
		data, err := os.ReadFile(filepath.Join(dir, record.name))
		if err != nil {
			return err
		}
		if len(data) > 16384 || json.Unmarshal(data, record.target) != nil {
			return errors.New("invalid private receipt")
		}
	}
	if !result.Pass || result.Exit != -9 || !uuid.MatchString(result.ID) || result.ID != cleanup.ID ||
		result.Attempt != booking.Attempt || cleanup.Attempt != booking.Attempt || result.Active < 110 || result.Active >= 120 ||
		result.Absent <= result.Active || result.Absent > 120 || cleanup.Age < 110 || cleanup.Age > 120 {
		return errors.New("independent cleanup did not qualify")
	}
	key := "standalone-cleanup-v1"
	content, err := cleanupFingerprint(a.group, key, booking.Digest)
	if err != nil {
		return err
	}
	id, err := ledger.ReservationID("sav53-operator", key, content)
	if err != nil || id != booking.Attempt {
		return errors.New("receipt does not match the reserved test")
	}
	status, _ := a.call(ctx, http.MethodGet, "sandboxes/"+result.ID, nil, nil)
	if status != 404 && status != 410 {
		return fmt.Errorf("sandbox absence not confirmed (HTTP %d)", status)
	}
	if err := a.emptyInventory(ctx); err != nil {
		return err
	}
	return ledger.ConfirmTeardown(id)
}

// A sizing validation rejection is a definite non-create. A timeout, 5xx or
// ambiguous provider error must leave the reservation unresolved.
func reconcileSizeRejection(ctx context.Context, a api, ledger *sandbox.Experiment, path string) error {
	var r struct {
		Attempt string
		Digest  string `json:"policy_digest"`
		Key     string `json:"request_key"`
		Status  int    `json:"http_status"`
		Code    string `json:"error_code"`
		Message string
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := json.NewDecoder(io.LimitReader(f, 8192)).Decode(&r); err != nil {
		return err
	}
	if r.Status != 400 || r.Code != "InvalidRequest" || r.Key != "2048-runtime-v1" || r.Message != "Sandbox disk size (5120 MiB) is smaller than disk image minimum size (9072 MiB). Requested disk must be >= the disk image size." {
		return errors.New("receipt is not the recorded disk-size rejection")
	}
	content, err := cleanupFingerprint(a.group, r.Key, r.Digest)
	if err != nil {
		return err
	}
	id, err := ledger.ReservationID("sav53-operator", r.Key, content)
	if err != nil || id != r.Attempt {
		return errors.New("unknown candidate attempt")
	}
	if err := a.emptyInventory(ctx); err != nil {
		return err
	}
	return ledger.ConfirmTeardown(id)
}

// The two-minute lease keeps the 16 MiB transfer cap. At 2 vCPU and 4 GiB,
// 120 seconds of active compute costs $0.0072 at the checked North Central US
// rates. Reserve $0.25 including disk, I/O and cleanup. Operators can set a
// tighter cumulative ceiling but cannot choose their own per-job price.
func indexQuote(mode string, budget sandbox.BudgetSummary, ceiling int64) (string, int64, error) {
	purpose, amount := "source-index", int64(500000)
	switch mode {
	case "reserve-index":
		if ceiling == 0 {
			return purpose, amount, nil // Existing manual mode uses the ledger maximum.
		}
	case "reserve-short-index":
		purpose, amount = "source-index-short", 250000
	default:
		return "", 0, errors.New("unknown index lease")
	}
	if ceiling <= 0 || ceiling >= budget.LimitMicros || budget.ReservedMicros+amount > ceiling || budget.Unresolved != 0 {
		return "", 0, errors.New("source-index experiment ceiling reached or operation unresolved")
	}
	return purpose, amount, nil
}

// Reconcile a paid source-index attempt even when indexing itself failed.
// Only a matched delete receipt and fresh provider absence settle the ledger.
func reconcileIndex(ctx context.Context, a api, ledger *sandbox.Experiment, dir string) error {
	var booking struct {
		Attempt, Purpose string
		Digest           string `json:"policy_digest"`
	}
	var instance, cleanup struct {
		Attempt, ID string
		Age         float64 `json:"age_absent_seconds"`
	}
	for _, entry := range []struct {
		name string
		dst  any
	}{{"reservation.json", &booking}, {"instance.json", &instance}, {"cleanup.json", &cleanup}} {
		if err := readPrivateJSON(dir, entry.name, entry.dst); err != nil {
			return err
		}
	}
	if (booking.Purpose != "source-index" && booking.Purpose != "source-index-short") || !uuid.MatchString(instance.ID) || cleanup.ID != instance.ID || instance.Attempt != booking.Attempt || cleanup.Attempt != booking.Attempt || cleanup.Age <= 0 {
		return errors.New("invalid source-index teardown receipt")
	}
	key := booking.Purpose + "-" + booking.Digest
	content, err := cleanupFingerprint(a.group, key, booking.Digest)
	if err != nil {
		return err
	}
	id, err := ledger.ReservationID("sav53-operator", key, content)
	if err != nil || id != booking.Attempt {
		return errors.New("source-index reservation mismatch")
	}
	var missing struct{ Error struct{ Code string } }
	status, _ := a.call(ctx, http.MethodGet, "sandboxes/"+instance.ID, nil, &missing)
	if status != 404 && status != 410 {
		return errors.New("source-index sandbox absence not confirmed")
	}
	if err := a.emptyInventory(ctx); err != nil {
		return err
	}
	return ledger.ConfirmTeardown(id)
}
