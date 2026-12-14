package walkthrough

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

func reconciliationInventory(t *testing.T, f controlOwnersFixture) generation.AccountingInventory {
	t.Helper()
	inv, err := f.ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	return inv
}
func reconciliationSnapshot(t *testing.T, f controlOwnersFixture) controlSnapshot {
	t.Helper()
	s := controlSnapshotFixture()
	inv := reconciliationInventory(t, f)
	s.LedgerID = inv.LedgerID()
	s.Migration = legacyAccountingAudit{LedgerID: inv.LedgerID(), WindowID: inv.WindowID(), InventorySHA256: inv.Digest()}
	return s
}
func reconciliationReserve(t *testing.T, f controlOwnersFixture, job, call string, maximum int64, settled bool) generation.Reservation {
	t.Helper()
	r, err := f.ledger.Reserve(job, call, maximum)
	if err != nil {
		t.Fatal(err)
	}
	if settled {
		if err := f.ledger.Settle(r, 10); err != nil {
			t.Fatal(err)
		}
	}
	return r
}
func reconciliationRun(t *testing.T, s controlSnapshot, f controlOwnersFixture) (controlSnapshot, controlAccountingBarriers, error) {
	t.Helper()
	before, _ := json.Marshal(s)
	ledger := controlLedgerBytes(t, f.ledgerPath)
	got, holds, err := reconcileControlSnapshot(s, reconciliationInventory(t, f), controlIntentFixture(1).Created.Add(time.Hour))
	after, _ := json.Marshal(s)
	if !bytes.Equal(before, after) || !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
		t.Fatal("reducer changed input or ledger")
	}
	if err != nil {
		if got.Version != 0 || !holds.Blocks(stableSourceIdentity{}) {
			t.Fatal("error exposed partial candidate or permissive barriers")
		}
	} else {
		controlRoundTrip(t, got)
		if !reflect.DeepEqual(s.Migration, got.Migration) {
			t.Fatal("historical audit changed")
		}
	}
	return got, holds, err
}

func TestControlReconciliationCallCrashTable(t *testing.T) {
	for _, disposition := range []string{"planned", "reserved", "dispatching", "unknown", "settled", "not_reserved"} {
		for _, ledgerState := range []string{"absent", "unsettled", "settled", "wrong maximum", "wrong actual"} {
			t.Run(disposition+"/"+ledgerState, func(t *testing.T) {
				f := controlOwners(t)
				e := controlExecutionFixture()
				c := controlCallFixture()
				c.Disposition = disposition
				if disposition == "dispatching" {
					c.PreparedSHA256 = strings.Repeat("b", 64)
				}
				if disposition == "settled" {
					v := int64(10)
					c.ActualMicros = &v
				}
				if disposition == "not_reserved" {
					e.State = executionInterrupted
					e.Eligible = false
					e.Terminal = e.Updated
				}
				e.Calls = []controlCall{c}
				if ledgerState != "absent" {
					maximum := int64(20)
					if ledgerState == "wrong maximum" {
						maximum = 21
					}
					r := reconciliationReserve(t, f, e.ID, c.ID, maximum, false)
					if ledgerState == "settled" || ledgerState == "wrong actual" {
						actual := int64(10)
						if ledgerState == "wrong actual" {
							actual = 11
						}
						if err := f.ledger.Settle(r, actual); err != nil {
							t.Fatal(err)
						}
					}
				}
				s := reconciliationSnapshot(t, f)
				s.Executions = []controlExecution{e}
				controlRoundTrip(t, s)
				got, holds, err := reconciliationRun(t, s, f)
				allowed := ledgerState != "wrong maximum" && disposition != "not_reserved" && (ledgerState != "absent" || disposition == "planned")
				if disposition == "settled" {
					allowed = ledgerState == "settled"
				}
				if disposition == "not_reserved" {
					allowed = ledgerState == "absent"
				}
				if !allowed {
					if err == nil {
						t.Fatal("accepted contradictory accounting")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				want := disposition
				if disposition != "settled" && disposition != "not_reserved" {
					want = "unknown"
					if ledgerState == "absent" {
						want = "not_reserved"
					}
				}
				call := got.Executions[0].Calls[0]
				if call.Disposition != want {
					t.Fatalf("got %s want %s", call.Disposition, want)
				}
				if want != "settled" && call.ActualMicros != nil {
					t.Fatal("invented settlement")
				}
				source, _ := sourceIdentityFor(e.Identity)
				if holds.Blocks(source) != (want == "unknown") {
					t.Fatal("incorrect crash hold")
				}
				if got.Executions[0].State != executionInterrupted || got.Executions[0].Eligible || got.Executions[0].Publication != nil {
					t.Fatal("restored runnable capability")
				}
			})
		}
	}
}

func TestControlReconciliationBootstrapAndPriorContradictions(t *testing.T) {
	f := controlOwners(t)
	empty := reconciliationSnapshot(t, f)
	first, _, err := reconciliationRun(t, empty, f)
	if err != nil {
		t.Fatal(err)
	}
	reconciliationReserve(t, f, "old", "responses-v1-1", 20, true)
	if _, _, err := reconciliationRun(t, empty, f); err != errControlAccountingUnreconciled {
		t.Fatalf("bootstrap drift: %v", err)
	}
	prior, holds, err := reconciliationRun(t, first, f)
	if err != nil || len(holds.GlobalKeys()) != 1 {
		t.Fatalf("new unclaimed settled row: %v", err)
	}
	for name, change := range map[string]func(*controlSnapshot){
		"missing row":            func(s *controlSnapshot) { s.Accounting.Entries[0].Key = strings.Repeat("f", 64) },
		"maximum":                func(s *controlSnapshot) { s.Accounting.Entries[0].MaximumMicros = 21 },
		"settled actual":         func(s *controlSnapshot) { s.Accounting.Entries[0].ActualMicros = 11 },
		"same digest incomplete": func(s *controlSnapshot) { s.Accounting.Entries = nil },
		"window":                 func(s *controlSnapshot) { s.Migration.WindowID = "other"; s.Accounting.WindowID = "other" },
		"ledger": func(s *controlSnapshot) {
			s.LedgerID = strings.Repeat("a", 32)
			s.Migration.LedgerID = s.LedgerID
			s.Accounting.LedgerID = s.LedgerID
		},
		"overflow": func(s *controlSnapshot) { s.Revision = math.MaxUint64 },
	} {
		t.Run(name, func(t *testing.T) {
			bad := cloneControlSnapshot(prior)
			change(&bad)
			if _, _, err := reconciliationRun(t, bad, f); err == nil {
				t.Fatal("accepted contradiction")
			}
		})
	}
	// A persisted settled observation cannot be reversed by an unsettled ledger.
	g := controlOwners(t)
	reconciliationReserve(t, g, "unknown", "responses-v1-1", 20, false)
	s := reconciliationSnapshot(t, g)
	cp, _, err := reconciliationRun(t, s, g)
	if err != nil {
		t.Fatal(err)
	}
	cp.Accounting.Entries[0].Settled = true
	cp.Accounting.Entries[0].ActualMicros = 10
	if _, _, err := reconciliationRun(t, cp, g); err == nil {
		t.Fatal("accepted settlement reversal")
	}
	if _, _, err := reconcileControlSnapshot(empty, generation.AccountingInventory{}, controlIntentFixture(1).Created); err == nil {
		t.Fatal("accepted unavailable inventory")
	}
	if _, _, err := reconcileControlSnapshot(prior, reconciliationInventory(t, f), time.Time{}); err == nil {
		t.Fatal("accepted zero startup time")
	}
}

func TestControlReconciliationStickyLegacyAndUnclaimed(t *testing.T) {
	f := controlOwners(t)
	s := reconciliationSnapshot(t, f)
	identity := controlExecutionFixture().Identity
	legacy := controlIntent{ID: strings.Repeat("b", 32), LegacyVersion: 2, Identity: &identity, RequestedOwner: identity.Owner, RequestedName: identity.Name, Created: controlIntentFixture(1).Created, Updated: controlIntentFixture(1).Created, Terminal: controlIntentFixture(1).Created, State: "cancelled", Interest: "cancelled", GrowthCeiling: maxControlIntentBytes}
	s.Intents = []controlIntent{legacy}
	first, _, err := reconciliationRun(t, s, f)
	if err != nil {
		t.Fatal(err)
	}
	reconciliationReserve(t, f, legacy.ID, "responses-v1-16", 20, true)
	unknown := reconciliationReserve(t, f, "evicted", "responses-v1-1", 20, false)
	next, holds, err := reconciliationRun(t, first, f)
	if err != nil {
		t.Fatal(err)
	}
	source, _ := sourceIdentityFor(identity)
	if len(holds.SourceKeys(source)) != 1 || len(holds.GlobalKeys()) != 1 {
		t.Fatal("new settled legacy key or unknown key escaped hold")
	}
	if !reflect.DeepEqual(next.Intents[0], legacy) {
		t.Fatal("cancelled legacy receipt changed")
	}
	if err := f.ledger.Settle(unknown, 10); err != nil {
		t.Fatal(err)
	}
	next.Intents = nil // Lost historical attribution strengthens source review to global.
	final, holds, err := reconciliationRun(t, next, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(holds.GlobalKeys()) != 2 || len(holds.SourceKeys(source)) != 0 {
		t.Fatal("expiry/settlement cleared evidence")
	}
	for _, row := range final.Accounting.Entries {
		if !row.ReviewRequired || !row.Settled {
			t.Fatal("sticky review lost")
		}
	}
	// Returned barrier slices and snapshot rows are independent observations.
	keys := holds.GlobalKeys()
	keys[0] = "changed"
	final.Accounting.Entries[0].ReviewRequired = false
	if len(holds.GlobalKeys()) != 2 || holds.GlobalKeys()[0] == "changed" || !holds.Blocks(source) {
		t.Fatal("derived barriers leaked mutable state")
	}
}

func TestControlReconciliationEveryOrdinalAndHistoricalAttribution(t *testing.T) {
	f := controlOwners(t)
	e := controlExecutionFixture()
	e.Calls = nil
	for n := 1; n <= 16; n++ {
		c := controlCallFixture()
		c.Ordinal = n
		c.ID = fmt.Sprintf("responses-v1-%d", n)
		e.Calls = append(e.Calls, c)
		reconciliationReserve(t, f, e.ID, c.ID, c.MaximumMicros, false)
	}
	s := reconciliationSnapshot(t, f)
	s.Executions = []controlExecution{e}
	inv := reconciliationInventory(t, f)
	for _, c := range e.Calls {
		row, ok, err := inv.Find(e.ID, c.ID)
		if err != nil || !ok || row.Key != sha256Digest([]byte(e.ID+"\x00"+c.ID)) {
			t.Fatal("call key diverges from ledger")
		}
	}
	// Immutable historical attribution survives absence of all old receipts.
	source, _ := sourceIdentityFor(e.Identity)
	s.Migration.Sources = []legacySourceBarrier{{Identity: source, Keys: []string{inv.Entries()[0].Key}}}
	got, holds, err := reconciliationRun(t, s, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(holds.SourceKeys(source)) != 16 || len(holds.GlobalKeys()) != 0 {
		t.Fatal("ordinal not held")
	}
	got.Executions[0].Identity.Owner = "alias"
	got.Executions[0].Descriptor.Identity = got.Executions[0].Identity
	got.Executions[0].Descriptor.GenerationSHA256 = strings.Repeat("d", 64)
	got.Executions[0].ContentKey, _ = contentIdentityKey(got.Executions[0].Descriptor)
	again, holds, err := reconciliationRun(t, got, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(holds.SourceKeys(source)) != 16 || again.Executions[0].Calls[15].Disposition != "unknown" {
		t.Fatal("alias/policy cleared source hold")
	}
	// A historical unmapped key stays global even if now recognizable.
	global := cloneControlSnapshot(s)
	global.Migration.Sources = nil
	global.Migration.UnmappedKeys = []string{inv.Entries()[0].Key}
	_, holds, err = reconciliationRun(t, global, f)
	if err != nil || len(holds.GlobalKeys()) != 1 {
		t.Fatalf("historical global hold narrowed: %v", err)
	}
	// Conflicting historical source and present claim must not pick one silently.
	conflict := cloneControlSnapshot(s)
	conflict.Migration.Sources[0].Identity.RepoID++
	if _, _, err := reconciliationRun(t, conflict, f); err == nil {
		t.Fatal("accepted conflicting source claim")
	}
	missing := reconciliationSnapshot(t, f)
	missing.Migration.UnmappedKeys = []string{strings.Repeat("f", 64)}
	if _, _, err := reconciliationRun(t, missing, f); err == nil {
		t.Fatal("accepted missing audit key")
	}
	// Source audit alone remains enough when receipts and executions are gone.
	onlyAudit := cloneControlSnapshot(got)
	onlyAudit.Executions = nil
	_, holds, err = reconciliationRun(t, onlyAudit, f)
	if err != nil || len(holds.SourceKeys(source)) != 1 || len(holds.GlobalKeys()) != 15 {
		t.Fatalf("lost retained attribution: %v", err)
	}
}

func TestControlReconciliationLifecycleAndReady(t *testing.T) {
	for _, state := range []executionState{executionQueued, executionReading, executionWriting, executionReviewing, executionPublishing, executionReady} {
		t.Run(string(state), func(t *testing.T) {
			f := controlOwners(t)
			e := controlExecutionFixture()
			e.State = state
			if state == executionQueued {
				e.Started = time.Time{}
				e.Deadline = time.Time{}
			}
			if state == executionPublishing || state == executionReady {
				e = controlReadyExecutionFixture()
				e.State = state
				if state == executionPublishing {
					e.ArtifactID = ""
					e.ArtifactSHA256 = ""
					e.ArtifactExpires = time.Time{}
				}
			}
			a := controlAttachedIntentFixture(e, 1)
			a.Admitted = e.Updated.Add(time.Second)
			a.Updated = a.Admitted
			b := controlAttachedIntentFixture(e, 2)
			b.State = "cancelled"
			b.Interest = "cancelled"
			b.ArtifactID = ""
			b.Terminal = b.Updated
			s := reconciliationSnapshot(t, f)
			s.Executions = []controlExecution{e}
			s.Intents = []controlIntent{a, b, controlIntentFixture(3)}
			before, _ := json.Marshal(s)
			ledger := controlLedgerBytes(t, f.ledgerPath)
			got, _, err := reconcileControlSnapshot(s, reconciliationInventory(t, f), e.Created.Add(-time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			controlRoundTrip(t, got)
			after, _ := json.Marshal(s)
			if !bytes.Equal(before, after) || !bytes.Equal(ledger, controlLedgerBytes(t, f.ledgerPath)) {
				t.Fatal("pure reduction changed input")
			}
			if !reflect.DeepEqual(b, got.Intents[1]) {
				t.Fatal("cancelled receipt changed")
			}
			if state == executionReady {
				if !reflect.DeepEqual(e, got.Executions[0]) || !reflect.DeepEqual(a, got.Intents[0]) {
					t.Fatal("ready history changed")
				}
			} else {
				reduced := got.Executions[0]
				if reduced.State != executionInterrupted || reduced.Publication != nil || reduced.Eligible || reduced.Reusable || reduced.Terminal.Before(a.Admitted) || got.Intents[0].Terminal.Before(reduced.Terminal) {
					t.Fatal("incoherent interruption")
				}
				if reduced.QueueDeadline != e.QueueDeadline || reduced.Deadline != e.Deadline || reduced.Generation != e.Generation || reduced.GrowthCeiling != e.GrowthCeiling || got.Intents[0].RetryUntil != a.RetryUntil {
					t.Fatal("startup reset immutable limits")
				}
			}
			if got.Intents[2].State != "interrupted" || got.Revision != s.Revision+1 || got.Accounting.OwnerStartRevision != got.Revision {
				t.Fatal("probe/owner reduction missing")
			}
		})
	}
	// A ready permit cannot survive a changed or absent verified cost.
	f := controlOwners(t)
	e := controlReadyExecutionFixture()
	c := controlCallFixture()
	c.Disposition = "settled"
	actual := int64(10)
	c.ActualMicros = &actual
	e.Calls = []controlCall{c}
	s := reconciliationSnapshot(t, f)
	s.Executions = []controlExecution{e}
	if _, _, err := reconciliationRun(t, s, f); err == nil {
		t.Fatal("ready missing settlement retained or converted")
	}
}

func TestControlReconciliationHistoricalSettledAndCapacity(t *testing.T) {
	f := controlOwners(t)
	reconciliationReserve(t, f, "historical", "responses-v1-1", 20, true)
	s := reconciliationSnapshot(t, f)
	got, holds, err := reconciliationRun(t, s, f)
	if err != nil || len(holds.GlobalKeys()) != 0 || got.Accounting.Entries[0].ReviewRequired {
		t.Fatalf("exact settled historical bootstrap: %v", err)
	}
	for n := 1; n <= 850; n++ {
		s.Intents = append(s.Intents, controlIntentFixture(n))
	}
	if _, _, err := reconciliationRun(t, s, f); err != errControlCapacity {
		t.Fatalf("upgrade capacity: %v", err)
	}
	// Two records cannot claim the same legacy/v3 reservation key.
	e := controlExecutionFixture()
	e.Calls = []controlCall{controlCallFixture()}
	s = reconciliationSnapshot(t, f)
	s.Executions = []controlExecution{e}
	identity := e.Identity
	s.Intents = []controlIntent{{ID: e.ID, LegacyVersion: 2, Identity: &identity, RequestedOwner: identity.Owner, RequestedName: identity.Name, Created: e.Created, Updated: e.Updated, Terminal: e.Updated, State: "failed", Interest: "attached", GrowthCeiling: maxControlIntentBytes}}
	controlRoundTrip(t, s)
	if _, _, err := reconciliationRun(t, s, f); err == nil {
		t.Fatal("accepted duplicate reservation claim")
	}
}

func TestControlReconciliationLateSettlementRetainsSourceHold(t *testing.T) {
	f := controlOwners(t)
	e := controlExecutionFixture()
	c := controlCallFixture()
	c.Disposition = "dispatching"
	c.PreparedSHA256 = strings.Repeat("b", 64)
	e.Calls = []controlCall{c}
	reservation := reconciliationReserve(t, f, e.ID, c.ID, c.MaximumMicros, false)
	s := reconciliationSnapshot(t, f)
	s.Executions = []controlExecution{e}
	first, _, err := reconciliationRun(t, s, f)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.ledger.Settle(reservation, 10); err != nil {
		t.Fatal(err)
	}
	got, holds, err := reconciliationRun(t, first, f)
	if err != nil {
		t.Fatal(err)
	}
	source, _ := sourceIdentityFor(e.Identity)
	keys := holds.SourceKeys(source)
	if len(keys) != 1 || !holds.Blocks(source) || !got.Accounting.Entries[0].Settled || !got.Accounting.Entries[0].ReviewRequired || got.Executions[0].Calls[0].Disposition != "unknown" || got.Executions[0].Calls[0].ActualMicros != nil {
		t.Fatal("settlement cleared review or fabricated control receipt")
	}
	keys[0] = "changed"
	got.Executions[0].Calls[0].Disposition = "settled"
	got.Accounting.Entries[0].ReviewRequired = false
	if holds.SourceKeys(source)[0] == "changed" || !holds.Blocks(source) {
		t.Fatal("source barrier aliases mutable output")
	}
	unrelated := source
	unrelated.RepoID++
	if holds.Blocks(unrelated) {
		t.Fatal("source hold unnecessarily global")
	}
	unrelated = source
	unrelated.Commit = strings.Repeat("b", 40)
	if holds.Blocks(unrelated) {
		t.Fatal("source hold lost commit scope")
	}
}

func TestControlReconciliationNewVerifiedPlanAndReadyContradiction(t *testing.T) {
	f := controlOwners(t)
	initial := reconciliationSnapshot(t, f)
	prior, _, err := reconciliationRun(t, initial, f)
	if err != nil {
		t.Fatal(err)
	}
	e := controlReadyExecutionFixture()
	c := controlCallFixture()
	c.Disposition = "settled"
	actual := int64(10)
	c.ActualMicros = &actual
	e.Calls = []controlCall{c}
	prior.Executions = []controlExecution{e}
	reconciliationReserve(t, f, e.ID, c.ID, c.MaximumMicros, true)
	got, holds, err := reconciliationRun(t, prior, f)
	if err != nil {
		t.Fatal(err)
	}
	source, _ := sourceIdentityFor(e.Identity)
	if holds.Blocks(source) || got.Accounting.Entries[0].ReviewRequired || !reflect.DeepEqual(got.Executions[0], e) {
		t.Fatal("durable verified plan became untracked spending or changed ready")
	}
	for name, change := range map[string]func(*controlSnapshot){
		"actual":  func(s *controlSnapshot) { a := int64(11); s.Executions[0].Calls[0].ActualMicros = &a },
		"maximum": func(s *controlSnapshot) { s.Executions[0].Calls[0].MaximumMicros = 21 },
		"unresolved publication": func(s *controlSnapshot) {
			s.Executions[0].Calls[0].Disposition = "unknown"
			s.Executions[0].Calls[0].ActualMicros = nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := cloneControlSnapshot(got)
			change(&bad)
			if _, _, err := reconciliationRun(t, bad, f); err == nil {
				t.Fatal("ready contradiction retained or silently demoted")
			}
		})
	}
	// Even empty audit collections keep their exact value; reduction must not
	// reinterpret or normalize the immutable historical audit in memory.
	empty := reconciliationSnapshot(t, f)
	empty.Migration.Sources = []legacySourceBarrier{}
	empty.Migration.UnmappedKeys = []string{}
	if _, _, err := reconciliationRun(t, empty, f); err != nil {
		t.Fatal(err)
	}
}

func TestControlReconciliationGlobalHoldCannotNarrowFromNewClaim(t *testing.T) {
	for _, kind := range []string{"legacy", "v3"} {
		t.Run(kind, func(t *testing.T) {
			f := controlOwners(t)
			s := reconciliationSnapshot(t, f)
			first, _, err := reconciliationRun(t, s, f)
			if err != nil {
				t.Fatal(err)
			}
			e := controlExecutionFixture()
			c := controlCallFixture()
			reconciliationReserve(t, f, e.ID, c.ID, c.MaximumMicros, true)
			global, holds, err := reconciliationRun(t, first, f)
			if err != nil {
				t.Fatal(err)
			}
			if len(holds.GlobalKeys()) != 1 {
				t.Fatal("setup did not establish global review")
			}
			source, _ := sourceIdentityFor(e.Identity)
			unrelated := source
			unrelated.RepoID++
			if !holds.Blocks(unrelated) {
				t.Fatal("initial hold not global")
			}
			if kind == "legacy" {
				identity := e.Identity
				global.Intents = []controlIntent{{ID: e.ID, LegacyVersion: 2, Identity: &identity, RequestedOwner: identity.Owner, RequestedName: identity.Name, Created: e.Created, Updated: e.Updated, Terminal: e.Updated, State: "failed", Interest: "attached", GrowthCeiling: maxControlIntentBytes}}
			} else {
				e.State = executionInterrupted
				e.Eligible = false
				e.Terminal = e.Updated
				c.Disposition = "unknown"
				e.Calls = []controlCall{c}
				global.Executions = []controlExecution{e}
			}
			controlRoundTrip(t, global)
			got, nextHolds, err := reconciliationRun(t, global, f)
			if err != nil {
				t.Fatal(err)
			}
			if !got.Accounting.Entries[0].ReviewRequired || !got.Accounting.Entries[0].GlobalReviewRequired {
				t.Fatal("global review flag cleared")
			}
			if len(nextHolds.GlobalKeys()) != 1 || !nextHolds.Blocks(unrelated) {
				t.Fatalf("prior global hold narrowed without explicit reconciliation: global=%v source=%v unrelatedBlocked=%v", nextHolds.GlobalKeys(), nextHolds.SourceKeys(source), nextHolds.Blocks(unrelated))
			}
		})
	}
}

func TestControlReconciliationLostAttributionCannotRestoreScope(t *testing.T) {
	f := controlOwners(t)
	e := controlExecutionFixture()
	c := controlCallFixture()
	c.Disposition = "unknown"
	e.Calls = []controlCall{c}
	reconciliationReserve(t, f, e.ID, c.ID, c.MaximumMicros, true)
	s := reconciliationSnapshot(t, f)
	s.Executions = []controlExecution{e}
	sourceHeld, holds, err := reconciliationRun(t, s, f)
	if err != nil {
		t.Fatal(err)
	}
	source, _ := sourceIdentityFor(e.Identity)
	unrelated := source
	unrelated.RepoID++
	if len(holds.SourceKeys(source)) != 1 || holds.Blocks(unrelated) {
		t.Fatal("initial source hold was widened")
	}
	forgotten := cloneControlSnapshot(sourceHeld)
	forgotten.Executions = nil
	global, holds, err := reconciliationRun(t, forgotten, f)
	if err != nil {
		t.Fatal(err)
	}
	if !holds.Blocks(unrelated) || len(holds.GlobalKeys()) != 1 {
		t.Fatal("lost attribution did not become global")
	}
	global.Executions = sourceHeld.Executions
	restored, holds, err := reconciliationRun(t, global, f)
	if err != nil {
		t.Fatal(err)
	}
	if !holds.Blocks(unrelated) || len(holds.GlobalKeys()) != 1 || !restored.Accounting.Entries[0].ReviewRequired || !restored.Accounting.Entries[0].GlobalReviewRequired {
		t.Fatal("restored claim cleared global scope without explicit review")
	}
}
