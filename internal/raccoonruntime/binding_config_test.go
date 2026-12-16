package raccoonruntime

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"workbuddy2api/internal/credentialstore"
	rc "workbuddy2api/internal/providers/raccoon"
)

type bindingTestAuthority struct{ raw json.RawMessage }

func (s *bindingTestAuthority) Update(_ context.Context, _ string, fn func(json.RawMessage) (json.RawMessage, error)) error {
	raw, err := fn(s.raw)
	if err == nil {
		s.raw = raw
	}
	return err
}
func (s *bindingTestAuthority) View(context.Context, string) (json.RawMessage, error) {
	return s.raw, nil
}

type bindingTestSecrets struct{}

func (bindingTestSecrets) Kind() string     { return "synthetic" }
func (bindingTestSecrets) Identity() string { return "binding-test" }
func (bindingTestSecrets) Load(context.Context, string) (credentialstore.Record, error) {
	panic("unexpected credential access")
}
func (bindingTestSecrets) Save(context.Context, string, credentialstore.Record) error {
	panic("unexpected credential access")
}
func (bindingTestSecrets) Delete(context.Context, string) error {
	panic("unexpected credential access")
}

func bindingRuntime(t *testing.T) (*Runtime, *bindingTestAuthority, string) {
	t.Helper()
	store := &bindingTestAuthority{}
	r := &Runtime{Authority: store, Secrets: bindingTestSecrets{}, BindingTTL: 3 * time.Minute, BindingMaxEntries: 2}
	id := rc.AccountID("synthetic-binding-account")
	zero := 0.0
	if err := r.change(context.Background(), func(s *state) error {
		s.Accounts[id] = &Account{ID: id, Ref: "workbuddy2api/raccoon/" + id + "/test", Version: 1, Enabled: true, Expires: time.Now().Add(time.Hour).Unix(), Models: []rc.Model{{Name: "m", Rate: &zero}}, Leases: map[string]int64{}, Blocked: map[string]int64{}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return r, store, id
}

func TestBindingConfigurationTTLAndCapacity(t *testing.T) {
	r, store, id := bindingRuntime(t)
	before := time.Now().Unix()
	for _, key := range []string{"one", "two", "three"} {
		l, err := r.AcquireRoute(context.Background(), "m", key, nil, Route{})
		if err != nil {
			t.Fatal(err)
		}
		if err := l.Finish(nil, true); err != nil {
			t.Fatal(err)
		}
	}
	s, err := r.decode(store.raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Bindings) != 2 {
		t.Fatalf("capacity = %d", len(s.Bindings))
	}
	b := s.Bindings["three"]
	if b.ID != id || b.Until < before+180 || b.Until > time.Now().Unix()+180 {
		t.Fatalf("wrong configured binding: %+v", b)
	}
}

func TestDisabledBindingsDoNotReadOrRenewExistingPrimary(t *testing.T) {
	for _, runtimeDisabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "route-shadow-prefix", true: "global-switch"}[runtimeDisabled], func(t *testing.T) {
			r, store, id := bindingRuntime(t)
			r.BindingsDisabled = runtimeDisabled
			other := rc.AccountID("other-synthetic-account")
			old := binding{ID: other, Until: time.Now().Add(time.Minute).Unix()}
			if err := r.change(context.Background(), func(s *state) error { s.Bindings["existing"] = old; return nil }); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"existing", "new"} {
				l, err := r.AcquireRoute(context.Background(), "m", key, nil, Route{DisableBinding: !runtimeDisabled})
				if err != nil || l.Account.ID != id {
					t.Fatalf("acquire: lease=%v error=%v", l, err)
				}
				if err := l.Finish(nil, true); err != nil {
					t.Fatal(err)
				}
			}
			s, err := r.decode(store.raw)
			if err != nil {
				t.Fatal(err)
			}
			if len(s.Bindings) != 1 || s.Bindings["existing"] != old {
				t.Fatal("disabled affinity updated bindings")
			}
		})
	}
}
