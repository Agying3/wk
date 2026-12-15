package provider

import "testing"

func TestLegacyAndCodeArtsNamespaces(t *testing.T) {
	for _, tc := range []struct{ input, p, n string }{{"glm-5.2", WorkBuddy, "glm-5.2"}, {"codearts/GLM-5.2", CodeArts, "GLM-5.2"}, {"foo/model", WorkBuddy, "foo/model"}} {
		m, err := Parse(tc.input)
		if err != nil || m.Provider != tc.p || m.Native != tc.n {
			t.Fatalf("Parse(%q)=%+v %v", tc.input, m, err)
		}
	}
	for _, id := range []string{"", "codearts/", "codearts/\nmodel"} {
		if _, err := Parse(id); err == nil {
			t.Fatalf("accepted %q", id)
		}
	}
	if !Allows(nil, WorkBuddy) || Allows(nil, CodeArts) {
		t.Fatal("legacy grant expanded")
	}
	for _, g := range [][]string{{}, {"unknown"}} {
		if _, err := Grants(g); err == nil {
			t.Fatal("invalid grant accepted")
		}
	}
	if Allows([]string{CodeArts}, WorkBuddy) || !Allows([]string{CodeArts}, CodeArts) {
		t.Fatal("explicit grant crossed providers")
	}
}
