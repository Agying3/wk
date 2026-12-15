package groups

import (
	"testing"
	"workbuddy2api/internal/provider"
)

func TestProviderGrantsPersistAndOldUpdatesPreserve(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Create("huawei"); err != nil {
		t.Fatal(err)
	}
	legacy, err := s.CreateKey("old", "huawei")
	if err != nil {
		t.Fatal(err)
	}
	key, err := s.CreateKeyWithProviders("new", "huawei", []string{provider.CodeArts})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.UpdateKey(key.ID, "renamed", "huawei"); err != nil {
		t.Fatal(err)
	}
	s, err = New(dir)
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.LookupKey(legacy.Key)
	if err != nil {
		t.Fatal(err)
	}
	if provider.Allows(old.Providers, provider.CodeArts) || !provider.Allows(old.Providers, provider.WorkBuddy) {
		t.Fatal("legacy provider grant changed")
	}
	got, err := s.LookupKey(key.Key)
	if err != nil {
		t.Fatal(err)
	}
	if !provider.Allows(got.Providers, provider.CodeArts) || provider.Allows(got.Providers, provider.WorkBuddy) {
		t.Fatal("update/reopen lost provider restriction")
	}
	got.Providers[0] = provider.WorkBuddy
	again, _ := s.LookupKey(key.Key)
	if again.Providers[0] != provider.CodeArts {
		t.Fatal("caller mutated stored grants")
	}
	empty := []string{}
	if err = s.UpdateKeyWithProviders(key.ID, "renamed", "huawei", &empty); err == nil {
		t.Fatal("empty provider grant accepted")
	}
}
