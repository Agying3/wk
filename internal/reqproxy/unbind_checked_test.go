package reqproxy

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUnbindSurfacesFailureAndRetriesDurableWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.Update(func(st *State) {
		st.Bindings["keep"] = Binding{SlotID: "one"}
		st.Bindings["remove"] = Binding{SlotID: "one"}
	})
	m := &Manager{store: s, pool: NewPool(s, 10000, 10100)}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := m.UnbindAccount("remove"); err == nil {
		t.Fatal("failed flush reported success")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := m.UnbindAccount("remove"); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	reopened.View(func(st *State) {
		if len(st.Bindings) != 1 || st.Bindings["keep"].SlotID != "one" {
			t.Fatal("wrong durable bindings")
		}
	})
}
