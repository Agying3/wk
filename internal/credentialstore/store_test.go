package credentialstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

func TestReferenceCannotEscapeStoreOrBecomeCommandOption(t *testing.T) {
	for _, ref := range []string{"", "/absolute", "../outside", "codearts/../outside", "codearts\\outside", "-option", "codearts/-option", "codearts\nsecret", "codearts//empty"} {
		if ValidReference(ref) {
			t.Fatal("unsafe credential reference accepted")
		}
	}
	if !ValidReference("codearts/accounts/ca_fixture") {
		t.Fatal("generated account reference rejected")
	}
}
func TestWholeSecretRecordRoundTripAndRedactedFormatting(t *testing.T) {
	r := Record{Version: 1, Generation: 2, AttemptID: "attempt", Payload: json.RawMessage(`{"secret":"fixture-private"}`)}
	raw, e := encode(r)
	if e != nil {
		t.Fatal(e)
	}
	next, e := decode(raw)
	if e != nil || next.Generation != 2 || next.AttemptID != "attempt" {
		t.Fatal("secret generation envelope lost")
	}
	if fmt.Sprint(r) != "[redacted secure credential record]" {
		t.Fatal("record formatter reveals secret")
	}
	if _, e := decode([]byte(`{"version":1,"generation":0}`)); !errors.Is(e, ErrCorrupt) {
		t.Fatal("invalid secret record accepted")
	}
}
func TestPassRequiresExplicitExistingBackend(t *testing.T) {
	if _, e := NewPass(PassOptions{Identity: "test", Directory: "relative"}); !errors.Is(e, ErrUnavailable) {
		t.Fatal("relative pass root accepted")
	}
	if _, e := NewPass(PassOptions{}); !errors.Is(e, ErrUnavailable) {
		t.Fatal("missing secure backend silently fell back")
	}
}

// Keep interface shape covered without exposing a production memory factory.
var _ Store = (*unavailableStore)(nil)

type unavailableStore struct{}

func (*unavailableStore) Kind() string     { return "test" }
func (*unavailableStore) Identity() string { return "test" }
func (*unavailableStore) Load(context.Context, string) (Record, error) {
	return Record{}, ErrUnavailable
}
func (*unavailableStore) Save(context.Context, string, Record) error { return ErrUnavailable }
func (*unavailableStore) Delete(context.Context, string) error       { return ErrUnavailable }
