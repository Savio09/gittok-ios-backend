package generation

import (
	"encoding/hex"
	"slices"
)

// AccountingEntry is an observation, never dispatch or settlement authority.
// The opaque key matches historical entries without changing their format.
type AccountingEntry struct {
	Key           string
	MaximumMicros int64
	ActualMicros  int64
	Settled       bool
}

// AccountingInventory is a bounded, independent snapshot under ledger ownership.
// Digest identifies the exact durable bytes observed. A migration must remain
// quiescent until its control-state commit; retaining this value does not freeze
// subsequent ledger operations or prove that a provider call did not happen.
type AccountingInventory struct {
	ledgerID string
	windowID string
	digest   string
	entries  []AccountingEntry
}

// Inventory lets migration detect every outstanding charge, including entries
// whose old job receipt was evicted. It never reserves, settles or rewrites data.
// Missing, modified, blocked or lost ownership fails closed, never as empty data.
func (l *Ledger) Inventory() (AccountingInventory, error) {
	if l == nil {
		return AccountingInventory{}, ErrLedgerUnavailable
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.ready(); err != nil {
		return AccountingInventory{}, err
	}
	out := AccountingInventory{ledgerID: l.state.ID, windowID: l.state.WindowID, digest: hex.EncodeToString(l.digest[:]), entries: make([]AccountingEntry, len(l.state.Entries))}
	for index, entry := range l.state.Entries {
		out.entries[index] = AccountingEntry{Key: entry.Key, MaximumMicros: entry.Maximum, ActualMicros: entry.Actual, Settled: entry.Settled}
	}
	return out, nil
}

// Accessors preserve the inventory observation even when callers annotate their
// own copies. Entries returns an independent list; no setter grants authority.
func (i AccountingInventory) LedgerID() string           { return i.ledgerID }
func (i AccountingInventory) WindowID() string           { return i.windowID }
func (i AccountingInventory) Digest() string             { return i.digest }
func (i AccountingInventory) Entries() []AccountingEntry { return slices.Clone(i.entries) }

// Find compares known historical call identities with one observed snapshot.
// An absent result says only that this snapshot contains no such reservation;
// callers must still account for all other entries before enabling new work.
func (i AccountingInventory) Find(jobID, callID string) (AccountingEntry, bool, error) {
	if i.ledgerID == "" || i.digest == "" || i.entries == nil {
		return AccountingEntry{}, false, ErrLedgerUnavailable
	}
	if !validIdentity(jobID) || !validIdentity(callID) {
		return AccountingEntry{}, false, ErrInvalidReservation
	}
	key := reservationKey(jobID, callID)
	for _, entry := range i.entries {
		if entry.Key == key {
			return entry, true, nil
		}
	}
	return AccountingEntry{}, false, nil
}
