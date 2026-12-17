package raccoonruntime

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

type acknowledgementLoss struct {
	*bindingTestAuthority
	writes int
	lost   error
}

func (a *acknowledgementLoss) Update(ctx context.Context, key string, change func(json.RawMessage) (json.RawMessage, error)) error {
	a.writes++
	if err := a.bindingTestAuthority.Update(ctx, key, change); err != nil {
		return err
	}
	return a.lost
}

func TestSettlementReceiptNeverReplays(t *testing.T) {
	for _, mode := range []string{"expired", "replaced", "committed_without_receipt", "ok"} {
		t.Run(mode, func(t *testing.T) {
			r, store, id := bindingRuntime(t)
			ctx := t.Context()
			l, err := r.Acquire(ctx, "m", "", nil)
			if err != nil {
				t.Fatal(err)
			}
			var want error
			cost := 2.0
			if mode == "expired" || mode == "replaced" {
				err = r.edit(ctx, id, func(a *Account) error {
					if mode == "expired" {
						a.Leases[l.key] = time.Now().Add(-time.Second).Unix()
					} else {
						a.Ref += "-new"
						a.Version++
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				want = ErrSettlementSkipped
				cost = 0
			}
			a := &acknowledgementLoss{bindingTestAuthority: store}
			r.Authority = a
			if mode == "committed_without_receipt" {
				a.lost = errors.New("synthetic commit reply lost")
				want = a.lost
			}
			for i := 0; i < 2; i++ {
				if err := l.SettleDispatched(nil, false, 2, true); !errors.Is(err, want) {
					t.Fatalf("receipt %d=%v, want %v", i, err, want)
				}
			}
			account, err := r.Get(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if a.writes != 1 || account.InFlight() != 0 || account.Spent != cost || account.UnknownCharges != 0 {
				t.Fatalf("writes=%d occupied=%d spent=%v unknown=%d", a.writes, account.InFlight(), account.Spent, account.UnknownCharges)
			}
		})
	}
}
