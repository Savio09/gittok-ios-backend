package walkthrough

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Savio09/gittok-ios-backend/internal/analysis"
	"github.com/Savio09/gittok-ios-backend/internal/preview"
)

const (
	maxControlBytes           = 8 << 20
	maxControlIntentBytes     = 8 << 10
	maxControlExecutionBytes  = 64 << 10
	maxControlAuditBytes      = 1 << 20
	maxControlAccountingBytes = 1 << 20
	controlEmergencyBytes     = 64 << 10
	maxControlRecords         = 4096
)

var (
	errControlSnapshot = errors.New("walkthrough: invalid control snapshot")
	errControlCapacity = errors.New("walkthrough: control storage capacity exhausted")
)

// These records hold observations and durable identity, never live dispatch
// capabilities. No runtime constructor or workflow mutation exists in this slice.
type controlSnapshot struct {
	LegacyAcknowledgment *legacyAdmissionAcknowledgment `json:"legacy_acknowledgment,omitempty"`
	Version              int                            `json:"version"`
	StoreID              string                         `json:"store_id"`
	Revision             uint64                         `json:"revision"`
	LedgerID             string                         `json:"ledger_id"`
	ArtifactStoreID      string                         `json:"artifact_store_id"`
	Intents              []controlIntent                `json:"intents"`
	Executions           []controlExecution             `json:"executions"`
	Migration            legacyAccountingAudit          `json:"migration"`
	Accounting           *controlAccountingCheckpoint   `json:"accounting,omitempty"`
}

// The current accounting observation is replaceable; Migration remains the
// immutable historical audit. Neither record grants dispatch authority.
type controlAccountingCheckpoint struct {
	Version            int                            `json:"version"`
	LedgerID           string                         `json:"ledger_id"`
	WindowID           string                         `json:"window_id"`
	InventorySHA256    string                         `json:"inventory_sha256"`
	OwnerStartRevision uint64                         `json:"owner_start_revision"`
	Entries            []controlAccountingObservation `json:"entries"`
}
type controlAccountingObservation struct {
	Key                  string `json:"key"`
	MaximumMicros        int64  `json:"maximum_micros"`
	ActualMicros         int64  `json:"actual_micros"`
	Settled              bool   `json:"settled"`
	ReviewRequired       bool   `json:"review_required"`
	GlobalReviewRequired bool   `json:"global_review_required,omitempty"`
}

// Admission audit is immutable provenance, never a live admission capability.
// Missing legacy audit cannot be inferred from requested/canonical identities.
type controlAdmissionAudit struct {
	Version                int       `json:"version"`
	VerifiedRequestedAlias bool      `json:"verified_requested_alias"`
	MetadataObservedAt     time.Time `json:"metadata_observed_at"`
}

type controlIntent struct {
	ID                   string                     `json:"id"`
	Principal            string                     `json:"principal"`
	KeyDigest            string                     `json:"key_digest,omitempty"`
	RequestHashVersion   int                        `json:"request_hash_version,omitempty"`
	PredecessorReceiptID string                     `json:"predecessor_receipt_id,omitempty"`
	ExpectedGitHubID     int64                      `json:"expected_github_id,omitempty"`
	RequestHash          string                     `json:"request_hash,omitempty"`
	RequestedOwner       string                     `json:"requested_owner"`
	RequestedName        string                     `json:"requested_name"`
	Created              time.Time                  `json:"created"`
	Updated              time.Time                  `json:"updated"`
	RetryUntil           time.Time                  `json:"retry_until"`
	Admitted             time.Time                  `json:"admitted"`
	Terminal             time.Time                  `json:"terminal"`
	CooldownUntil        time.Time                  `json:"cooldown_until"`
	State                string                     `json:"state"`
	Interest             string                     `json:"interest"`
	Reason               string                     `json:"reason"`
	Identity             *Identity                  `json:"identity,omitempty"`
	Descriptor           *contentIdentityDescriptor `json:"descriptor,omitempty"`
	ContentKey           string                     `json:"content_key,omitempty"`
	ExecutionID          string                     `json:"execution_id,omitempty"`
	ArtifactID           string                     `json:"artifact_id,omitempty"`
	LegacyVersion        int                        `json:"legacy_version,omitempty"`
	AdmissionAudit       *controlAdmissionAudit     `json:"admission_audit,omitempty"`
	GrowthCeiling        int                        `json:"growth_ceiling"`
}
type controlExecution struct {
	ID                  string                    `json:"id"`
	Identity            Identity                  `json:"identity"`
	Descriptor          contentIdentityDescriptor `json:"descriptor"`
	ContentKey          string                    `json:"content_key"`
	State               executionState            `json:"state"`
	Eligible            bool                      `json:"eligible"`
	Reusable            bool                      `json:"reusable"`
	Generation          uint64                    `json:"generation"`
	Created             time.Time                 `json:"created"`
	Updated             time.Time                 `json:"updated"`
	QueueDeadline       time.Time                 `json:"queue_deadline"`
	Started             time.Time                 `json:"started"`
	Deadline            time.Time                 `json:"deadline"`
	Terminal            time.Time                 `json:"terminal"`
	Reason              string                    `json:"reason"`
	AcquisitionLimits   analysis.Limits           `json:"acquisition_limits"`
	APIAttempts         int                       `json:"api_attempts"`
	ConsumedBytes       int                       `json:"consumed_bytes"`
	Attempts            []controlPathAttempt      `json:"attempts"`
	MaxCalls            int                       `json:"max_calls"`
	MaxGenerationMicros int64                     `json:"max_generation_micros"`
	Calls               []controlCall             `json:"calls"`
	Publication         *publicationPermit        `json:"publication,omitempty"`
	ArtifactID          string                    `json:"artifact_id,omitempty"`
	ArtifactSHA256      string                    `json:"artifact_sha256,omitempty"`
	ArtifactExpires     time.Time                 `json:"artifact_expires"`
	GrowthCeiling       int                       `json:"growth_ceiling"`
}
type controlPathAttempt struct {
	PathSHA256 string `json:"path_sha256"`
	Outcome    string `json:"outcome"`
}
type controlCall struct {
	Ordinal         int    `json:"ordinal"`
	ID              string `json:"id"`
	Role            string `json:"role"`
	Model           string `json:"model"`
	PolicySHA256    string `json:"policy_sha256"`
	MaxInputBytes   int    `json:"max_input_bytes"`
	MaxOutputTokens int    `json:"max_output_tokens"`
	MaximumMicros   int64  `json:"maximum_micros"`
	PreparedSHA256  string `json:"prepared_sha256,omitempty"`
	Disposition     string `json:"disposition"`
	ActualMicros    *int64 `json:"actual_micros,omitempty"`
}
type controlEnvelope struct {
	Snapshot controlSnapshot `json:"snapshot"`
	SHA256   string          `json:"sha256"`
}

func validateControlCall(c controlCall) error {
	if c.Ordinal < 1 || c.Ordinal > 16 || c.ID != "responses-v1-"+strconv.Itoa(c.Ordinal) || !idPattern.MatchString(c.Model) || !validSHA256Digest(c.PolicySHA256) || c.MaxInputBytes < 1 || c.MaxInputBytes > 4<<20 || c.MaxOutputTokens < 1 || c.MaxOutputTokens > 64000 || c.MaximumMicros <= 0 {
		return errControlSnapshot
	}
	if c.Role != "writer" && c.Role != "reviewer" && c.Role != "rewrite" {
		return errControlSnapshot
	}
	if c.PreparedSHA256 != "" && !validSHA256Digest(c.PreparedSHA256) {
		return errControlSnapshot
	}
	switch c.Disposition {
	case "planned", "reserved", "unknown", "not_reserved":
		if c.ActualMicros != nil {
			return errControlSnapshot
		}
	case "dispatching":
		if c.PreparedSHA256 == "" || c.ActualMicros != nil {
			return errControlSnapshot
		}
	case "settled":
		if c.ActualMicros == nil || *c.ActualMicros < 0 || *c.ActualMicros > c.MaximumMicros {
			return errControlSnapshot
		}
	default:
		return errControlSnapshot
	}
	return nil
}
func controlReason(reason string) bool {
	switch reason {
	case "", "target_identity_changed", "interrupted", "legacy_artifact_missing", "source_unavailable", "identity_withheld", "generation_failed", "provider_outcome_unknown", "queue_expired", "artifact_expired", "receipt_expired", "artifact_unavailable", "cancelled", "budget_exhausted", "storage_capacity_exhausted":
		return true
	}
	return false
}
func validControlIdentity(identity Identity) bool {
	_, err := sourceIdentityFor(identity)
	return err == nil && len(identity.Owner) <= 39 && len(identity.Name) <= 100 && preview.ValidIdentity(identity.Owner, identity.Name)
}
func validControlTime(value time.Time) bool {
	// MarshalJSON rejects years outside RFC3339. Canonical storage uses UTC only.
	_, offset := value.Zone()
	return offset == 0 && value.Year() >= 1 && value.Year() <= 9999
}
func validateControlIntent(i controlIntent) error {
	if !validArtifactID(i.ID) || !utf8.ValidString(i.Principal) || len(i.Principal) > 512 || strings.IndexFunc(i.Principal, unicode.IsControl) >= 0 || !preview.ValidIdentity(i.RequestedOwner, i.RequestedName) || len(i.RequestedOwner) > 39 || len(i.RequestedName) > 100 || !controlReason(i.Reason) || i.Created.IsZero() || i.Updated.Before(i.Created) || (i.Interest != "attached" && i.Interest != "cancelled") {
		return errControlSnapshot
	}
	for _, at := range []time.Time{i.Created, i.Updated, i.RetryUntil, i.Admitted, i.Terminal, i.CooldownUntil} {
		if !validControlTime(at) {
			return errControlSnapshot
		}
	}
	// Historical timestamps remain meaningful after the current phase changes.
	for _, at := range []time.Time{i.Admitted, i.Terminal} {
		if !at.IsZero() && (at.Before(i.Created) || at.After(i.Updated)) {
			return errControlSnapshot
		}
	}
	if !i.Terminal.IsZero() && !i.Admitted.IsZero() && i.Terminal.Before(i.Admitted) {
		return errControlSnapshot
	}
	// Source revocation can terminalize a previously serving receipt after its
	// historical cooldown ended. Preserve that deadline; it grants no renewed
	// admission. Other outcomes still require cooldown to cover terminal time.
	revokedSource := i.State == "unavailable" && i.Reason == "source_unavailable"
	if !i.CooldownUntil.IsZero() && (i.CooldownUntil.Before(i.Created) || !revokedSource && !i.Terminal.IsZero() && i.CooldownUntil.Before(i.Terminal)) {
		return errControlSnapshot
	}
	if i.State != "probe" {
		if _, err := restoredExecutionState(executionState(i.State)); err != nil {
			return errControlSnapshot
		}
	}
	if i.Identity != nil && (!validControlIdentity(*i.Identity) || i.RequestHashVersion == 2 && i.Identity.RepoID != i.ExpectedGitHubID) {
		return errControlSnapshot
	}
	if i.LegacyVersion != 0 {
		// Legacy identity and completion remain intact. No invented caller key,
		// policy descriptor, admission or execution links are allowed.
		if (i.LegacyVersion != 1 && i.LegacyVersion != 2) || i.Identity == nil || i.KeyDigest != "" || i.RequestHash != "" || i.RequestHashVersion != 0 || i.PredecessorReceiptID != "" || i.ExpectedGitHubID != 0 || i.Descriptor != nil || i.ContentKey != "" || i.ExecutionID != "" || i.ArtifactID != "" || !i.Admitted.IsZero() || !i.RetryUntil.IsZero() || i.State == "probe" || activeExecutionState(executionState(i.State)) || i.State == "ready" {
			return errControlSnapshot
		}
	} else {
		hash, err := i.request().fingerprint(i.RequestedOwner, i.RequestedName)
		if i.Principal == "" || !validSHA256Digest(i.KeyDigest) || err != nil || hash != i.RequestHash || i.RetryUntil.Before(i.Created) || i.RetryUntil.Sub(i.Created) > 7*24*time.Hour {
			return errControlSnapshot
		}
		if i.ExecutionID == "" {
			if i.Identity != nil || i.Descriptor != nil || i.ContentKey != "" || i.ArtifactID != "" || !i.Admitted.IsZero() || (i.State != "probe" && activeExecutionState(executionState(i.State))) || i.State == "ready" {
				return errControlSnapshot
			}
		} else {
			if !validArtifactID(i.ExecutionID) || i.Identity == nil || i.Descriptor == nil || i.Admitted.Before(i.Created) || i.Admitted.After(i.Updated) {
				return errControlSnapshot
			}
			key, err := contentIdentityKey(*i.Descriptor)
			if err != nil || key != i.ContentKey || i.Descriptor.Identity != *i.Identity {
				return errControlSnapshot
			}
		}
		active := i.State == "probe" || activeExecutionState(executionState(i.State))
		// Ready can still expire or become unavailable: like its execution it
		// has no terminal timestamp until that irreversible terminal outcome.
		// Updated is not the publication time and may change after publication.
		if (active || i.State == "ready") && !i.Terminal.IsZero() || !active && i.State != "ready" && i.Terminal.IsZero() {
			return errControlSnapshot
		}
	}
	if a := i.AdmissionAudit; a != nil {
		if a.Version != 1 || !a.VerifiedRequestedAlias || i.State == "probe" || i.LegacyVersion != 0 || i.ExecutionID == "" || i.Identity == nil || i.Descriptor == nil || i.Admitted.IsZero() || a.MetadataObservedAt.IsZero() || !validControlTime(a.MetadataObservedAt) || a.MetadataObservedAt.Before(i.Created) || a.MetadataObservedAt.After(i.Admitted) {
			return errControlSnapshot
		}
	}
	if i.ArtifactID != "" && (!validArtifactID(i.ArtifactID) || i.State != "ready") {
		return errControlSnapshot
	}
	if i.State == "ready" && i.ArtifactID == "" {
		return errControlSnapshot
	}
	size, err := json.Marshal(i)
	if err != nil || len(size) > maxControlIntentBytes || i.GrowthCeiling < len(size) || i.GrowthCeiling > maxControlIntentBytes {
		return errControlSnapshot
	}
	if (i.State == "probe" || activeExecutionState(executionState(i.State))) && i.GrowthCeiling != maxControlIntentBytes {
		return errControlSnapshot
	}
	return nil
}

func validateControlExecution(e controlExecution) error {
	key, err := contentIdentityKey(e.Descriptor)
	if err != nil || key != e.ContentKey || e.Identity != e.Descriptor.Identity || !validControlIdentity(e.Identity) || !validArtifactID(e.ID) || e.Generation == 0 || e.Created.IsZero() || e.Updated.Before(e.Created) || e.QueueDeadline.Before(e.Created) || !controlReason(e.Reason) {
		return errControlSnapshot
	}
	if _, err := restoredExecutionState(e.State); err != nil {
		return errControlSnapshot
	}
	for _, at := range []time.Time{e.Created, e.Updated, e.QueueDeadline, e.Started, e.Deadline, e.Terminal, e.ArtifactExpires} {
		if !validControlTime(at) {
			return errControlSnapshot
		}
	}
	active := activeExecutionState(e.State)
	if (active || e.State == executionReady) && !e.Terminal.IsZero() || !active && e.State != executionReady && (e.Terminal.Before(e.Created) || e.Terminal.After(e.Updated)) || !active && e.State != executionReady && (e.Eligible || e.Reusable) || e.Reusable && e.State != executionReady {
		return errControlSnapshot
	}
	if e.Started.IsZero() {
		// A terminal queue outcome can predate worker ownership, but no call
		// plan or worker deadline can exist without a historical worker start.
		if !e.Deadline.IsZero() || len(e.Calls) != 0 || active && e.State != executionQueued || e.State == executionReady {
			return errControlSnapshot
		}
	} else {
		if e.State == executionQueued || e.Started.Before(e.Created) || e.Started.After(e.Updated) || !e.Started.Before(e.QueueDeadline) || !e.Deadline.After(e.Started) || !e.Terminal.IsZero() && e.Terminal.Before(e.Started) {
			return errControlSnapshot
		}
	}
	if e.AcquisitionLimits.Validate() != nil || e.APIAttempts < 0 || e.APIAttempts > e.AcquisitionLimits.MaxAPICalls || e.ConsumedBytes < 0 || e.ConsumedBytes > e.AcquisitionLimits.MaxTotalBytes || len(e.Attempts) > 128 || e.MaxCalls < 2 || e.MaxCalls > 16 || len(e.Calls) > e.MaxCalls || e.MaxGenerationMicros <= 0 {
		return errControlSnapshot
	}
	paths := map[string]bool{}
	for _, a := range e.Attempts {
		if !validSHA256Digest(a.PathSHA256) || paths[a.PathSHA256] {
			return errControlSnapshot
		}
		paths[a.PathSHA256] = true
		switch a.Outcome {
		case "attempted", "retained", "truncated", "unavailable", "rejected":
		default:
			return errControlSnapshot
		}
	}
	ordinals := map[int]bool{}
	remaining := e.MaxGenerationMicros
	allSettled, accountingFinal := true, true
	for _, c := range e.Calls {
		if validateControlCall(c) != nil || ordinals[c.Ordinal] || c.Ordinal > e.MaxCalls || c.MaximumMicros > e.MaxGenerationMicros {
			return errControlSnapshot
		}
		ordinals[c.Ordinal] = true
		charge := c.MaximumMicros
		if c.Disposition == "settled" {
			charge = *c.ActualMicros
		}
		if c.Disposition == "not_reserved" {
			charge = 0
		}
		if charge > remaining {
			return errControlSnapshot
		}
		remaining -= charge
		// Proven absence can close an abandoned execution's accounting, but
		// cannot justify publishing work that never incurred a verified call.
		if c.Disposition == "not_reserved" && (active || e.State == executionReady) {
			return errControlSnapshot
		}
		allSettled = allSettled && c.Disposition == "settled"
		accountingFinal = accountingFinal && (c.Disposition == "settled" || c.Disposition == "not_reserved")
	}
	if e.Publication != nil {
		p := e.Publication
		if (e.State != executionPublishing && e.State != executionReady) || !allSettled || !e.Eligible || p.ExecutionID != e.ID || p.Generation != e.Generation || !validArtifactID(p.ArtifactID) || !validSHA256Digest(p.PayloadSHA256) || p.VisibilityGeneration == 0 || !validControlTime(p.Deadline) || !p.Deadline.After(e.Started) {
			return errControlSnapshot
		}
	}
	if e.State == executionPublishing && e.Publication == nil {
		return errControlSnapshot
	}
	if e.State == executionReady {
		if e.Publication == nil || e.ArtifactID != e.Publication.ArtifactID || e.ArtifactSHA256 != e.Publication.PayloadSHA256 || !e.ArtifactExpires.After(e.Updated) {
			return errControlSnapshot
		}
	} else if e.ArtifactID != "" || e.ArtifactSHA256 != "" || !e.ArtifactExpires.IsZero() {
		return errControlSnapshot
	}
	raw, err := json.Marshal(e)
	if err != nil || len(raw) > maxControlExecutionBytes || e.GrowthCeiling < len(raw) || e.GrowthCeiling > maxControlExecutionBytes {
		return errControlSnapshot
	}
	// Terminal lifecycle alone does not make accounting immutable. Keep full
	// growth until each call is settled or proven never reserved, so future
	// verified settlement still fits before terminal compaction is committed.
	if (active || !accountingFinal) && e.GrowthCeiling != maxControlExecutionBytes {
		return errControlSnapshot
	}
	return nil
}

// Ledger window identities permit leading punctuation, unlike Engine models.
func validControlWindow(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == ':' || c == '.') {
			return false
		}
	}
	return true
}
func validateControlAudit(a legacyAccountingAudit, ledgerID string) error {
	if a.LedgerID != ledgerID || !validArtifactID(a.LedgerID) || !validControlWindow(a.WindowID) || !validSHA256Digest(a.InventorySHA256) || len(a.Sources) > 128 {
		return errControlSnapshot
	}
	keys := map[string]bool{}
	sources := map[stableSourceIdentity]bool{}
	add := func(key string) bool {
		if !validSHA256Digest(key) || keys[key] || len(keys) >= 4096 {
			return false
		}
		keys[key] = true
		return true
	}
	for _, key := range a.UnmappedKeys {
		if !add(key) {
			return errControlSnapshot
		}
	}
	for _, s := range a.Sources {
		if _, err := sourceIdentityFor(Identity{RepoID: s.Identity.RepoID, Commit: s.Identity.Commit}); err != nil || sources[s.Identity] || len(s.Keys) == 0 {
			return errControlSnapshot
		}
		sources[s.Identity] = true
		for _, key := range s.Keys {
			if !add(key) {
				return errControlSnapshot
			}
		}
	}
	data, err := json.Marshal(a)
	if err != nil || len(data) > maxControlAuditBytes {
		return errControlSnapshot
	}
	return nil
}
func validateControlAccounting(a *controlAccountingCheckpoint, s controlSnapshot) error {
	if a == nil {
		return nil
	}
	if a.Version != 1 || a.LedgerID != s.LedgerID || a.LedgerID != s.Migration.LedgerID || a.WindowID != s.Migration.WindowID || !validSHA256Digest(a.InventorySHA256) || a.OwnerStartRevision == 0 || a.OwnerStartRevision > s.Revision || len(a.Entries) > maxControlRecords {
		return errControlSnapshot
	}
	keys := make(map[string]bool, len(a.Entries))
	for _, row := range a.Entries {
		if !validSHA256Digest(row.Key) || keys[row.Key] || row.MaximumMicros <= 0 || row.ActualMicros < 0 || row.ActualMicros > row.MaximumMicros || !row.Settled && row.ActualMicros != 0 || row.GlobalReviewRequired && !row.ReviewRequired {
			return errControlSnapshot
		}
		keys[row.Key] = true
	}
	raw, err := json.Marshal(a)
	if err != nil || len(raw) > maxControlAccountingBytes {
		return errControlSnapshot
	}
	return nil
}
func validateControlSnapshot(s controlSnapshot) error {
	if s.Version != 3 || !validArtifactID(s.StoreID) || s.Revision == 0 || !validArtifactID(s.LedgerID) || !validArtifactID(s.ArtifactStoreID) || len(s.Intents) > maxControlRecords || len(s.Executions) > maxControlRecords || validateControlAudit(s.Migration, s.LedgerID) != nil || validateControlAccounting(s.Accounting, s) != nil || validateLegacyAcknowledgment(s) != nil {
		return errControlSnapshot
	}
	executions := map[string]controlExecution{}
	activeKeys := map[string]bool{}
	artifactClaims := map[string]bool{}
	live := 0
	for _, e := range s.Executions {
		if validateControlExecution(e) != nil {
			return errControlSnapshot
		}
		if _, ok := executions[e.ID]; ok {
			return errControlSnapshot
		}
		executions[e.ID] = e
		if e.Publication != nil {
			if artifactClaims[e.Publication.ArtifactID] {
				return errControlSnapshot
			}
			artifactClaims[e.Publication.ArtifactID] = true
		}
		if activeExecutionState(e.State) {
			live++
			if live > 64 || activeKeys[e.ContentKey] {
				return errControlSnapshot
			}
			activeKeys[e.ContentKey] = true
		}
	}
	ids := map[string]bool{}
	keys := map[[2]string]bool{}
	for _, i := range s.Intents {
		if validateControlIntent(i) != nil || ids[i.ID] {
			return errControlSnapshot
		}
		ids[i.ID] = true
		if i.LegacyVersion == 0 {
			key := [2]string{i.Principal, i.KeyDigest}
			if keys[key] {
				return errControlSnapshot
			}
			keys[key] = true
		}
		if i.ExecutionID != "" {
			e, ok := executions[i.ExecutionID]
			if !ok || *i.Identity != e.Identity || *i.Descriptor != e.Descriptor || i.ContentKey != e.ContentKey || i.Admitted.Before(e.Created) || !e.Terminal.IsZero() && i.Admitted.After(e.Terminal) {
				return errControlSnapshot
			}
			// Cancellation may omit the shared artifact and stop following its
			// state. Any retained artifact still belongs to this exact execution.
			if i.ArtifactID != "" && i.ArtifactID != e.ArtifactID {
				return errControlSnapshot
			}
			if i.Interest == "attached" && (i.State != string(e.State) || i.ArtifactID != e.ArtifactID || !e.Terminal.IsZero() && i.Terminal.Before(e.Terminal)) {
				return errControlSnapshot
			}
		}
	}
	return validateSuccessorLinks(s.Intents)
}

// cloneControlSnapshot copies all nested references; callers receive no alias
// into authoritative records. It is used only with bounded typed state.
func cloneControlSnapshot(s controlSnapshot) controlSnapshot {
	s.Intents = append([]controlIntent(nil), s.Intents...)
	for n := range s.Intents {
		i := &s.Intents[n]
		if i.AdmissionAudit != nil {
			v := *i.AdmissionAudit
			i.AdmissionAudit = &v
		}
		if i.Identity != nil {
			v := *i.Identity
			i.Identity = &v
		}
		if i.Descriptor != nil {
			v := *i.Descriptor
			i.Descriptor = &v
		}
	}
	s.Executions = append([]controlExecution(nil), s.Executions...)
	for n := range s.Executions {
		e := &s.Executions[n]
		e.Attempts = append([]controlPathAttempt(nil), e.Attempts...)
		e.Calls = append([]controlCall(nil), e.Calls...)
		for k := range e.Calls {
			if e.Calls[k].ActualMicros != nil {
				v := *e.Calls[k].ActualMicros
				e.Calls[k].ActualMicros = &v
			}
		}
		if e.Publication != nil {
			v := *e.Publication
			e.Publication = &v
		}
	}
	if s.LegacyAcknowledgment != nil {
		a := *s.LegacyAcknowledgment
		a.Entries = append([]legacyAcknowledgedReservation(nil), a.Entries...)
		s.LegacyAcknowledgment = &a
	}
	if s.Accounting != nil {
		a := *s.Accounting
		a.Entries = append([]controlAccountingObservation(nil), a.Entries...)
		s.Accounting = &a
	}
	s.Migration.UnmappedKeys = append([]string(nil), s.Migration.UnmappedKeys...)
	s.Migration.Sources = append([]legacySourceBarrier(nil), s.Migration.Sources...)
	for n := range s.Migration.Sources {
		s.Migration.Sources[n].Keys = append([]string(nil), s.Migration.Sources[n].Keys...)
	}
	return s
}
func encodeControlSnapshot(input controlSnapshot) ([]byte, error) {
	if err := validateControlSnapshot(input); err != nil {
		return nil, err
	}
	s := cloneControlSnapshot(input)
	sort.Slice(s.Intents, func(i, j int) bool { return s.Intents[i].ID < s.Intents[j].ID })
	sort.Slice(s.Executions, func(i, j int) bool { return s.Executions[i].ID < s.Executions[j].ID })
	for n := range s.Executions {
		e := &s.Executions[n]
		sort.Slice(e.Calls, func(i, j int) bool { return e.Calls[i].Ordinal < e.Calls[j].Ordinal })
		sort.Slice(e.Attempts, func(i, j int) bool { return e.Attempts[i].PathSHA256 < e.Attempts[j].PathSHA256 })
	}
	if s.Accounting != nil {
		sort.Slice(s.Accounting.Entries, func(i, j int) bool { return s.Accounting.Entries[i].Key < s.Accounting.Entries[j].Key })
	}
	sort.Strings(s.Migration.UnmappedKeys)
	for n := range s.Migration.Sources {
		sort.Strings(s.Migration.Sources[n].Keys)
	}
	sort.Slice(s.Migration.Sources, func(i, j int) bool {
		a, b := s.Migration.Sources[i].Identity, s.Migration.Sources[j].Identity
		if a.RepoID != b.RepoID {
			return a.RepoID < b.RepoID
		}
		return a.Commit < b.Commit
	})
	payload, err := json.Marshal(s)
	if err != nil {
		return nil, errControlSnapshot
	}
	encoded, err := json.Marshal(controlEnvelope{s, sha256Digest(payload)})
	if err != nil {
		return nil, errControlSnapshot
	}
	// Reserve audit/header growth and the emergency allowance independently of
	// each durable record ceiling. All arithmetic stays under the 8 MiB budget.
	remaining := maxControlBytes - len(encoded) - controlEmergencyBytes - 1024
	audit, _ := json.Marshal(s.Migration)
	remaining -= maxControlAuditBytes - len(audit)
	// Old v3 snapshots remain readable at their accepted capacity. Upgrading
	// to a checkpoint must reserve its full bounded future growth atomically.
	if s.Accounting != nil {
		accounting, _ := json.Marshal(s.Accounting)
		remaining -= maxControlAccountingBytes - len(accounting)
	}
	for _, i := range s.Intents {
		raw, _ := json.Marshal(i)
		remaining -= i.GrowthCeiling - len(raw)
		if remaining < 0 {
			return nil, errControlCapacity
		}
	}
	for _, e := range s.Executions {
		raw, _ := json.Marshal(e)
		remaining -= e.GrowthCeiling - len(raw)
		if remaining < 0 {
			return nil, errControlCapacity
		}
	}
	if remaining < 0 {
		return nil, errControlCapacity
	}
	return encoded, nil
}
func decodeControlSnapshot(data []byte) (controlSnapshot, error) {
	fail := func() (controlSnapshot, error) { return controlSnapshot{}, errControlSnapshot }
	if !boundedControlJSON(data) {
		return fail()
	}
	var envelope controlEnvelope
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&envelope) != nil {
		return fail()
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		return fail()
	}
	canonical, err := encodeControlSnapshot(envelope.Snapshot)
	if err != nil || !bytes.Equal(data, canonical) {
		return fail()
	}
	return envelope.Snapshot, nil
}

// Bound depth and collection allocations before decoding typed records. The
// subsequent canonical comparison also rejects alternate names/escapes/order.
func boundedControlJSON(data []byte) bool {
	if len(data) == 0 || len(data) > maxControlBytes || !utf8.Valid(data) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	tokens := 0
	var value func(string, int) bool
	value = func(field string, depth int) bool {
		tokens++
		if depth > 12 || tokens > 1000000 {
			return false
		}
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		delimiter, ok := token.(json.Delim)
		if !ok {
			return true
		}
		switch delimiter {
		case '{':
			names := map[string]bool{}
			for decoder.More() {
				token, err := decoder.Token()
				name, ok := token.(string)
				if err != nil || !ok || len(name) > 64 || len(names) >= 64 || names[name] {
					return false
				}
				names[name] = true
				if !value(name, depth+1) {
					return false
				}
			}
			closing, err := decoder.Token()
			return err == nil && closing == json.Delim('}')
		case '[':
			limit := 0
			switch field {
			case "intents", "executions", "UnmappedKeys", "Keys", "entries":
				limit = 4096
			case "Sources", "attempts":
				limit = 128
			case "calls":
				limit = 16
			default:
				return false
			}
			for count := 0; decoder.More(); count++ {
				if count >= limit || !value("", depth+1) {
					return false
				}
			}
			closing, err := decoder.Token()
			return err == nil && closing == json.Delim(']')
		}
		return false
	}
	if !value("", 0) {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}
