package walkthrough

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestControlAdmissionAuditSurvivesCanonicalRoundTrip(t *testing.T) {
	e := controlExecutionFixture()
	i := controlAttachedIntentFixture(e, 1)
	raw, err := json.Marshal(i)
	if err != nil {
		t.Fatal(err)
	}
	audit := `,"admission_audit":{"version":1,"verified_requested_alias":true,"metadata_observed_at":"2026-11-10T00:00:00Z"}}`
	raw = append(raw[:len(raw)-1], audit...)
	if err := json.Unmarshal(raw, &i); err != nil {
		t.Fatal(err)
	}
	s := controlSnapshotFixture()
	s.Intents, s.Executions = []controlIntent{i}, []controlExecution{e}
	got := controlRoundTrip(t, s)
	encoded, err := encodeControlSnapshot(got)
	if err != nil || !bytes.Contains(encoded, []byte(`"admission_audit":{"version":1,"verified_requested_alias":true,"metadata_observed_at":"2026-11-10T00:00:00Z"}`)) {
		t.Fatalf("explicit verified audit was discarded: %v", err)
	}
}

func admissionAuditFixture(i controlIntent) *controlAdmissionAudit {
	return &controlAdmissionAudit{Version: 1, VerifiedRequestedAlias: true, MetadataObservedAt: i.Created}
}

func legacyAdmissionReceiptFixture() controlIntent {
	i := controlIntentFixture(1)
	identity := contentIdentityFixture().Identity
	i.LegacyVersion, i.Principal, i.KeyDigest = 1, "", ""
	i.RequestHash, i.RequestHashVersion, i.RetryUntil = "", 0, time.Time{}
	i.Identity, i.State, i.Reason = &identity, "interrupted", "interrupted"
	return i
}

func TestControlAdmissionAuditNilPreservesLegacyCanonicalBytes(t *testing.T) {
	e := controlExecutionFixture()
	admitted := controlSnapshotFixture()
	admitted.Intents, admitted.Executions = []controlIntent{controlAttachedIntentFixture(e, 1)}, []controlExecution{e}
	legacy := controlSnapshotFixture()
	legacy.Intents = []controlIntent{legacyAdmissionReceiptFixture()}
	for name, test := range map[string]struct {
		snapshot controlSnapshot
		digest   string
	}{
		"admitted-v3":   {admitted, "5b27b95468e44a6cc650ec1fb8eb9c512e127d04bf8fe5163f5cbe09eaee9074"},
		"legacy-origin": {legacy, "3451a9209fa178a33983a8953b7208b0705948bcb77f0519afeeaadfe6e041e2"},
	} {
		t.Run(name, func(t *testing.T) {
			encoded, err := encodeControlSnapshot(test.snapshot)
			if err != nil || sha256Digest(encoded) != test.digest {
				t.Fatalf("changed pre-audit canonical bytes: %v", err)
			}
			got := cloneControlSnapshot(controlRoundTrip(t, test.snapshot))
			if got.Intents[0].AdmissionAudit != nil {
				t.Fatal("inferred proof from existing links or slugs")
			}
			again, _ := encodeControlSnapshot(got)
			if !bytes.Equal(encoded, again) {
				t.Fatal("decode/clone changed legacy canonical bytes")
			}
		})
	}
	if admitted.Intents[0].RequestHash != "192919c7e3b9a5a4f95b65caef831cd7aa075e836a08331ed894c65f6e342292" {
		t.Fatal("admission audit changed original request fingerprint")
	}
	revoked, err := revokeControlRepositories(admitted, []int64{e.Identity.RepoID}, e.Updated.Add(time.Hour))
	if err != nil || controlRoundTrip(t, revoked).Intents[0].AdmissionAudit != nil {
		t.Fatal("terminal transition manufactured alias proof")
	}
}

func TestControlAdmissionAuditRejectsInvalidProof(t *testing.T) {
	for name, mutate := range map[string]func(*controlIntent){
		"zero-version":     func(i *controlIntent) { i.AdmissionAudit.Version = 0 },
		"unknown-version":  func(i *controlIntent) { i.AdmissionAudit.Version = 2 },
		"false-proof":      func(i *controlIntent) { i.AdmissionAudit.VerifiedRequestedAlias = false },
		"zero-observation": func(i *controlIntent) { i.AdmissionAudit.MetadataObservedAt = time.Time{} },
		"before-created":   func(i *controlIntent) { i.AdmissionAudit.MetadataObservedAt = i.Created.Add(-time.Nanosecond) },
		"after-admission":  func(i *controlIntent) { i.AdmissionAudit.MetadataObservedAt = i.Admitted.Add(time.Nanosecond) },
		"not-utc": func(i *controlIntent) {
			i.AdmissionAudit.MetadataObservedAt = i.Created.In(time.FixedZone("offset", 3600))
		},
		"unencodable-time": func(i *controlIntent) {
			i.AdmissionAudit.MetadataObservedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
		},
		"no-admission":  func(i *controlIntent) { i.Admitted = time.Time{} },
		"no-execution":  func(i *controlIntent) { i.ExecutionID = "" },
		"no-identity":   func(i *controlIntent) { i.Identity = nil },
		"no-descriptor": func(i *controlIntent) { i.Descriptor = nil },
		"probe-state":   func(i *controlIntent) { i.State, i.Interest = "probe", "cancelled" },
		"legacy-origin": func(i *controlIntent) {
			*i = legacyAdmissionReceiptFixture()
			i.AdmissionAudit = admissionAuditFixture(*i)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := controlExecutionFixture()
			i := controlAttachedIntentFixture(e, 1)
			i.AdmissionAudit = admissionAuditFixture(i)
			mutate(&i)
			s := controlSnapshotFixture()
			s.Intents, s.Executions = []controlIntent{i}, []controlExecution{e}
			if _, err := encodeControlSnapshot(s); err == nil {
				t.Fatal("accepted invalid explicit admission proof")
			}
			payload, marshalErr := json.Marshal(s)
			if marshalErr == nil {
				// A correct checksum cannot legitimize a malformed explicit proof.
				wire, _ := json.Marshal(controlEnvelope{s, sha256Digest(payload)})
				if _, err := decodeControlSnapshot(wire); err == nil {
					t.Fatal("decoded invalid explicit admission proof")
				}
			}
		})
	}
}

func TestControlAdmissionAuditCloneAndTerminalHistory(t *testing.T) {
	e := controlExecutionFixture()
	i := controlAttachedIntentFixture(e, 1)
	i.Admitted = e.Updated
	i.AdmissionAudit = admissionAuditFixture(i)
	i.AdmissionAudit.MetadataObservedAt = i.Created.Add(500 * time.Millisecond)
	s := controlSnapshotFixture()
	s.Intents, s.Executions = []controlIntent{i}, []controlExecution{e}
	original := controlRoundTrip(t, s)
	copied := cloneControlSnapshot(original)
	copied.Intents[0].AdmissionAudit.MetadataObservedAt = i.Admitted
	copied.Intents[0].AdmissionAudit.VerifiedRequestedAlias = false
	if *original.Intents[0].AdmissionAudit != *i.AdmissionAudit {
		t.Fatal("clone retained mutable audit pointer")
	}
	revoked, err := revokeControlRepositories(original, []int64{e.Identity.RepoID}, e.Updated.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	terminal := controlRoundTrip(t, revoked)
	if terminal.Intents[0].State != "unavailable" || *terminal.Intents[0].AdmissionAudit != *i.AdmissionAudit {
		t.Fatal("terminalization changed admission proof or refreshed metadata time")
	}
	terminal.Intents[0].AdmissionAudit.MetadataObservedAt = terminal.Intents[0].Terminal
	if _, err := encodeControlSnapshot(terminal); err == nil {
		t.Fatal("terminal time refreshed original admission observation")
	}
}

func TestControlAdmissionAuditPrepaidGrowthCoversMaximalFields(t *testing.T) {
	for name, principal := range map[string]string{
		"sixfold-escaped": strings.Repeat("<", 512),
		"utf8-escaped":    strings.Repeat("\u2028", 170) + "<<",
	} {
		t.Run(name, func(t *testing.T) {
			e := controlReadyExecutionFixture()
			e.Identity.RepoID = math.MaxInt64
			e.Identity.Owner, e.Identity.Name = strings.Repeat("a", 39), strings.Repeat("b", 100)
			e.Descriptor.Identity, e.Descriptor.ArtifactSchema = e.Identity, math.MaxInt
			e.ContentKey, _ = contentIdentityKey(e.Descriptor)
			now := time.Date(9999, 12, 30, 23, 59, 58, 999999999, time.UTC)
			e.Created, e.Updated, e.Started = now, now.Add(time.Second), now
			e.QueueDeadline, e.Deadline, e.ArtifactExpires = now.Add(30*time.Second), now.Add(2*time.Minute), now.Add(time.Hour)
			e.Publication.Deadline = e.Deadline
			i := controlAttachedIntentFixture(e, 1)
			i.Principal = principal
			i.RequestedOwner, i.RequestedName = strings.Repeat("c", 39), strings.Repeat("d", 100)
			i.RequestHash, _ = intentRequestFingerprint(i.RequestedOwner, i.RequestedName)
			i.Created, i.RetryUntil, i.CooldownUntil = now, now.Add(time.Hour), now.Add(time.Hour)
			i.Reason = "storage_capacity_exhausted"
			i.AdmissionAudit = admissionAuditFixture(i)
			s := controlSnapshotFixture()
			s.Intents, s.Executions = []controlIntent{i}, []controlExecution{e}
			got := controlRoundTrip(t, s)
			raw, _ := json.Marshal(got.Intents[0])
			// Over-approximate every independently bounded future field,
			// including a terminal timestamp alongside the ready artifact ID.
			// This impossible combination is larger than any valid receipt.
			upper := got.Intents[0]
			upper.State, upper.Interest, upper.Terminal = "unavailable", "cancelled", upper.Updated
			// Acquisition also accepts 64-hex commits. Control currently accepts
			// only 40; conservatively reserve the extra bytes in both copies
			// without changing that separate identity contract in this slice.
			identity, descriptor := *upper.Identity, *upper.Descriptor
			identity.Commit = strings.Repeat("f", 64)
			descriptor.Identity = identity
			upper.Identity, upper.Descriptor = &identity, &descriptor
			bound, _ := json.Marshal(upper)
			if maxControlIntentBytes != 8<<10 || len(bound) > maxControlIntentBytes {
				t.Fatalf("unpaid audit growth: maximal upper bound=%d ceiling=%d", len(bound), maxControlIntentBytes)
			}
			t.Logf("maximal valid ready=%d independent-field upper bound=%d prepaid=%d", len(raw), len(bound), maxControlIntentBytes)
			revoked, err := revokeControlRepositories(got, []int64{e.Identity.RepoID}, e.Updated.Add(time.Second))
			if err != nil || controlRoundTrip(t, revoked).Intents[0].AdmissionAudit == nil {
				t.Fatal("maximum audited receipt cannot terminalize within prepaid growth")
			}
		})
	}
}
