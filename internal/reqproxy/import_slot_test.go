package reqproxy

import "testing"

func TestRaccoonMatchImportSlot(t *testing.T) {
	p := newGroupTestPool(t, []ProxyGroup{{ID: "pg", Region: "cn"}}, resolverStub{"blocked": {"other"}})
	p.store.Update(func(s *State) { s.Enabled = true; s.Rules.AccountsPerNode = 2 })
	p.SetNodes([]NodeSpec{{ID: "n", Name: "cn", GroupID: "pg"}})
	_, op, e := p.Assign("seed", "cn")
	if e != nil || op == nil {
		t.Fatal("missing slot")
	}
	id := op.SlotID
	if !p.matchImportSlot("new", "cn", id, map[string]bool{"pg": true}, false, 0) || len(p.bindngs) != 1 {
		t.Fatal("preview changed bindings")
	}
	if p.matchImportSlot("second", "cn", id, nil, false, 1) || len(p.bindngs) != 1 {
		t.Fatal("same-batch preview overbooked last slot")
	}
	if p.matchImportSlot("new", "global", id, nil, true, 0) || p.matchImportSlot("new", "cn", "absent", nil, true, 0) || p.matchImportSlot("new", "cn", id, map[string]bool{}, true, 0) || p.matchImportSlot("blocked", "cn", id, nil, true, 0) {
		t.Fatal("accepted ineligible slot")
	}
	if !p.matchImportSlot("new", "cn", id, nil, true, 0) || p.bindngs["new"].SlotID != id {
		t.Fatal("binding missing")
	}
	if p.matchImportSlot("seed", "cn", id, nil, true, 0) || p.matchImportSlot("third", "cn", id, nil, true, 0) || len(p.slots) != 1 || len(p.bindngs) != 2 {
		t.Fatal("binding overwritten or over capacity")
	}
}
