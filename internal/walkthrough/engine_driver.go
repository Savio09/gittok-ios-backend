package walkthrough

import (
	"context"
	"strconv"

	"github.com/Savio09/gittok-ios-backend/internal/generation"
)

type engineCallPlan struct {
	Ordinal                                   int
	Role, Model, PolicySHA256, PreparedSHA256 string
	MaxInputBytes, MaxOutputTokens            int
	MaximumMicros                             int64
}
type enginePreparedCall struct {
	SHA256                   string
	InputBytes, OutputTokens int
	MaximumMicros            int64
}

// Private, per-execution accounting. Implementations acknowledge durable call
// ownership; stage notifications and recovered Ledger rows cannot authorize send.
type engineCallDriver interface {
	ReservePlans(context.Context, string, []engineCallPlan) ([]generation.Reservation, error)
	BeforeDispatch(context.Context, generation.Reservation, enginePreparedCall) error
	Finish(generation.Reservation, *int64) error
	ReleaseUnused(generation.Reservation) error
}

type directEngineCalls struct{ ledger *generation.Ledger }

func (d directEngineCalls) ReservePlans(ctx context.Context, job string, plans []engineCallPlan) ([]generation.Reservation, error) {
	var reservations []generation.Reservation
	for _, plan := range plans {
		if err := ctx.Err(); err != nil {
			return reservations, err
		}
		reservation, err := d.ledger.Reserve(job, "responses-v1-"+strconv.Itoa(plan.Ordinal), plan.MaximumMicros)
		if err != nil {
			return reservations, err
		}
		if reservation.AlreadyReserved || reservation.AlreadySettled {
			return reservations, ErrProviderUnavailable
		}
		reservations = append(reservations, reservation)
	}
	return reservations, nil
}
func (d directEngineCalls) BeforeDispatch(ctx context.Context, res generation.Reservation, _ enginePreparedCall) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	checked, err := d.ledger.Reserve(res.JobID, res.CallID, res.MaxCostMicros)
	if err != nil {
		return err
	}
	if !checked.AlreadyReserved || checked.AlreadySettled {
		return ErrProviderUnavailable
	}
	return nil
}
func (d directEngineCalls) Finish(res generation.Reservation, actual *int64) error {
	if actual == nil {
		return nil
	}
	return d.ledger.Settle(res, *actual)
}
func (d directEngineCalls) ReleaseUnused(res generation.Reservation) error {
	return d.ledger.Settle(res, 0)
}

func (e *Engine) runOwned(ctx context.Context, job string, inv *Investigation, stage func(string), driver engineCallDriver, presentation ownedPresentation, stats *providerHTTPStats) (Accepted, error) {
	if e == nil || e.driver != nil || driver == nil || inv == nil || presentation.validate(inv.Snapshot().Identity) != nil {
		return Accepted{}, ErrProviderUnavailable
	}
	owned := *e
	owned.providerHTTP = stats
	owned.driver, owned.callPolicySHA256 = driver, presentation.descriptor.GenerationSHA256
	owned.presentation = &presentation
	return owned.Run(ctx, job, inv, stage)
}

func (e *Engine) callDriver() engineCallDriver {
	if e.driver != nil {
		return e.driver
	}
	return directEngineCalls{ledger: e.ledger}
}

func (e *Engine) callPlan(ordinal int, role string, inputBytes, outputTokens int, maximum int64, digest string) engineCallPlan {
	return engineCallPlan{Ordinal: ordinal, Role: role, Model: e.cfg.Model, PolicySHA256: e.callPolicySHA256,
		MaxInputBytes: inputBytes, MaxOutputTokens: outputTokens, MaximumMicros: maximum, PreparedSHA256: digest}
}

func (e *Engine) reserveCalls(ctx context.Context, job string, plans []engineCallPlan) ([]*reservedCall, error) {
	reservations, reserveErr := e.callDriver().ReservePlans(ctx, job, plans)
	receipts := make([]*reservedCall, 0, len(plans))
	for index, reservation := range reservations {
		if index >= len(plans) || reservation.AlreadyReserved || reservation.AlreadySettled || reservation.JobID != job || reservation.CallID != "responses-v1-"+strconv.Itoa(plans[index].Ordinal) || reservation.MaxCostMicros != plans[index].MaximumMicros {
			reserveErr = accountingFailure(ErrProviderUnavailable, reserveErr)
			break
		}
		receipt := e.freshCall(job, plans[index].Ordinal, reservation)
		receipt.state.plan = plans[index]
		receipts = append(receipts, receipt)
	}
	if reserveErr != nil || len(receipts) != len(plans) {
		return nil, accountingFailure(ErrProviderUnavailable, providerReservationError(reserveErr), e.releaseUnused(receipts...))
	}
	return receipts, nil
}
