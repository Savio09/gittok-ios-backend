// Command sandboxprobe qualifies a 120-second Azure creation-triggered expiry.
// It never runs repository code. With no flags it checks access and inventory.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/sandbox"
)

func main() {
	mode := flag.String("mode", "check", "check, init-ledger, budget, run, reserve-cleanup, reserve-process, reserve-candidate, reconcile-manual, reconcile-rejected, reconcile-process, reconcile-size-rejection, reconcile-candidate, reserve-index, or reconcile-index")
	dir := flag.String("ledger", "", "existing experiment accounting directory (new for init-ledger)")
	receipt := flag.String("receipt", "", "operator-owned manual teardown receipt")
	policy := flag.String("policy-digest", "", "SHA-256 of the independent cleanup implementation")
	ceiling := flag.Int64("index-ceiling-micros", 0, "optional cumulative ceiling for source-index reservations")
	flag.Parse()
	err := run(*mode, *dir, *receipt, *policy, *ceiling)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(mode, dir, receipt, policy string, ceiling int64) error {
	if flag.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	switch mode {
	case "check", "init-ledger", "budget", "run", "reconcile-manual", "reserve-cleanup", "reconcile-rejected", "reserve-process", "reconcile-process", "reserve-candidate", "reconcile-size-rejection", "reconcile-candidate", "reserve-index", "reconcile-index":
	default:
		return errors.New("invalid probe mode")
	}
	if mode != "check" && dir == "" {
		return errors.New("an explicit experiment ledger is required")
	}
	if mode == "init-ledger" {
		store, err := sandbox.InitExperiment(dir)
		if err != nil {
			return err
		}
		return store.Close()
	}
	if mode == "budget" {
		store, err := sandbox.OpenExperiment(dir)
		if err != nil {
			return err
		}
		defer store.Close()
		summary, err := store.Budget()
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(summary)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// Request credentials only for this operator's selected student subscription
	// and the official sandbox audience. Never forward them on redirects.
	sub, err := exec.CommandContext(ctx, "az", "account", "show", "--subscription", "Azure for Students", "--query", "id", "-o", "tsv").Output()
	if err != nil {
		return errors.New("Azure for Students subscription lookup failed")
	}
	id := strings.TrimSpace(string(sub))
	if !uuid.MatchString(id) {
		return errors.New("invalid student subscription ID")
	}
	token, err := exec.CommandContext(ctx, "az", "account", "get-access-token", "--subscription", id, "--resource", "https://dynamicsessions.io", "--query", "accessToken", "-o", "tsv").Output()
	if err != nil || strings.TrimSpace(string(token)) == "" {
		return errors.New("Azure CLI could not authorize the sandbox API for the student subscription")
	}
	a := api{client: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, group: "https://management.northcentralus.azuredevcompute.io/subscriptions/" + id + "/resourceGroups/rg-gittok-sav53/sandboxGroups/gittok-sav53", token: strings.TrimSpace(string(token))}
	if mode == "check" {
		if err := a.emptyInventory(ctx); err != nil {
			return err
		}
		fmt.Println("Group read check passed. Sandbox, snapshot and volume inventories are empty.")
		return nil
	}
	store, err := sandbox.OpenExperiment(dir)
	if err != nil {
		return err
	}
	defer store.Close()
	if mode == "reconcile-manual" {
		return reconcileManual(ctx, a, store, receipt)
	}
	if mode == "reserve-cleanup" {
		return reserveCleanup(ctx, a, store, policy, "independent-cleanup-v1", 500000)
	}
	if mode == "reconcile-rejected" {
		return reconcileRejected(ctx, a, store, receipt, policy)
	}
	if mode == "reconcile-process" {
		return reconcileProcess(ctx, a, store, receipt)
	}
	if mode == "reconcile-candidate" {
		return reconcileCandidate(ctx, a, store, receipt)
	}
	if mode == "reconcile-size-rejection" {
		return reconcileSizeRejection(ctx, a, store, receipt)
	}
	if mode == "reserve-index" {
		// OpenExperiment holds the exclusive database lock through the reservation.
		if ceiling != 0 {
			budget, err := store.Budget()
			if err != nil {
				return err
			}
			if ceiling <= 0 || ceiling >= budget.LimitMicros || budget.ReservedMicros+500000 > ceiling {
				return errors.New("source-index experiment ceiling reached")
			}
		}
		return reserveCleanup(ctx, a, store, policy, "source-index-"+policy, 500000)
	}
	if mode == "reconcile-index" {
		return reconcileIndex(ctx, a, store, receipt)
	}
	if mode == "reserve-candidate" {
		return reserveCleanup(ctx, a, store, policy, "2048-runtime-"+policy, 1000000)
	}
	if mode == "reserve-process" {
		return reserveCleanup(ctx, a, store, policy, "standalone-cleanup-v1", 250000)
	}
	clock := probeClock{now: time.Now, wait: func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(sampleInterval):
			return nil
		}
	}}
	return runProbe(ctx, a, store, clock, func(format string, args ...any) {
		fmt.Println(time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, args...))
	})
}
