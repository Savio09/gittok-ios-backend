package walkthrough

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

// This immutable operator decision permits fresh admission despite precisely
// identified historical uncertainty. It is not settlement or replay authority.
type legacyAdmissionAcknowledgment struct {
	Version          int                             `json:"version"`
	StoreID          string                          `json:"store_id"`
	LedgerID         string                          `json:"ledger_id"`
	WindowID         string                          `json:"window_id"`
	InventorySHA256  string                          `json:"inventory_sha256"`
	ReviewedRevision uint64                          `json:"reviewed_revision"`
	RecordedAt       time.Time                       `json:"recorded_at"`
	Operator         string                          `json:"operator"`
	Reason           string                          `json:"reason"`
	Entries          []legacyAcknowledgedReservation `json:"entries"`
}
type legacyAcknowledgedReservation struct {
	Key           string `json:"key"`
	MaximumMicros int64  `json:"maximum_micros"`
}
type legacyAcknowledgmentOptions struct {
	ControlID        string
	Revision         uint64
	InventorySHA256  string
	Operator, Reason string
}

func acknowledgmentText(s string, maximum int) bool {
	if s == "" || len(s) > maximum || !utf8.ValidString(s) || strings.TrimSpace(s) != s {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
func validateLegacyAcknowledgment(s controlSnapshot) error {
	a := s.LegacyAcknowledgment
	if a == nil {
		return nil
	}
	if a.Version != 1 || a.StoreID != s.StoreID || a.LedgerID != s.LedgerID || a.WindowID != s.Migration.WindowID || a.InventorySHA256 != s.Migration.InventorySHA256 || a.ReviewedRevision == 0 || a.ReviewedRevision >= s.Revision || a.RecordedAt.IsZero() || !validControlTime(a.RecordedAt) || !acknowledgmentText(a.Operator, 128) || !acknowledgmentText(a.Reason, 1024) || s.Accounting == nil || a.ReviewedRevision >= s.Accounting.OwnerStartRevision || len(a.Entries) == 0 || len(a.Entries) != len(s.Migration.UnmappedKeys) {
		return errControlSnapshot
	}
	historical := map[string]bool{}
	for _, key := range s.Migration.UnmappedKeys {
		historical[key] = true
	}
	rows := map[string]controlAccountingObservation{}
	for _, row := range s.Accounting.Entries {
		rows[row.Key] = row
	}
	for _, e := range a.Entries {
		row, ok := rows[e.Key]
		if !historical[e.Key] || !ok || e.MaximumMicros <= 0 || row.MaximumMicros != e.MaximumMicros || row.Settled || !row.ReviewRequired || !row.GlobalReviewRequired {
			return errControlSnapshot
		}
		delete(historical, e.Key)
	}
	raw, err := json.Marshal(a)
	if err != nil || len(raw) > maxControlAuditBytes {
		return errControlSnapshot
	}
	return nil
}
func sameLegacyAcknowledgment(a, b *legacyAdmissionAcknowledgment) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// Only pre-activation, inspect-only administration may install this decision.
// Its exact ledger inventory must still be the one audited at migration.
func acknowledgeLegacySnapshot(input controlSnapshot, inventory generation.AccountingInventory, o legacyAcknowledgmentOptions, now time.Time) (controlSnapshot, error) {
	if input.LegacyAcknowledgment != nil || input.StoreID != o.ControlID || input.Revision != o.Revision || inventory.Digest() != o.InventorySHA256 || inventory.Digest() != input.Migration.InventorySHA256 || len(input.Executions) != 0 || len(input.Migration.UnmappedKeys) == 0 || !acknowledgmentText(o.Operator, 128) || !acknowledgmentText(o.Reason, 1024) {
		return controlSnapshot{}, ErrStoreAdminRefused
	}
	for _, i := range input.Intents {
		if i.LegacyVersion == 0 {
			return controlSnapshot{}, ErrStoreAdminRefused
		}
	}
	candidate, _, err := reconcileControlSnapshot(input, inventory, now)
	if err != nil {
		return controlSnapshot{}, err
	}
	claims, err := controlReconciliationClaims(input)
	if err != nil {
		return controlSnapshot{}, err
	}
	rows := map[string]generation.AccountingEntry{}
	for _, row := range inventory.Entries() {
		rows[row.Key] = row
	}
	a := &legacyAdmissionAcknowledgment{Version: 1, StoreID: input.StoreID, LedgerID: input.LedgerID, WindowID: inventory.WindowID(), InventorySHA256: inventory.Digest(), ReviewedRevision: input.Revision, RecordedAt: now, Operator: o.Operator, Reason: o.Reason}
	for _, key := range input.Migration.UnmappedKeys {
		row, ok := rows[key]
		_, claimed := claims[key]
		if !ok || row.Settled || claimed {
			return controlSnapshot{}, ErrStoreAdminRefused
		}
		a.Entries = append(a.Entries, legacyAcknowledgedReservation{key, row.MaximumMicros})
	}
	candidate.LegacyAcknowledgment = a
	if _, err = encodeControlSnapshot(candidate); err != nil {
		return controlSnapshot{}, err
	}
	return candidate, nil
}

// Recheck exact unresolved rows against the live inventory. Nothing else in the
// inventory, including subsequently introduced uncertainty, is acknowledged.
func acknowledgedLegacyKeys(s controlSnapshot, inventory generation.AccountingInventory) (map[string]bool, error) {
	keys := map[string]bool{}
	if s.LegacyAcknowledgment == nil {
		return keys, nil
	}
	if validateLegacyAcknowledgment(s) != nil {
		return nil, errControlSnapshot
	}
	claims, err := controlReconciliationClaims(s)
	if err != nil {
		return nil, err
	}
	rows := map[string]generation.AccountingEntry{}
	for _, row := range inventory.Entries() {
		rows[row.Key] = row
	}
	for _, e := range s.LegacyAcknowledgment.Entries {
		row, exists := rows[e.Key]
		_, claimed := claims[e.Key]
		if !exists || row.Settled || row.MaximumMicros != e.MaximumMicros || claimed {
			return nil, errControlAccountingUnreconciled
		}
		keys[e.Key] = true
	}
	return keys, nil
}
