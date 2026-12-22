package cmp_test

import (
	"context"
	"testing"

	"github.com/Shougo/goda-cmp.vim/cmp"
	"github.com/Shougo/goda-cmp.vim/cmp/cmptest"
)

// The items of a list go to the UI only: goda_cmp#_items() is told of the
// list, and "items" gives its items, also when a newer list is shown.
func TestItems(t *testing.T) {
	b := newBuilder()
	b.AddSource(fakeSource{name: "a", items: []string{"x1", "x2"}})
	b.PatchGlobal(cmp.Config{Sources: []string{"a"}})
	h := uiHost()
	p, err := b.Plugin()
	if err != nil {
		t.Fatal(err)
	}
	// complete returns what goda_cmp#_items() was told last.
	complete := func(seq int64) map[string]any {
		t.Helper()
		if _, err := p.Handlers()["complete"](context.Background(), h, []any{ctxMap(seq, "x", "")}); err != nil {
			t.Fatal(err)
		}
		cmptest.Wait(p)
		var told map[string]any
		for _, c := range h.Calls() {
			if c.Fn == "goda_cmp#_items" {
				told = c.Args[0].(map[string]any)
			}
		}
		if told == nil {
			t.Fatal("goda_cmp#_items() was not called")
		}
		return told
	}
	first := complete(1)
	second := complete(2)
	for _, told := range []map[string]any{first, second} {
		if _, ok := told["items"]; ok {
			t.Errorf("the items were sent: %v", told)
		}
		got, err := p.Handlers()["items"](context.Background(), h, []any{told["ref"]})
		if err != nil {
			t.Fatal(err)
		}
		items, _ := got.([]cmp.Item)
		if len(items) != 2 || items[0].Word != "x1" || items[1].Word != "x2" || items[0].Ref != told["ref"] {
			t.Errorf("items(%v) = %+v", told["ref"], got)
		}
	}
	if first["ref"] == second["ref"] {
		t.Errorf("two lists have the reference %v", first["ref"])
	}
	if _, err := p.Handlers()["items"](context.Background(), h, []any{"99:0"}); err == nil {
		t.Error("items of a list that was never shown: no error")
	}
}
