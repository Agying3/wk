package raccoonruntime

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"workbuddy2api/internal/accountpolicy"
)

type lostLeaseReply struct{ *bindingTestAuthority }

func (s lostLeaseReply) Update(ctx context.Context, key string, fn func(json.RawMessage) (json.RawMessage, error)) error {
	if err := s.bindingTestAuthority.Update(ctx, key, fn); err != nil {
		return err
	}
	return errors.New("injected lost acknowledgement")
}

func TestLeaseAdmissionReplyLostAfterWrite(t *testing.T) {
	r, store, id := bindingRuntime(t)
	r.Authority = lostLeaseReply{store}
	l, err := r.AcquireRoute(t.Context(), "m", "", nil, Route{})
	var receipt *accountpolicy.LeaseAdmissionError
	if l != nil || !errors.As(err, &receipt) || receipt.ReleaseConfirmed || Failure(err).Code != "raccoon_store_unavailable" {
		t.Fatalf("acquisition error %v", err)
	}
	state, err := r.decode(store.raw)
	if err != nil || len(state.Accounts[id].Leases) != 1 {
		t.Fatal("fixture must have committed one lease without returning its handle")
	}
}
