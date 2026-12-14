package walkthrough

import (
	"errors"
	"math"
)

// StoreAdminReconciliation describes one acknowledged control revision. Repeated
// observations are not additive, and an empty checkpoint is not global history.
// Review flags retain uncertainty independently of settlement or attribution.
type StoreAdminReconciliation struct {
	HeldReviewRequired       StoreAdminHeldRows    `json:"held_review_required"`
	SettledReviewRequired    StoreAdminSettledRows `json:"settled_review_required"`
	SettledWithoutReview     StoreAdminSettledRows `json:"settled_without_review"`
	GlobalReviewRequiredRows int                   `json:"global_review_required_rows"`
}

// StoreAdminHeldRows reports retained maxima, not incurred charges. On overflow
// the amount is null while Rows remains the complete bucket count.
type StoreAdminHeldRows struct {
	Rows              int    `json:"rows"`
	HeldMaximumMicros *int64 `json:"held_maximum_micros"`
	AmountOverflow    bool   `json:"amount_overflow"`
}

// StoreAdminSettledRows reports recorded amounts, not verified provider outcomes
// or invoices. A zero amount with a nonzero Rows count is a real observation.
type StoreAdminSettledRows struct {
	Rows           int    `json:"rows"`
	RecordedMicros *int64 `json:"recorded_micros"`
	AmountOverflow bool   `json:"amount_overflow"`
}

// The caller supplies only its existing successful Snapshot after reconciled
// open. This pure projection grants no authority and retains no checkpoint rows.
func projectStoreAdminReconciliation(s controlSnapshot) *StoreAdminReconciliation {
	a := s.Accounting
	if a == nil || s.Version != 3 || s.Revision == 0 || a.OwnerStartRevision != s.Revision || !validArtifactID(s.StoreID) || !validArtifactID(s.LedgerID) || !validArtifactID(s.ArtifactStoreID) || !validControlWindow(a.WindowID) || validateControlAccounting(a, s) != nil {
		return nil
	}
	result := &StoreAdminReconciliation{
		HeldReviewRequired:    StoreAdminHeldRows{HeldMaximumMicros: new(int64)},
		SettledReviewRequired: StoreAdminSettledRows{RecordedMicros: new(int64)},
		SettledWithoutReview:  StoreAdminSettledRows{RecordedMicros: new(int64)},
	}
	for _, row := range a.Entries {
		if row.GlobalReviewRequired {
			result.GlobalReviewRequiredRows++
		}
		if !row.Settled {
			if !row.ReviewRequired {
				return nil
			}
			b := &result.HeldReviewRequired
			b.Rows++
			b.HeldMaximumMicros = addReconciliationAmount(b.HeldMaximumMicros, row.MaximumMicros)
		} else {
			b := &result.SettledWithoutReview
			if row.ReviewRequired {
				b = &result.SettledReviewRequired
			}
			b.Rows++
			b.RecordedMicros = addReconciliationAmount(b.RecordedMicros, row.ActualMicros)
		}
	}
	result.HeldReviewRequired.AmountOverflow = result.HeldReviewRequired.HeldMaximumMicros == nil
	result.SettledReviewRequired.AmountOverflow = result.SettledReviewRequired.RecordedMicros == nil
	result.SettledWithoutReview.AmountOverflow = result.SettledWithoutReview.RecordedMicros == nil
	return result
}

func addReconciliationAmount(sum *int64, amount int64) *int64 {
	if sum == nil || amount > math.MaxInt64-*sum {
		return nil
	}
	*sum += amount
	return sum
}

// Registered before every owner Close defer, so final errors include cleanup.
// Preserve existing partial results while withholding this financial observation.
func finalizeStoreAdminResult(result *StoreAdminResult, err *error) {
	if *err != nil {
		result.Reconciliation = nil
		*err = errors.Join(ErrStoreAdminRefused, *err)
	}
}
