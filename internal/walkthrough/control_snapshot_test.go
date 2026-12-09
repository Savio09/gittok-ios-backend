package walkthrough

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

func controlSnapshotFixture() controlSnapshot {
	return controlSnapshot{Version: 3, StoreID: strings.Repeat("1", 32), Revision: 1, LedgerID: strings.Repeat("2", 32), ArtifactStoreID: strings.Repeat("3", 32), Migration: legacyAccountingAudit{LedgerID: strings.Repeat("2", 32), WindowID: "test", InventorySHA256: strings.Repeat("4", 64)}}
}
func controlIntentFixture(n int) controlIntent {
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	hash, _ := intentRequestFingerprint("owner", "repo")
	return controlIntent{ID: fmt.Sprintf("%032x", n), Principal: "user", KeyDigest: fmt.Sprintf("%064x", n), RequestHashVersion: 1, RequestHash: hash, RequestedOwner: "owner", RequestedName: "repo", Created: now, Updated: now, RetryUntil: now.Add(7 * 24 * time.Hour), State: "probe", Interest: "attached", GrowthCeiling: maxControlIntentBytes}
}
func TestControlCanonicalSnapshotRejectsCorruption(t *testing.T) {
	s := controlSnapshotFixture()
	s.Intents = []controlIntent{controlIntentFixture(2), controlIntentFixture(1)}
	data, err := encodeControlSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeControlSnapshot(data)
	if err != nil || decoded.Intents[0].ID != controlIntentFixture(1).ID {
		t.Fatalf("round trip: %+v %v", decoded, err)
	}
	for name, bad := range map[string][]byte{
		"whitespace": append([]byte(" "), data...),
		"trailing":   append(append([]byte(nil), data...), byte(' ')),
		"duplicate":  bytes.Replace(data, []byte(`"version":3`), []byte(`"version":3,"version":3`), 1),
		"unknown":    bytes.Replace(data, []byte(`"version":3`), []byte(`"version":3,"extra":1`), 1),
		"checksum":   bytes.Replace(data, []byte(`"principal":"user"`), []byte(`"principal":"evil"`), 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeControlSnapshot(bad); err == nil {
				t.Fatal("accepted corrupt encoding")
			}
		})
	}
}
func TestControlSnapshotRejectsConflictingAndUnauditedState(t *testing.T) {
	for name, change := range map[string]func(*controlSnapshot){
		"zero audit":   func(s *controlSnapshot) { s.Migration = legacyAccountingAudit{} },
		"wrong ledger": func(s *controlSnapshot) { s.Migration.LedgerID = strings.Repeat("a", 32) },
		"duplicate ID": func(s *controlSnapshot) { s.Intents = append(s.Intents, s.Intents[0]) },
		"duplicate key": func(s *controlSnapshot) {
			i := s.Intents[0]
			i.ID = strings.Repeat("b", 32)
			s.Intents = append(s.Intents, i)
		},
		"dangling attachment": func(s *controlSnapshot) { s.Intents[0].ExecutionID = strings.Repeat("a", 32) },
		"bad hash":            func(s *controlSnapshot) { s.Intents[0].RequestHash = strings.Repeat("a", 64) },
		"unreserved probe":    func(s *controlSnapshot) { s.Intents[0].GrowthCeiling = 1 },
		"duplicate uncertainty": func(s *controlSnapshot) {
			s.Migration.UnmappedKeys = []string{strings.Repeat("c", 64), strings.Repeat("c", 64)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := controlSnapshotFixture()
			s.Intents = []controlIntent{controlIntentFixture(1)}
			change(&s)
			if _, err := encodeControlSnapshot(s); err == nil {
				t.Fatal("accepted invalid state")
			}
		})
	}
}
func TestControlCapacityReservesFutureGrowth(t *testing.T) {
	s := controlSnapshotFixture()
	for i := 1; i <= 1100; i++ {
		s.Intents = append(s.Intents, controlIntentFixture(i))
	}
	if _, err := encodeControlSnapshot(s); err != errControlCapacity {
		t.Fatalf("small records oversubscribed future bytes: %v", err)
	}
	s.Intents = s.Intents[:100]
	if _, err := encodeControlSnapshot(s); err != nil {
		t.Fatal(err)
	}
}
func TestControlCallIdentityAndFundedBounds(t *testing.T) {
	good := controlCall{Ordinal: 16, ID: "responses-v1-16", Role: "reviewer", Model: "gpt-5.4", PolicySHA256: strings.Repeat("a", 64), MaxInputBytes: 1024, MaxOutputTokens: 100, MaximumMicros: 20, Disposition: "planned"}
	if validateControlCall(good) != nil {
		t.Fatal("valid historical ID rejected")
	}
	for _, id := range []string{"responses-v1-0", "responses-v1-01", "responses-v1-17", "responses-v1-1", "arbitrary"} {
		bad := good
		bad.ID = id
		if validateControlCall(bad) == nil {
			t.Fatalf("accepted %s at ordinal 16", id)
		}
	}
	for _, model := range []string{"", "invalid model", strings.Repeat("a", 129)} {
		bad := good
		bad.Model = model
		if validateControlCall(bad) == nil {
			t.Fatal("model diverges from Engine")
		}
	}
	bad := good
	v := int64(21)
	bad.ActualMicros = &v
	bad.Disposition = "settled"
	if validateControlCall(bad) == nil {
		t.Fatal("actual exceeded reservation")
	}
}
func TestControlCopyIsIndependent(t *testing.T) {
	s := controlSnapshotFixture()
	s.Migration.Sources = []legacySourceBarrier{{Identity: stableSourceIdentity{42, strings.Repeat("a", 40)}, Keys: []string{strings.Repeat("b", 64)}}}
	copied := cloneControlSnapshot(s)
	copied.Migration.Sources[0].Keys[0] = "changed"
	a, _ := json.Marshal(s)
	if bytes.Contains(a, []byte("changed")) {
		t.Fatal("copy shares barrier slice")
	}
}

func controlExecutionFixture() controlExecution {
	d := contentIdentityFixture()
	key, _ := contentIdentityKey(d)
	now := controlIntentFixture(1).Created
	return controlExecution{ID: strings.Repeat("a", 32), Identity: d.Identity, Descriptor: d, ContentKey: key, State: executionWriting, Eligible: true, Generation: 1, Created: now, Updated: now.Add(time.Second), QueueDeadline: now.Add(30 * time.Second), Started: now, Deadline: now.Add(2 * time.Minute), AcquisitionLimits: analysis.DefaultLimits(), MaxCalls: 16, MaxGenerationMicros: 1000, GrowthCeiling: maxControlExecutionBytes}
}
func TestControlExecutionRejectsConflictingClaimsAndPublication(t *testing.T) {
	for name, change := range map[string]func(*controlSnapshot){
		"duplicate call ordinal": func(s *controlSnapshot) {
			s.Executions[0].Calls = []controlCall{controlCallFixture(), controlCallFixture()}
		},
		"duplicate active content": func(s *controlSnapshot) {
			e := s.Executions[0]
			e.ID = strings.Repeat("b", 32)
			s.Executions = append(s.Executions, e)
		},
		"wrong descriptor": func(s *controlSnapshot) { s.Executions[0].Descriptor.Identity.RepoID++ },
		"unfunded plan": func(s *controlSnapshot) {
			s.Executions[0].MaxGenerationMicros = 1
			s.Executions[0].Calls = []controlCall{controlCallFixture()}
		},
		"prepared capability substitute": func(s *controlSnapshot) {
			c := controlCallFixture()
			c.Disposition = "dispatching"
			s.Executions[0].Calls = []controlCall{c}
		},
		"ready without permit": func(s *controlSnapshot) { s.Executions[0].State = executionReady },
		"unknown publication": func(s *controlSnapshot) {
			e := &s.Executions[0]
			c := controlCallFixture()
			c.Disposition = "unknown"
			e.Calls = []controlCall{c}
			e.State = executionPublishing
			e.Publication = &publicationPermit{ExecutionID: e.ID, Generation: e.Generation, ArtifactID: strings.Repeat("c", 32), PayloadSHA256: strings.Repeat("d", 64), VisibilityGeneration: 1, Deadline: e.Deadline}
		},
		"partial compact active": func(s *controlSnapshot) { s.Executions[0].GrowthCeiling = 4000 },
		"shared artifact claim": func(s *controlSnapshot) {
			e := &s.Executions[0]
			e.State = executionPublishing
			e.Publication = &publicationPermit{ExecutionID: e.ID, Generation: e.Generation, ArtifactID: strings.Repeat("c", 32), PayloadSHA256: strings.Repeat("d", 64), VisibilityGeneration: 1, Deadline: e.Deadline}
			other := *e
			other.ID = strings.Repeat("b", 32)
			other.Descriptor.Identity.RepoID++
			other.Identity = other.Descriptor.Identity
			other.ContentKey, _ = contentIdentityKey(other.Descriptor)
			p := *e.Publication
			p.ExecutionID = other.ID
			other.Publication = &p
			s.Executions = append(s.Executions, other)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := controlSnapshotFixture()
			s.Executions = []controlExecution{controlExecutionFixture()}
			change(&s)
			if _, err := encodeControlSnapshot(s); err == nil {
				t.Fatal("accepted invalid execution")
			}
		})
	}
}
func controlCallFixture() controlCall {
	return controlCall{Ordinal: 1, ID: "responses-v1-1", Role: "writer", Model: "gpt-5.4", PolicySHA256: strings.Repeat("a", 64), MaxInputBytes: 1024, MaxOutputTokens: 100, MaximumMicros: 20, Disposition: "planned"}
}
func TestControlExecutionRoundTripCopiesNestedState(t *testing.T) {
	s := controlSnapshotFixture()
	e := controlExecutionFixture()
	e.Calls = []controlCall{controlCallFixture()}
	cost := int64(10)
	e.Calls[0].Disposition = "settled"
	e.Calls[0].ActualMicros = &cost
	e.State = executionReady
	e.ArtifactID = strings.Repeat("c", 32)
	e.ArtifactSHA256 = strings.Repeat("d", 64)
	e.ArtifactExpires = e.Created.Add(time.Hour)
	e.Publication = &publicationPermit{ExecutionID: e.ID, Generation: 1, ArtifactID: e.ArtifactID, PayloadSHA256: e.ArtifactSHA256, VisibilityGeneration: 1, Deadline: e.Deadline}
	e.Attempts = []controlPathAttempt{{strings.Repeat("e", 64), "retained"}}
	s.Executions = []controlExecution{e}
	i := controlIntentFixture(1)
	identity := e.Identity
	descriptor := e.Descriptor
	i.Identity = &identity
	i.Descriptor = &descriptor
	i.ContentKey = e.ContentKey
	i.ExecutionID = e.ID
	i.ArtifactID = e.ArtifactID
	i.State = "ready"
	i.Admitted = e.Created
	s.Intents = []controlIntent{i}
	raw, err := encodeControlSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeControlSnapshot(raw)
	if err != nil {
		t.Fatal(err)
	}
	copy := cloneControlSnapshot(decoded)
	*copy.Executions[0].Calls[0].ActualMicros = 19
	copy.Executions[0].Publication.ArtifactID = "changed"
	copy.Executions[0].Attempts[0].Outcome = "changed"
	copy.Intents[0].Identity.Name = "changed"
	copy.Intents[0].Descriptor.Identity.Name = "changed"
	after, err := encodeControlSnapshot(decoded)
	if err != nil || !bytes.Equal(raw, after) {
		t.Fatalf("nested aliases changed snapshot: %v", err)
	}
}
func TestControlFullRecordCeilingsCoverEscapedFutureFields(t *testing.T) {
	// Fill independently bounded variable fields: JSON expands '<' sixfold.
	s := controlSnapshotFixture()
	i := controlIntentFixture(1)
	i.Principal = strings.Repeat("<", 512)
	i.RequestedOwner = strings.Repeat("a", 39)
	i.RequestedName = strings.Repeat("b", 100)
	i.RequestHash, _ = intentRequestFingerprint(i.RequestedOwner, i.RequestedName)
	e := controlExecutionFixture()
	e.AcquisitionLimits.MaxAPICalls = 128
	e.APIAttempts = 128
	e.ConsumedBytes = e.AcquisitionLimits.MaxTotalBytes
	e.MaxGenerationMicros = math.MaxInt64
	for n := 1; n <= 128; n++ {
		e.Attempts = append(e.Attempts, controlPathAttempt{fmt.Sprintf("%064x", n), "unavailable"})
	}
	for n := 1; n <= 16; n++ {
		c := controlCallFixture()
		c.Ordinal = n
		c.ID = fmt.Sprintf("responses-v1-%d", n)
		c.Model = strings.Repeat("a", 128)
		c.Role = "reviewer"
		c.MaximumMicros = math.MaxInt64 / 16
		c.MaxInputBytes = 4 << 20
		c.MaxOutputTokens = 64000
		c.PreparedSHA256 = strings.Repeat("f", 64)
		c.Disposition = "settled"
		actual := c.MaximumMicros
		c.ActualMicros = &actual
		e.Calls = append(e.Calls, c)
	}
	s.Intents = []controlIntent{i}
	s.Executions = []controlExecution{e}
	if _, err := encodeControlSnapshot(s); err != nil {
		t.Fatal(err)
	}
}
func TestControlAuditAcceptsEveryLedgerWindowGrammar(t *testing.T) {
	s := controlSnapshotFixture()
	s.Migration.WindowID = ".operator-window"
	if _, err := encodeControlSnapshot(s); err != nil {
		t.Fatalf("valid ledger window rejected: %v", err)
	}
}

func TestControlDecodeBoundsBeforeAllocatingRecords(t *testing.T) {
	good := []byte(`{"calls":[` + strings.TrimSuffix(strings.Repeat(`{},`, 16), ",") + `]}`)
	if !boundedControlJSON(good) {
		t.Fatal("bounded call list refused")
	}
	for name, bad := range map[string][]byte{
		"oversized calls":    []byte(`{"calls":[` + strings.TrimSuffix(strings.Repeat(`{},`, 17), ",") + `]}`),
		"unknown collection": []byte(`{"unknown":[]}`),
		"duplicate":          []byte(`{"version":3,"version":3}`),
		"depth":              []byte(strings.Repeat(`{"x":`, 20) + `1` + strings.Repeat(`}`, 20)),
		"invalid utf8":       []byte{'{', '"', 'x', '"', ':', '"', 255, '"', '}'},
	} {
		t.Run(name, func(t *testing.T) {
			if boundedControlJSON(bad) {
				t.Fatal("unbounded input reached typed decode")
			}
		})
	}
}

func TestControlCallIDsLocateExactLedgerInventoryEntries(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ledger.json")
	limits := generation.LedgerLimits{MaxWindowMicros: 10000, WindowID: ".operator-window"}
	if err := generation.InitializeLedger(path, limits, limits.WindowID); err != nil {
		t.Fatal(err)
	}
	ledger, err := generation.OpenLedger(path, limits, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	execution := controlExecutionFixture()
	for ordinal := 1; ordinal <= 16; ordinal++ {
		call := controlCallFixture()
		call.Ordinal = ordinal
		call.ID = fmt.Sprintf("responses-v1-%d", ordinal)
		if err := validateControlCall(call); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.Reserve(execution.ID, call.ID, int64(ordinal)); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := ledger.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	for ordinal := 1; ordinal <= 16; ordinal++ {
		entry, found, err := inventory.Find(execution.ID, fmt.Sprintf("responses-v1-%d", ordinal))
		if err != nil || !found || entry.MaximumMicros != int64(ordinal) {
			t.Fatalf("ordinal %d: %+v %v %v", ordinal, entry, found, err)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("inventory altered ledger bytes")
	}
}
func TestControlLegacyReceiptHasNoInventedIdentityOrKey(t *testing.T) {
	s := controlSnapshotFixture()
	i := controlIntentFixture(1)
	identity := contentIdentityFixture().Identity
	i.LegacyVersion = 1
	i.Principal = ""
	i.KeyDigest = ""
	i.RequestHash = ""
	i.RequestHashVersion = 0
	i.RetryUntil = time.Time{}
	i.Identity = &identity
	i.State = "interrupted"
	i.Reason = "interrupted"
	s.Intents = []controlIntent{i}
	raw, err := encodeControlSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := decodeControlSnapshot(raw)
	if err != nil || restored.Intents[0].Principal != "" || restored.Intents[0].Identity == nil || *restored.Intents[0].Identity != identity {
		t.Fatalf("lost ownerless legacy: %v", err)
	}
	for _, mutate := range []func(*controlIntent){func(i *controlIntent) { i.KeyDigest = strings.Repeat("a", 64) }, func(i *controlIntent) { i.ExecutionID = strings.Repeat("a", 32) }, func(i *controlIntent) { i.State = "ready" }, func(i *controlIntent) { i.LegacyVersion = 3 }} {
		bad := cloneControlSnapshot(s)
		mutate(&bad.Intents[0])
		if _, err := encodeControlSnapshot(bad); err == nil {
			t.Fatal("legacy invented linkage accepted")
		}
	}
}

func controlAttachedIntentFixture(e controlExecution, n int) controlIntent {
	i := controlIntentFixture(n)
	identity, descriptor := e.Identity, e.Descriptor
	i.Identity = &identity
	i.Descriptor = &descriptor
	i.ContentKey = e.ContentKey
	i.ExecutionID = e.ID
	i.State = string(e.State)
	i.ArtifactID = e.ArtifactID
	i.Admitted = e.Created
	i.Updated = e.Updated
	return i
}
func controlReadyExecutionFixture() controlExecution {
	e := controlExecutionFixture()
	e.State = executionReady
	e.ArtifactID = strings.Repeat("c", 32)
	e.ArtifactSHA256 = strings.Repeat("d", 64)
	e.ArtifactExpires = e.Created.Add(time.Hour)
	e.Publication = &publicationPermit{ExecutionID: e.ID, Generation: e.Generation, ArtifactID: e.ArtifactID, PayloadSHA256: e.ArtifactSHA256, VisibilityGeneration: 1, Deadline: e.Deadline}
	return e
}
func controlRoundTrip(t *testing.T, s controlSnapshot) controlSnapshot {
	t.Helper()
	raw, err := encodeControlSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeControlSnapshot(raw)
	if err != nil {
		t.Fatal(err)
	}
	return got
}
func TestControlCancelledInterestDoesNotBlockSharedPublication(t *testing.T) {
	s := controlSnapshotFixture()
	e := controlReadyExecutionFixture()
	e.State = executionPublishing
	e.ArtifactID = ""
	e.ArtifactSHA256 = ""
	e.ArtifactExpires = time.Time{}
	a, b := controlAttachedIntentFixture(e, 1), controlAttachedIntentFixture(e, 2)
	a.Interest = "cancelled"
	a.State = "cancelled"
	a.Terminal = a.Updated
	a.Reason = "cancelled"
	s.Executions = []controlExecution{e}
	s.Intents = []controlIntent{a, b}
	s = controlRoundTrip(t, s)
	s.Executions[0].State = executionReady
	s.Executions[0].ArtifactID = e.Publication.ArtifactID
	s.Executions[0].ArtifactSHA256 = e.Publication.PayloadSHA256
	s.Executions[0].ArtifactExpires = e.Created.Add(time.Hour)
	s.Executions[0].Updated = e.Updated.Add(time.Second)
	s.Intents[1].State = "ready"
	s.Intents[1].ArtifactID = e.Publication.ArtifactID
	s.Intents[1].Updated = s.Executions[0].Updated
	ready := controlRoundTrip(t, s)
	if ready.Intents[0].State != "cancelled" || ready.Intents[0].ArtifactID != "" || ready.Intents[0].ExecutionID != e.ID || *ready.Intents[0].Identity != e.Identity || ready.Intents[1].ArtifactID != e.Publication.ArtifactID {
		t.Fatal("cancellation changed identity or blocked other caller")
	}
	// Cancellation removes interest, never the immutable attachment checks.
	ready.Intents[0].Identity.RepoID++
	if _, err := encodeControlSnapshot(ready); err == nil {
		t.Fatal("cancelled receipt rebound to different source")
	}
}
func TestControlUnresolvedTerminalRetainsSettlementGrowth(t *testing.T) {
	for _, disposition := range []string{"planned", "reserved", "dispatching", "unknown"} {
		t.Run(disposition, func(t *testing.T) {
			s := controlSnapshotFixture()
			e := controlExecutionFixture()
			e.State = executionInterrupted
			e.Eligible = false
			e.Terminal = e.Updated
			e.Reason = "provider_outcome_unknown"
			c := controlCallFixture()
			c.Disposition = disposition
			c.PreparedSHA256 = strings.Repeat("b", 64)
			c.MaximumMicros = math.MaxInt64
			e.MaxGenerationMicros = math.MaxInt64
			e.Calls = []controlCall{c}
			s.Executions = []controlExecution{e}
			durable := controlRoundTrip(t, s)
			compact := cloneControlSnapshot(durable)
			for n := 0; n < 5; n++ {
				raw, _ := json.Marshal(compact.Executions[0])
				compact.Executions[0].GrowthCeiling = len(raw)
			}
			if _, err := encodeControlSnapshot(compact); err == nil {
				t.Error("released future settlement growth for unresolved terminal")
			}
			for _, actual := range []int64{0, math.MaxInt64} {
				settled := cloneControlSnapshot(durable)
				settled.Executions[0].Calls[0].Disposition = "settled"
				settled.Executions[0].Calls[0].ActualMicros = &actual
				settled.Executions[0].Updated = e.Updated.Add(time.Hour)
				got := controlRoundTrip(t, settled)
				if got.Executions[0].GrowthCeiling != durable.Executions[0].GrowthCeiling || got.Executions[0].Terminal != e.Terminal {
					t.Fatal("settlement acquired capacity or rewrote terminal history")
				}
			}
		})
	}
}
func TestControlHistoricalChronologyRejectsImpossibleTimes(t *testing.T) {
	terminal := func() controlExecution {
		e := controlExecutionFixture()
		e.State = executionFailed
		e.Eligible = false
		e.Terminal = e.Updated
		return e
	}
	for name, change := range map[string]func(*controlSnapshot){
		"terminal started before creation": func(s *controlSnapshot) {
			e := terminal()
			e.Started = e.Created.Add(-time.Hour)
			e.Deadline = e.Created.Add(-2 * time.Hour)
			s.Executions = []controlExecution{e}
		},
		"terminal started after update": func(s *controlSnapshot) {
			e := terminal()
			e.Started = e.Updated.Add(time.Second)
			s.Executions = []controlExecution{e}
		},
		"terminal precedes worker start": func(s *controlSnapshot) {
			e := terminal()
			e.Started = e.Created.Add(time.Second)
			e.Terminal = e.Created
			s.Executions = []controlExecution{e}
		},
		"terminal deadline without start": func(s *controlSnapshot) {
			e := terminal()
			e.Started = time.Time{}
			s.Executions = []controlExecution{e}
		},
		"terminal start without deadline": func(s *controlSnapshot) {
			e := terminal()
			e.Deadline = time.Time{}
			s.Executions = []controlExecution{e}
		},
		"terminal calls without worker": func(s *controlSnapshot) {
			e := terminal()
			e.Started = time.Time{}
			e.Deadline = time.Time{}
			e.Calls = []controlCall{controlCallFixture()}
			s.Executions = []controlExecution{e}
		},
		"worker starts at queue expiry": func(s *controlSnapshot) {
			e := controlExecutionFixture()
			e.Started = e.QueueDeadline
			e.Updated = e.Started
			s.Executions = []controlExecution{e}
		},
		"worker starts after queue expiry": func(s *controlSnapshot) {
			e := controlExecutionFixture()
			e.Started = e.QueueDeadline.Add(time.Second)
			e.Updated = e.Started
			s.Executions = []controlExecution{e}
		},
		"ready receipt terminal before creation": func(s *controlSnapshot) {
			e := controlReadyExecutionFixture()
			i := controlAttachedIntentFixture(e, 1)
			i.Terminal = i.Created.Add(-time.Hour)
			s.Executions = []controlExecution{e}
			s.Intents = []controlIntent{i}
		},
		"ready receipt terminal nonzero": func(s *controlSnapshot) {
			e := controlReadyExecutionFixture()
			i := controlAttachedIntentFixture(e, 1)
			i.Terminal = i.Updated
			s.Executions = []controlExecution{e}
			s.Intents = []controlIntent{i}
		},
		"admitted after execution terminal": func(s *controlSnapshot) {
			e := terminal()
			i := controlAttachedIntentFixture(e, 1)
			i.Admitted = e.Terminal.Add(time.Hour)
			i.Updated = i.Admitted
			i.Terminal = i.Admitted
			s.Executions = []controlExecution{e}
			s.Intents = []controlIntent{i}
		},
		"admitted before execution exists": func(s *controlSnapshot) {
			e := terminal()
			i := controlAttachedIntentFixture(e, 1)
			i.Created = e.Created.Add(-time.Hour)
			i.RetryUntil = i.Created.Add(7 * 24 * time.Hour)
			i.Admitted = i.Created
			i.Terminal = e.Terminal
			s.Executions = []controlExecution{e}
			s.Intents = []controlIntent{i}
		},
		"receipt terminal before admission": func(s *controlSnapshot) {
			e := terminal()
			i := controlAttachedIntentFixture(e, 1)
			i.Terminal = i.Created
			i.Admitted = i.Created.Add(time.Second)
			s.Executions = []controlExecution{e}
			s.Intents = []controlIntent{i}
		},
		"receipt terminal before shared failure": func(s *controlSnapshot) {
			e := terminal()
			i := controlAttachedIntentFixture(e, 1)
			i.Terminal = i.Created
			s.Executions = []controlExecution{e}
			s.Intents = []controlIntent{i}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := controlSnapshotFixture()
			change(&s)
			if _, err := encodeControlSnapshot(s); err == nil {
				t.Fatal("impossible durable history accepted")
			}
		})
	}
}
func TestControlHistoricalChronologyAllowsQueueFailureAndLaterUpdates(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(fmt.Sprintf("started_%v", started), func(t *testing.T) {
			s := controlSnapshotFixture()
			e := controlExecutionFixture()
			e.State = executionFailed
			e.Eligible = false
			e.Terminal = e.Updated
			if !started {
				e.Started = time.Time{}
				e.Deadline = time.Time{}
			}
			i := controlAttachedIntentFixture(e, 1)
			i.Terminal = e.Terminal
			s.Executions = []controlExecution{e}
			s.Intents = []controlIntent{i}
			controlRoundTrip(t, s)
		})
	}
	s := controlSnapshotFixture()
	e := controlReadyExecutionFixture()
	e.Updated = e.Publication.Deadline.Add(time.Second)
	i := controlAttachedIntentFixture(e, 1)
	// Updated can change after publication; ready has no terminal outcome yet.
	s.Executions = []controlExecution{e}
	s.Intents = []controlIntent{i}
	controlRoundTrip(t, s)
	// Joining existing ready content after queue expiry is a legal admission.
	i.Created = e.Updated
	i.Admitted = e.Updated
	i.RetryUntil = i.Created.Add(7 * 24 * time.Hour)
	s.Intents[0] = i
	controlRoundTrip(t, s)
}

func TestControlCancelledInterestCannotRebindRetainedArtifact(t *testing.T) {
	s := controlSnapshotFixture()
	e := controlReadyExecutionFixture()
	i := controlAttachedIntentFixture(e, 1)
	i.Interest = "cancelled"
	s.Executions = []controlExecution{e}
	s.Intents = []controlIntent{i}
	t.Run("correct retained ready artifact", func(t *testing.T) { controlRoundTrip(t, s) })
	t.Run("terminal cancelled omits shared ready artifact", func(t *testing.T) {
		cancelled := cloneControlSnapshot(s)
		cancelled.Intents[0].State = "cancelled"
		cancelled.Intents[0].ArtifactID = ""
		cancelled.Intents[0].Terminal = i.Updated
		cancelled.Intents[0].Reason = "cancelled"
		controlRoundTrip(t, cancelled)
	})
	t.Run("resealed unrelated artifact rejected", func(t *testing.T) {
		bad := cloneControlSnapshot(s)
		bad.Intents[0].ArtifactID = strings.Repeat("e", 32)
		if _, err := encodeControlSnapshot(bad); err == nil {
			t.Error("cancelled interest bypassed artifact binding on encode")
		}
		// Recompute the checksum directly: the invalid linkage must be rejected
		// independently of checksum validity, including on a canonical restore.
		payload, err := json.Marshal(bad)
		if err != nil {
			t.Fatal(err)
		}
		resealed, err := json.Marshal(controlEnvelope{Snapshot: bad, SHA256: sha256Digest(payload)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decodeControlSnapshot(resealed); err == nil {
			t.Fatal("resealed unrelated artifact survived restore")
		}
	})
}

func controlCheckpointFixture(s controlSnapshot) *controlAccountingCheckpoint {
	return &controlAccountingCheckpoint{Version: 1, LedgerID: s.LedgerID, WindowID: s.Migration.WindowID, InventorySHA256: strings.Repeat("e", 64), OwnerStartRevision: s.Revision, Entries: []controlAccountingObservation{{Key: strings.Repeat("f", 64), MaximumMicros: 20, ReviewRequired: true}}}
}

func TestControlCheckpointCanonicalOwnership(t *testing.T) {
	s := controlSnapshotFixture()
	s.Accounting = controlCheckpointFixture(s)
	s.Accounting.Entries[0].GlobalReviewRequired = true
	s.Accounting.Entries = append(s.Accounting.Entries, controlAccountingObservation{Key: strings.Repeat("a", 64), MaximumMicros: 30, ActualMicros: 10, Settled: true})
	before, _ := json.Marshal(s)
	data, err := encodeControlSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeControlSnapshot(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.Accounting.Entries[0].Key != strings.Repeat("a", 64) {
		t.Fatal("checkpoint not canonical")
	}
	after, _ := json.Marshal(s)
	if !bytes.Equal(before, after) {
		t.Fatal("encoder mutated input")
	}
	copy := cloneControlSnapshot(s)
	copy.Accounting.OwnerStartRevision = 2
	copy.Accounting.Entries[0].ReviewRequired = false
	copy.Accounting.Entries[0].GlobalReviewRequired = false
	after, _ = json.Marshal(s)
	if !bytes.Equal(before, after) {
		t.Fatal("checkpoint aliases cloned snapshot")
	}
	got.Accounting.Entries[0].MaximumMicros = 1
	after, _ = json.Marshal(s)
	if !bytes.Equal(before, after) {
		t.Fatal("decoder aliases input")
	}
	for name, bad := range map[string][]byte{
		"unknown":   bytes.Replace(data, []byte(`"review_required":true`), []byte(`"review_required":true,"extra":1`), 1),
		"alias":     bytes.Replace(data, []byte(`"settled":false`), []byte(`"ſettled":false`), 1),
		"duplicate": bytes.Replace(data, []byte(`"owner_start_revision":1`), []byte(`"owner_start_revision":1,"owner_start_revision":1`), 1),
		"checksum":  bytes.Replace(data, []byte(`"review_required":true`), []byte(`"review_required":false`), 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeControlSnapshot(bad); err == nil {
				t.Fatal("accepted noncanonical checkpoint")
			}
		})
	}
}

func TestControlCheckpointRejectsInvalidObservations(t *testing.T) {
	for name, change := range map[string]func(*controlSnapshot){
		"version":         func(s *controlSnapshot) { s.Accounting.Version = 2 },
		"ledger":          func(s *controlSnapshot) { s.Accounting.LedgerID = strings.Repeat("a", 32) },
		"window":          func(s *controlSnapshot) { s.Accounting.WindowID = "another" },
		"digest":          func(s *controlSnapshot) { s.Accounting.InventorySHA256 = "bad" },
		"owner zero":      func(s *controlSnapshot) { s.Accounting.OwnerStartRevision = 0 },
		"owner future":    func(s *controlSnapshot) { s.Accounting.OwnerStartRevision = s.Revision + 1 },
		"key":             func(s *controlSnapshot) { s.Accounting.Entries[0].Key = strings.Repeat("A", 64) },
		"duplicate key":   func(s *controlSnapshot) { s.Accounting.Entries = append(s.Accounting.Entries, s.Accounting.Entries[0]) },
		"zero maximum":    func(s *controlSnapshot) { s.Accounting.Entries[0].MaximumMicros = 0 },
		"negative actual": func(s *controlSnapshot) { s.Accounting.Entries[0].ActualMicros = -1 },
		"over maximum": func(s *controlSnapshot) {
			s.Accounting.Entries[0].Settled = true
			s.Accounting.Entries[0].ActualMicros = 21
		},
		"global without review": func(s *controlSnapshot) {
			s.Accounting.Entries[0].ReviewRequired = false
			s.Accounting.Entries[0].GlobalReviewRequired = true
		},
		"unsettled actual": func(s *controlSnapshot) { s.Accounting.Entries[0].ActualMicros = 1 },
		"count": func(s *controlSnapshot) {
			for n := 1; n <= 4096; n++ {
				s.Accounting.Entries = append(s.Accounting.Entries, controlAccountingObservation{Key: fmt.Sprintf("%064x", n), MaximumMicros: 1})
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := controlSnapshotFixture()
			s.Accounting = controlCheckpointFixture(s)
			change(&s)
			if _, err := encodeControlSnapshot(s); err == nil {
				t.Fatal("accepted invalid checkpoint")
			}
			payload, _ := json.Marshal(s)
			raw, _ := json.Marshal(controlEnvelope{s, sha256Digest(payload)})
			if _, err := decodeControlSnapshot(raw); err == nil {
				t.Fatal("accepted resealed invalid checkpoint")
			}
			if name == "count" && boundedControlJSON(raw) {
				t.Fatal("oversized checkpoint reached typed allocation")
			}
		})
	}
	s := controlSnapshotFixture()
	s.Accounting = controlCheckpointFixture(s)
	s.Revision = 2
	controlRoundTrip(t, s) // Owner start is historical; later revisions are allowed.
}

func TestControlCheckpointMaximumEncodedBound(t *testing.T) {
	s := controlSnapshotFixture()
	s.Revision = math.MaxUint64
	s.Migration.WindowID = strings.Repeat("w", 128)
	s.Accounting = controlCheckpointFixture(s)
	s.Accounting.Entries = []controlAccountingObservation{}
	empty, _ := json.Marshal(s.Accounting)
	for n := 0; n < maxControlRecords; n++ {
		s.Accounting.Entries = append(s.Accounting.Entries, controlAccountingObservation{Key: fmt.Sprintf("%064x", n), MaximumMicros: math.MaxInt64, ActualMicros: math.MaxInt64, Settled: true, ReviewRequired: true, GlobalReviewRequired: true})
	}
	row, _ := json.Marshal(s.Accounting.Entries[0])
	raw, _ := json.Marshal(s.Accounting)
	want := len(empty) + maxControlRecords*len(row) + maxControlRecords - 1
	if len(raw) != want || len(raw) > maxControlAccountingBytes {
		t.Fatalf("maximum checkpoint %d, formula %d, cap %d", len(raw), want, maxControlAccountingBytes)
	}
	encoded, err := encodeControlSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > maxControlBytes {
		t.Fatal("aggregate encoded bound exceeded")
	}
	if _, err := decodeControlSnapshot(encoded); err != nil {
		t.Fatal(err)
	}
	t.Logf("maximum checkpoint: %d bytes; maximum row: %d; envelope: %d", len(raw), len(row), len(encoded))
}

func TestControlCheckpointUpgradePreservesOldCapacity(t *testing.T) {
	s := controlSnapshotFixture()
	for n := 1; n <= 850; n++ {
		s.Intents = append(s.Intents, controlIntentFixture(n))
	}
	old, err := encodeControlSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(old, []byte(`"accounting"`)) {
		t.Fatal("old-v3 encoding changed")
	}
	got, err := decodeControlSnapshot(old)
	if err != nil || got.Accounting != nil {
		t.Fatalf("old-v3 decode: %v", err)
	}
	got.Accounting = controlCheckpointFixture(got)
	if _, err := encodeControlSnapshot(got); err != errControlCapacity {
		t.Fatalf("upgrade did not reserve full checkpoint growth: %v", err)
	}
	again, err := encodeControlSnapshot(s)
	if err != nil || !bytes.Equal(old, again) {
		t.Fatal("failed upgrade changed original")
	}
	got.Intents = got.Intents[:700]
	if _, err := encodeControlSnapshot(got); err != nil {
		t.Fatal(err)
	}
}

func TestControlNotReservedTerminalOnly(t *testing.T) {
	e := controlExecutionFixture()
	e.State = executionInterrupted
	e.Eligible = false
	e.Terminal = e.Updated
	c := controlCallFixture()
	c.Disposition = "not_reserved"
	e.Calls = []controlCall{c}
	// Terminal absence is immutable; it needs no future settlement capacity.
	e.GrowthCeiling = 4096
	s := controlSnapshotFixture()
	s.Executions = []controlExecution{e}
	controlRoundTrip(t, s)
	for name, change := range map[string]func(*controlExecution){
		"active": func(e *controlExecution) {
			e.State = executionWriting
			e.Terminal = time.Time{}
			e.GrowthCeiling = maxControlExecutionBytes
		},
		"actual":            func(e *controlExecution) { a := int64(0); e.Calls[0].ActualMicros = &a },
		"future accounting": func(e *controlExecution) { e.Calls[0].Disposition = "unknown" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := e
			bad.Calls = append([]controlCall(nil), e.Calls...)
			change(&bad)
			if validateControlExecution(bad) == nil {
				t.Fatal("accepted invalid terminal absence")
			}
		})
	}
	for _, state := range []executionState{executionPublishing, executionReady} {
		t.Run(string(state), func(t *testing.T) {
			ready := controlReadyExecutionFixture()
			ready.Calls = []controlCall{c}
			if state == executionPublishing {
				ready.State = state
				ready.ArtifactID = ""
				ready.ArtifactSHA256 = ""
				ready.ArtifactExpires = ready.Terminal
			}
			actual := int64(10)
			ready.Calls[0].Disposition = "settled"
			ready.Calls[0].ActualMicros = &actual
			if err := validateControlExecution(ready); err != nil {
				t.Fatalf("settled publication baseline: %v", err)
			}
			ready.Calls[0] = c
			if validateControlExecution(ready) == nil {
				t.Fatal("not_reserved authorized publication")
			}
		})
	}
}

func TestControlCheckpointAggregateGrowthBudget(t *testing.T) {
	s := controlSnapshotFixture()
	s.Accounting = controlCheckpointFixture(s)
	for n := 1; n <= 250; n++ {
		s.Intents = append(s.Intents, controlIntentFixture(n))
	}
	for n := 1; n <= 60; n++ {
		e := controlExecutionFixture()
		e.ID = fmt.Sprintf("%032x", n)
		e.State = executionInterrupted
		e.Eligible = false
		e.Terminal = e.Updated
		s.Executions = append(s.Executions, e)
	}
	// Mixed receipt/execution ceilings plus BOTH independently growing audit
	// records and emergency allowance fit. Populating those reserves must fit too.
	before, err := encodeControlSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	s.Accounting.Entries = nil
	for n := 0; n < maxControlRecords; n++ {
		key := fmt.Sprintf("%064x", n)
		s.Accounting.Entries = append(s.Accounting.Entries, controlAccountingObservation{Key: key, MaximumMicros: math.MaxInt64, ActualMicros: math.MaxInt64, Settled: true, ReviewRequired: true, GlobalReviewRequired: true})
		s.Migration.UnmappedKeys = append(s.Migration.UnmappedKeys, key)
	}
	after, err := encodeControlSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) <= len(before) || len(after)+controlEmergencyBytes > maxControlBytes {
		t.Fatal("aggregate growth bound violated")
	}
	controlRoundTrip(t, s)
	for n := 251; n <= 282; n++ {
		s.Intents = append(s.Intents, controlIntentFixture(n))
	}
	if _, err := encodeControlSnapshot(s); err != errControlCapacity {
		t.Fatalf("mixed future growth oversubscribed: %v", err)
	}
}

func TestControlCheckpointGlobalReviewCanonicalCompatibility(t *testing.T) {
	s := controlSnapshotFixture()
	s.Accounting = controlCheckpointFixture(s)
	old, err := encodeControlSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(old, []byte("global_review_required")) {
		t.Fatal("absent global scope changed prior checkpoint encoding")
	}
	decoded, err := decodeControlSnapshot(old)
	if err != nil || decoded.Accounting.Entries[0].GlobalReviewRequired {
		t.Fatalf("prior checkpoint decode: %v", err)
	}
	s.Accounting.Entries[0].GlobalReviewRequired = true
	global, err := encodeControlSnapshot(s)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeControlSnapshot(global)
	if err != nil || !got.Accounting.Entries[0].GlobalReviewRequired {
		t.Fatalf("global round trip: %v", err)
	}
	// A false optional flag has one canonical representation: absent.
	var envelope struct {
		Snapshot json.RawMessage `json:"snapshot"`
		SHA256   string          `json:"sha256"`
	}
	if err := json.Unmarshal(old, &envelope); err != nil {
		t.Fatal(err)
	}
	envelope.Snapshot = bytes.Replace(envelope.Snapshot, []byte(`"review_required":true`), []byte(`"review_required":true,"global_review_required":false`), 1)
	envelope.SHA256 = sha256Digest(envelope.Snapshot)
	noncanonical, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeControlSnapshot(noncanonical); err == nil {
		t.Fatal("accepted explicitly encoded false flag")
	}
	s.Accounting.Entries[0].GlobalReviewRequired = false
	restored, err := encodeControlSnapshot(s)
	if err != nil || !bytes.Equal(old, restored) {
		t.Fatal("optional flag changed prior canonical bytes")
	}
}

func TestControlHistoricalCooldownExceptionRequiresSourceRevocation(t *testing.T) {
	for _, tc := range []struct {
		state, reason     string
		historicalAllowed bool
	}{
		{"unavailable", "source_unavailable", true},
		{"failed", "source_unavailable", false},
		{"failed", "generation_failed", false},
		{"cancelled", "cancelled", false},
		{"interrupted", "interrupted", false},
		{"expired", "receipt_expired", false},
		{"unavailable", "artifact_unavailable", false},
		{"unavailable", "identity_withheld", false},
		{"unavailable", "", false},
	} {
		t.Run(tc.state+"/"+tc.reason, func(t *testing.T) {
			s := controlSnapshotFixture()
			i := controlIntentFixture(1)
			i.State, i.Reason = tc.state, tc.reason
			i.Terminal = i.Created.Add(2 * time.Minute)
			i.Updated = i.Terminal
			i.CooldownUntil = i.Terminal
			s.Intents = []controlIntent{i}
			if _, err := encodeControlSnapshot(s); err != nil {
				t.Fatalf("ordinary deadline fixture invalid: %v", err)
			}
			s.Intents[0].CooldownUntil = i.Created.Add(time.Minute)
			raw, err := encodeControlSnapshot(s)
			if !tc.historicalAllowed {
				if err == nil {
					t.Fatal("unrelated terminal outcome accepted cooldown before terminal")
				}
				return
			}
			if err != nil {
				t.Fatalf("source revocation rejected historical cooldown: %v", err)
			}
			restored, err := decodeControlSnapshot(raw)
			if err != nil || !restored.Intents[0].CooldownUntil.Equal(s.Intents[0].CooldownUntil) || !restored.Intents[0].Terminal.Equal(i.Terminal) {
				t.Fatalf("codec altered revoked cooldown chronology: %v", err)
			}
			again, err := encodeControlSnapshot(restored)
			if err != nil || !bytes.Equal(raw, again) {
				t.Fatal("accepted historical bytes are not canonical")
			}
		})
	}
}

func TestControlSourceRevocationCooldownStillRequiresValidHistory(t *testing.T) {
	i := controlIntentFixture(1)
	i.State, i.Reason = "unavailable", "source_unavailable"
	i.Terminal, i.Updated = i.Created.Add(2*time.Minute), i.Created.Add(2*time.Minute)
	for name, deadline := range map[string]time.Time{
		"before creation": i.Created.Add(-time.Nanosecond),
		"out of range":    time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC),
		"non UTC":         time.Date(2026, 11, 10, 0, 1, 0, 0, time.FixedZone("offset", 3600)),
	} {
		t.Run(name, func(t *testing.T) {
			s := controlSnapshotFixture()
			bad := i
			bad.CooldownUntil = deadline
			s.Intents = []controlIntent{bad}
			if _, err := encodeControlSnapshot(s); err == nil {
				t.Fatal("revocation accepted impossible cooldown history")
			}
		})
	}
}
