package server

import (
	"errors"

	"workbuddy2api/internal/inference"
	rr "workbuddy2api/internal/raccoonruntime"
)

func raccoonAccounting(dispatched bool, err error) (inference.Outcome, inference.Outcome) {
	if errors.Is(err, rr.ErrSettlementSkipped) {
		return inference.Unknown, inference.Confirmed
	}
	if err != nil {
		return inference.Unknown, inference.Unknown
	}
	if dispatched {
		return inference.Confirmed, inference.Confirmed
	}
	return inference.NotApplicable, inference.Confirmed
}
