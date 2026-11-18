// Command walkthrough-store explicitly prepares or reconciles offline storage.
// It never creates a ledger, resets history, starts a server, or invokes a model.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/walkthrough"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

const usage = `Offline walkthrough storage administration. Stop all store owners first.
Required: -operation, -ledger, -ledger-id, -window, -budget-micros,
-reservations, -artifacts. All paths are absolute; directories must exist/private.
Operations:
  init-artifacts: -declare-new (initialize existing EMPTY artifact directory)
  inspect-artifacts: confirm existing store identity durability, not payloads
  init-control: -control -artifact-id -declare-new (zero ledger history required)
  migrate-legacy: -control -artifact-id -backup-directory -failure-cooldown
    Control IS the legacy journal; migration replaces it IN PLACE.
  acknowledge-legacy: -control -artifact-id -control-id -expected-revision
    -inventory-sha256 -operator -reason -backup-directory -acknowledge-unknown-costs
    Pre-activation ONLY: permit new requests while retaining exact unknown
    legacy reservations and their full costs. Never settles or resets history.
  reconcile-control: -control -artifact-id (MUTATING offline reconciliation)
  reclaim-artifacts: -control -artifact-id -declare-history-complete
    Assert current authoritative complete history, no known omitted/newer history,
    and stopped writers. Durably detach expired artifacts and delete their bytes.
    Other unreferenced bytes must be modified at least 24 hours ago.
    Unknown paid outcomes remain unchanged.
No duplicate, irrelevant, or positional arguments. No automatic reset/recovery.
-declare-new asserts first use; missing history is never evidence of first use.
Successful storage setup does not authorize generation. Initial reconciliation
must precede later ledger activity. Failed operations may leave durable state;
never delete markers, pending files, or backups to retry.
`

func run(args []string, out, stderr io.Writer) int {
	o, err := parseOptions(args)
	if errors.Is(err, flag.ErrHelp) {
		_, _ = io.WriteString(stderr, usage)
		return 0
	}
	if err != nil {
		fmt.Fprintln(stderr, "Invalid offline store options; use -help. No operation performed.")
		return 2
	}
	result, err := walkthrough.AdministerStore(o)
	status := "acknowledged"
	code := 0
	if err != nil {
		status = "refused"
		code = 1
		fmt.Fprintln(stderr, "Store operation refused; preserve all files and check explicit configuration, ownership and prior history. Cleanup and a reported backup on failure may be partial.")
	}
	// JSON escapes operator paths; underlying errors/contents are never printed.
	response := struct {
		Status string `json:"status"`
		walkthrough.StoreAdminResult
	}{status, result}
	if json.NewEncoder(out).Encode(response) != nil {
		return 1
	}
	return code
}
func parseOptions(args []string) (walkthrough.StoreAdminOptions, error) {
	var o walkthrough.StoreAdminOptions
	bad := walkthrough.ErrStoreAdminOptions
	if len(args) > 64 {
		return o, bad
	}
	for _, a := range args {
		if len(a) > 4096 {
			return o, bad
		}
	}
	fs := flag.NewFlagSet("walkthrough-store", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	seen := map[string]bool{}
	register := func(name string, set func(string) error) {
		fs.Func(name, "", func(v string) error {
			if seen[name] {
				return bad
			}
			seen[name] = true
			return set(v)
		})
	}
	str := func(name string, target *string) { register(name, func(v string) error { *target = v; return nil }) }
	register("operation", func(v string) error { o.Operation = walkthrough.StoreAdminOperation(v); return nil })
	str("ledger", &o.LedgerPath)
	str("ledger-id", &o.ExpectedLedgerID)
	str("window", &o.WindowID)
	str("artifacts", &o.ArtifactDirectory)
	str("control", &o.ControlPath)
	str("artifact-id", &o.ExpectedArtifactID)
	str("backup-directory", &o.BackupDirectory)
	str("control-id", &o.ExpectedControlID)
	str("inventory-sha256", &o.ExpectedInventorySHA256)
	str("operator", &o.Operator)
	str("reason", &o.Reason)
	register("expected-revision", func(v string) (err error) { o.ExpectedRevision, err = strconv.ParseUint(v, 10, 64); return })
	fs.BoolFunc("acknowledge-unknown-costs", "", func(v string) (err error) {
		if seen["acknowledge-unknown-costs"] {
			return bad
		}
		seen["acknowledge-unknown-costs"] = true
		o.AcknowledgeUnknownCosts, err = strconv.ParseBool(v)
		return
	})
	register("budget-micros", func(v string) (err error) { o.MaxWindowMicros, err = strconv.ParseInt(v, 10, 64); return })
	register("reservations", func(v string) (err error) { o.MaxReservations, err = strconv.Atoi(v); return })
	register("failure-cooldown", func(v string) (err error) { o.FailureCooldown, err = time.ParseDuration(v); return })
	fs.BoolFunc("declare-new", "", func(v string) (err error) {
		if seen["declare-new"] {
			return bad
		}
		seen["declare-new"] = true
		o.DeclareNew, err = strconv.ParseBool(v)
		return
	})
	fs.BoolFunc("declare-history-complete", "", func(v string) (err error) {
		if seen["declare-history-complete"] {
			return bad
		}
		seen["declare-history-complete"] = true
		o.DeclareHistoryComplete, err = strconv.ParseBool(v)
		return
	})
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if fs.NArg() != 0 {
		return o, bad
	}
	allowed := map[string]bool{}
	for _, name := range []string{"operation", "ledger", "ledger-id", "window", "budget-micros", "reservations", "artifacts"} {
		if !seen[name] {
			return o, bad
		}
		allowed[name] = true
	}
	switch o.Operation {
	case walkthrough.StoreAdminInitArtifacts:
		allowed["declare-new"] = true
	case walkthrough.StoreAdminInspectArtifacts:
	case walkthrough.StoreAdminInitControl:
		allowed["declare-new"] = true
		allowed["control"] = true
		allowed["artifact-id"] = true
	case walkthrough.StoreAdminMigrateLegacy:
		allowed["control"] = true
		allowed["artifact-id"] = true
		allowed["backup-directory"] = true
		allowed["failure-cooldown"] = true
	case walkthrough.StoreAdminAcknowledgeLegacy:
		if !o.AcknowledgeUnknownCosts {
			return o, bad
		}
		for _, name := range []string{"control", "artifact-id", "control-id", "expected-revision", "inventory-sha256", "operator", "reason", "backup-directory", "acknowledge-unknown-costs"} {
			allowed[name] = true
		}
	case walkthrough.StoreAdminReclaimArtifacts:
		if !o.DeclareHistoryComplete {
			return o, bad
		}
		allowed["declare-history-complete"] = true
		allowed["control"] = true
		allowed["artifact-id"] = true
	case walkthrough.StoreAdminReconcileControl:
		allowed["control"] = true
		allowed["artifact-id"] = true
	default:
		return o, bad
	}
	for name := range allowed {
		if !seen[name] {
			return o, bad
		}
	}
	for name := range seen {
		if !allowed[name] {
			return o, bad
		}
	}
	return o, nil
}
