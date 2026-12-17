package server

import (
	"errors"
	"testing"

	"workbuddy2api/internal/inference"
	rr "workbuddy2api/internal/raccoonruntime"
)

func TestExecutionRaccoonAtomicReceipt(t *testing.T) {
	for _, tc := range []struct {
		name                string
		dispatched          bool
		err                 error
		settlement, release inference.Outcome
	}{
		{"local release", false, nil, inference.NotApplicable, inference.Confirmed},
		{"atomic settle", true, nil, inference.Confirmed, inference.Confirmed},
		{"lost commit reply", true, errors.New("commit reply lost"), inference.Unknown, inference.Unknown},
		{"lost lease", true, rr.ErrSettlementSkipped, inference.Unknown, inference.Confirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, r := raccoonAccounting(tc.dispatched, tc.err)
			if s != tc.settlement || r != tc.release {
				t.Fatalf("settlement=%v release=%v", s, r)
			}
		})
	}
}
