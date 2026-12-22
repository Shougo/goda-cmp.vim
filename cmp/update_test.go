package cmp

import (
	"sync"
	"testing"
)

// A gathering reads what cached gave it without a lock, while
// goda_cmp#update_items() replaces it: what it has does not change (also
// checked by go test -race).
func TestUpdateItemsWhileGathering(t *testing.T) {
	e := &engine{prev: map[string]*prevResult{
		"\x00s": {items: []Item{{Word: "old"}}, incomplete: true},
	}}
	p := e.cached("\x00s", &Context{}, 0, 0)
	if p == nil {
		t.Fatal("not cached")
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		if !e.updateItems("s", []Item{{Word: "new"}}) {
			t.Error("not updated")
		}
	})
	if len(p.items) != 1 || p.items[0].Word != "old" || !p.incomplete {
		t.Errorf("changed while updated: %+v", *p)
	}
	wg.Wait()
	if p.items[0].Word != "old" || !p.incomplete {
		t.Errorf("changed by the update: %+v", *p)
	}
	if p := e.cached("\x00s", &Context{}, 0, 0); p == nil || len(p.items) != 1 || p.items[0].Word != "new" || p.incomplete {
		t.Errorf("after the update: %+v", p)
	}
}
