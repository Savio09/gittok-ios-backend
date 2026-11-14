package walkthrough

import (
	"strconv"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

// Accounting failures retain local causal identity without exposing diagnostic
// paths or provider data through their public text.
type engineAccountingError struct {
	message error
	causes  []error
}

func (e *engineAccountingError) Error() string   { return e.message.Error() }
func (e *engineAccountingError) Unwrap() []error { return e.causes }
func accountingFailure(message error, causes ...error) error {
	kept := []error{message}
	for _, cause := range causes {
		if cause != nil {
			kept = append(kept, cause)
		}
	}
	if len(kept) == 1 {
		return message
	}
	return &engineAccountingError{message: message, causes: kept}
}

// A pair receipt's entire authority is shared across value copies. The Engine
// and its budget remain single-worker objects; this adds no concurrent-use API.
type reservedCall struct{ state *reservedCallState }
type reservedCallState struct {
	self             *reservedCallState
	engine           *Engine
	jobID            string
	call             int
	reservation      generation.Reservation
	plan             engineCallPlan
	consumed         bool
	cleanupAttempted bool
	cleanupErr       error
}

func (e *Engine) freshCall(jobID string, call int, reservation generation.Reservation) *reservedCall {
	s := &reservedCallState{engine: e, jobID: jobID, call: call, reservation: reservation}
	s.self = s
	return &reservedCall{state: s}
}
func (e *Engine) callState(receipt *reservedCall) *reservedCallState {
	if receipt == nil || receipt.state == nil {
		return nil
	}
	s := receipt.state
	if s.self != s || s.engine != e || s.reservation.AlreadyReserved || s.reservation.AlreadySettled || s.reservation.JobID != s.jobID || s.reservation.CallID != "responses-v1-"+strconv.Itoa(s.call) {
		return nil
	}
	return s
}
