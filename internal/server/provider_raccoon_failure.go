package server

import (
	"workbuddy2api/internal/accountpolicy"
	rc "workbuddy2api/internal/providers/raccoon"
)

// Do not infer delivery from lease cleanup. Raccoon's network errors and SSE
// errors remain uncertain; only explicit pre-stream rejections or documented
// local preparation failures permit another attempt within the original budget.
func raccoonReplayEvidence(failure *rc.Failure, localFailure bool) (accountpolicy.Delivery, bool) {
	if failure == nil {
		return accountpolicy.Uncertain, false
	}
	if failure.Rejected {
		return accountpolicy.Refused, true
	}
	if localFailure && (failure.Code == "credential_unavailable" || failure.Code == "proxy_unavailable" || failure.Code == "authorization_required") {
		return accountpolicy.NotSent, true
	}
	return accountpolicy.Uncertain, false
}
