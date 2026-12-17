package codeartsruntime

import (
	"testing"
)

func TestMetadataReceiptClaimsGroupInitializationOnlyOnce(t *testing.T) {
	authority, secrets, proto := fixtures()
	first := testRuntime(t, authority, secrets, proto)
	second := testRuntime(t, authority, secrets, proto)
	type receipt struct {
		account Account
		created bool
		err     error
	}
	results := make(chan receipt, 2)
	for _, runtime := range []*Runtime{first, second} {
		go func(r *Runtime) {
			a, created, err := r.StageMetadataWithReceipt(t.Context(), "fixture", []string{"fixture-model"}, "source-fixture")
			results <- receipt{a, created, err}
		}(runtime)
	}
	x, y := <-results, <-results
	if x.err != nil || y.err != nil || x.created == y.created || x.account.ID == "" || x.account.ID != y.account.ID {
		t.Fatalf("inconsistent creation acknowledgement: %v, %v, created=%t/%t", x.err, y.err, x.created, y.created)
	}
	if _, created, err := second.StageMetadataWithReceipt(t.Context(), "different", nil, "source-fixture"); err == nil || created {
		t.Fatal("conflicting metadata reported as new")
	}
}
