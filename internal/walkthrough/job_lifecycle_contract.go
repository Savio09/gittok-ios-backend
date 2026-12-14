package walkthrough

import (
	"errors"
	"time"
)

// executionState describes service-owned work, not a caller's probe/receipt.
// These pure rules do not authorize dispatch or replace durable ownership.
type executionState string

const (
	executionQueued      executionState = "queued"
	executionReading     executionState = "reading"
	executionWriting     executionState = "writing"
	executionReviewing   executionState = "reviewing"
	executionPublishing  executionState = "publishing"
	executionReady       executionState = "ready"
	executionFailed      executionState = "failed"
	executionInterrupted executionState = "interrupted"
	executionExpired     executionState = "expired"
	executionCancelled   executionState = "cancelled"
	executionUnavailable executionState = "unavailable"
)

var (
	errExecutionTransition = errors.New("invalid execution transition")
	errPublicationCommit   = errors.New("publication is not eligible to commit")
)

func activeExecutionState(state executionState) bool {
	switch state {
	case executionQueued, executionReading, executionWriting, executionReviewing, executionPublishing:
		return true
	}
	return false
}

// restoredExecutionState never resumes the engine or promotes an orphan.
// Restored ready still needs artifact validation and a fresh visibility gate.
func restoredExecutionState(state executionState) (executionState, error) {
	if activeExecutionState(state) {
		return executionInterrupted, nil
	}
	switch state {
	case executionReady, executionFailed, executionInterrupted, executionExpired, executionCancelled, executionUnavailable:
		return state, nil
	default:
		return "", errExecutionTransition
	}
}

// validateExecutionTransition checks structural edges only. In particular,
// publishing -> ready additionally requires validatePublicationCommit within
// the coordinated gate/control transaction; this check alone is insufficient.
func validateExecutionTransition(from, to executionState) error {
	if _, err := restoredExecutionState(from); err != nil {
		return err
	}
	if _, err := restoredExecutionState(to); err != nil {
		return err
	}
	if activeExecutionState(from) {
		if to == from || to == executionFailed || to == executionInterrupted || to == executionUnavailable {
			return nil
		}
	}
	allowed := false
	switch from {
	case executionQueued:
		allowed = to == executionReading || to == executionExpired || to == executionCancelled
	case executionReading:
		allowed = to == executionWriting
	case executionWriting:
		allowed = to == executionReading || to == executionReviewing
	case executionReviewing:
		allowed = to == executionWriting || to == executionPublishing
	case executionPublishing:
		allowed = to == executionReady
	case executionReady:
		allowed = to == executionExpired || to == executionUnavailable
	}
	if !allowed {
		return errExecutionTransition
	}
	return nil
}

// publicationPermit is persisted before artifact I/O. Its identity, digest,
// deadline and generations bind one live execution's publication authority.
type publicationPermit struct {
	ExecutionID          string
	Generation           uint64
	ArtifactID           string
	PayloadSHA256        string
	Deadline             time.Time
	VisibilityGeneration uint64
}

// publicationCommitCheck contains current observations from the control store
// and visibility gate. Artifact durability/integrity must be checked separately.
type publicationCommitCheck struct {
	State                  executionState
	ExecutionID            string
	Generation             uint64
	Eligible               bool
	AccountingFinal        bool
	ArtifactID             string
	PayloadSHA256          string
	ArtifactExpiresAt      time.Time
	VisibilityGeneration   uint64
	PublicIdentityVerified bool
	Now                    time.Time
}

// validatePublicationCommit must run under coordinated gate/control ownership
// through the bounded durable control commit. Do not hold that ownership during
// network or bulk artifact I/O. A successful check alone is not a race barrier.
func validatePublicationCommit(permit publicationPermit, check publicationCommitCheck) error {
	if check.State != executionPublishing || !check.Eligible || !check.AccountingFinal || !check.PublicIdentityVerified {
		return errPublicationCommit
	}
	if !idPattern.MatchString(permit.ExecutionID) || !idPattern.MatchString(permit.ArtifactID) || !validSHA256Digest(permit.PayloadSHA256) || permit.Generation == 0 {
		return errPublicationCommit
	}
	if check.ExecutionID != permit.ExecutionID || check.Generation != permit.Generation || check.ArtifactID != permit.ArtifactID || check.PayloadSHA256 != permit.PayloadSHA256 || check.VisibilityGeneration != permit.VisibilityGeneration {
		return errPublicationCommit
	}
	if check.Now.IsZero() || permit.Deadline.IsZero() || check.ArtifactExpiresAt.IsZero() || !check.Now.Before(permit.Deadline) || !check.Now.Before(check.ArtifactExpiresAt) {
		return errPublicationCommit
	}
	return nil
}
