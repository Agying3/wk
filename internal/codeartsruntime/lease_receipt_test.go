package codeartsruntime

import (
	"encoding/json"
	"errors"
	"testing"

	"workbuddy2api/internal/accountpolicy"
)

func TestLeaseAdmissionModelCommitFailure(t *testing.T) {
	a, secrets, protocol := fixtures()
	r := testRuntime(t, a, secrets, protocol)
	seedAccount(t, r, protocol, "ca_fixture", false)
	attempts := 0
	a.failCommit = func(raw json.RawMessage) bool {
		var state runtimeState
		if err := json.Unmarshal(raw, &state); err != nil {
			t.Fatal(err)
		}
		if len(state.Leases) == 0 {
			return false
		}
		attempts++
		return true
	}
	l, err := r.AcquireLease(t.Context(), "shared-model", nil, "")
	var receipt *accountpolicy.LeaseAdmissionError
	if attempts != 1 || l != nil || !errors.Is(err, ErrAuthority) || !errors.As(err, &receipt) || receipt.ReleaseConfirmed {
		t.Fatalf("acquisition error %v, lease commit attempts %d", err, attempts)
	}
	l, err = r.PickLease(t.Context(), "missing-model", nil)
	if attempts != 1 || l != nil || !errors.Is(err, ErrUnavailable) || errors.As(err, &receipt) {
		t.Fatal("unavailable model created a release obligation")
	}
}
