package inference

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"workbuddy2api/internal/accountpolicy"
)

func TestAdmissionReceiptAcrossFallbacks(t *testing.T) {
	o := new(Observation)
	o.RecordAdmissionError(context.Canceled)
	if o.Snapshot() != (Completion{}) {
		t.Fatal("ordinary rejection changed accounting")
	}
	for _, released := range []bool{true, false, true} {
		err := fmt.Errorf("admission: %w", &accountpolicy.LeaseAdmissionError{Cause: context.Canceled, ReleaseConfirmed: released})
		if !errors.Is(err, context.Canceled) {
			t.Fatal("changed cancellation identity")
		}
		o.RecordAdmissionError(err)
		if s := o.Snapshot(); s.Settlement != NotApplicable || s.Release == NotApplicable || (!released && s.Release != Unknown) {
			t.Fatal(s)
		}
	}
	if s := o.Snapshot(); s.Release != Unknown || s.Output != NotApplicable {
		t.Fatal("later release concealed missing evidence")
	}
}
