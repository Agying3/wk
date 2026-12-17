package provider

import "testing"

func TestRegistryNamespacesAreExplicitAndInstanceLocal(t *testing.T) {
	definitions := BuiltinDefinitions()
	fixture := Definition{ID: "fixture", Prefix: "fixture/", InvalidModel: "invalid fixture model", ValidateNative: func(s string) bool { return s != "" }, SessionPrefix: "provider:fixture:v1:", HistoryPrefix: "fixture:", GroupPrefix: "fixture/"}
	extended, err := NewRegistry(append(definitions, fixture)...)
	if err != nil {
		t.Fatal(err)
	}
	builtin, err := NewRegistry(definitions...)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		registry             *Registry
		model, owner, native string
	}{
		{extended, "fixture/native/model", "fixture", "native/model"},
		{builtin, "fixture/native/model", WorkBuddy, "fixture/native/model"},
		{extended, "other/native/model", WorkBuddy, "other/native/model"},
		{extended, "codearts/native/model", CodeArts, "native/model"},
		{extended, "raccoon/native/model", Raccoon, "native/model"},
	} {
		model, _, err := tc.registry.Resolve(tc.model)
		if err != nil || model.Provider != tc.owner || model.Native != tc.native {
			t.Fatalf("Resolve(%q)=%+v %v", tc.model, model, err)
		}
	}
	for _, name := range []string{"raccoon/", "codearts/", "fixture/"} {
		model, definition, err := extended.Resolve(name)
		if err == nil || definition.ID == WorkBuddy || model.Provider != definition.ID {
			t.Fatalf("reserved malformed name fell back: %q %+v", name, model)
		}
	}
	if _, err := Grants([]string{"fixture"}); err == nil {
		t.Fatal("test registration changed persisted grants")
	}
	if Allows(nil, "fixture") || !Allows(nil, WorkBuddy) {
		t.Fatal("legacy grants widened")
	}
	copy := extended.Definitions()
	copy[0].ID = "changed"
	model, _, _ := extended.Resolve("glm-5.2")
	if model.Provider != WorkBuddy {
		t.Fatal("registry definitions mutated through returned slice")
	}
}

func TestRegistryRejectsAmbiguousDefinitions(t *testing.T) {
	for _, tc := range [][]Definition{
		nil,
		append(BuiltinDefinitions(), BuiltinDefinitions()[0]),
		append(BuiltinDefinitions(), Definition{ID: "other", Prefix: "raccoon/", ValidateNative: func(string) bool { return true }}),
		append(BuiltinDefinitions(), Definition{ID: "other", Prefix: "arbitrary/deep/", ValidateNative: func(string) bool { return true }}),
	} {
		if _, err := NewRegistry(tc...); err == nil {
			t.Fatal("accepted ambiguous registry")
		}
	}
}
