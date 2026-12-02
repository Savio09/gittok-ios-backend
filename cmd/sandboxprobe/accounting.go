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
	id, fresh, err := ledger.Reserve("sav53-operator", key, content, sandbox.Exposure{MaxMicros: amount, TransferBytes: 16 << 20})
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
