package walkthrough

import (
	"sort"
	"strconv"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

// legacyAccountingAudit is a migration observation, not admission authority.
// The caller must retain exclusive, quiescent ledger ownership and durably bind
// this exact inventory to the new control snapshot before enabling any work.
// UnmappedKeys blocks ALL paid admission; Sources blocks each numeric ID+commit.
// Neither class expires or changes because a receipt, slug or policy changes.
type legacyAccountingAudit struct {
	LedgerID        string
	WindowID        string
	InventorySHA256 string
	UnmappedKeys    []string
	Sources         []legacySourceBarrier
}

type legacySourceBarrier struct {
	Identity stableSourceIdentity
	Keys     []string
}

// mapLegacyAccounting inspects EVERY outstanding entry, including those whose
// receipts failed or were evicted. Current historical engine versions use only
// responses-v1-1..16; an unrecognized call scheme remains globally unresolved.
// Inputs must come from the strict legacy journal reader and Ledger.Inventory;
// this routine deliberately does not reinterpret lifecycle state as billing.
func mapLegacyAccounting(inventory generation.AccountingInventory, records []journalRecord) (legacyAccountingAudit, error) {
	// Find rejects an uninitialized inventory, unlike its zero-valued accessors.
	if _, _, err := inventory.Find("migration-check", "inventory-check"); err != nil || len(records) > 128 {
		return legacyAccountingAudit{}, generation.ErrLedgerUnavailable
	}
	known := make(map[string]stableSourceIdentity, len(records)*16)
	seen := make(map[string]bool, len(records))
	for _, record := range records {
		source, err := sourceIdentityFor(record.Identity)
		if err != nil || !validArtifactID(record.ID) || seen[record.ID] {
			return legacyAccountingAudit{}, generation.ErrLedgerUnavailable
		}
		seen[record.ID] = true
		for ordinal := 1; ordinal <= 16; ordinal++ {
			key := sha256Digest([]byte(record.ID + "\x00responses-v1-" + strconv.Itoa(ordinal)))
			if _, duplicate := known[key]; duplicate {
				return legacyAccountingAudit{}, generation.ErrLedgerUnavailable
			}
			known[key] = source
		}
	}
	audit := legacyAccountingAudit{LedgerID: inventory.LedgerID(), WindowID: inventory.WindowID(), InventorySHA256: inventory.Digest()}
	sources := make(map[stableSourceIdentity][]string)
	for _, entry := range inventory.Entries() {
		if entry.Settled {
			continue
		}
		if source, ok := known[entry.Key]; ok {
			sources[source] = append(sources[source], entry.Key)
		} else {
			audit.UnmappedKeys = append(audit.UnmappedKeys, entry.Key)
		}
	}
	sort.Strings(audit.UnmappedKeys)
	for identity, keys := range sources {
		sort.Strings(keys)
		audit.Sources = append(audit.Sources, legacySourceBarrier{Identity: identity, Keys: keys})
	}
	sort.Slice(audit.Sources, func(i, j int) bool {
		a, b := audit.Sources[i].Identity, audit.Sources[j].Identity
		if a.RepoID != b.RepoID {
			return a.RepoID < b.RepoID
		}
		return a.Commit < b.Commit
	})
	return audit, nil
}
