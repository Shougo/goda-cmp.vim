package cmp

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"go.ymotongpoo.com/pbt"
)

// dupRunner has a source of each "dup" option, named after it.
func dupRunner() *runner {
	opts := map[string]SourceOption{}
	for _, dup := range []string{"ignore", "keep", "force"} {
		opts[dup] = SourceOption{Dup: dup}
	}
	return &runner{cfg: Config{SourceOptions: opts}}
}

// simpleDedupe is what dedupe does, an item at a time.
func simpleDedupe(items []Item) []Item {
	out := []Item{}
	for _, it := range items {
		same := func(o Item) bool { return o.Word == it.Word }
		switch {
		case it.Word == "":
			continue
		case it.Source == "keep":
			it.Dup = 1
		case it.Source == "force":
			out = slices.DeleteFunc(out, same)
		case slices.ContainsFunc(out, same):
			continue
		}
		out = append(out, it)
	}
	return out
}

func TestPBTDedupe(t *testing.T) {
	// Few words, so that most are there several times.
	item := pbt.Bind(pbt.SampledFrom([]string{"", "a", "b", "c", "d"}), func(word string) pbt.Gen[Item] {
		return pbt.Map(pbt.SampledFrom([]string{"ignore", "keep", "force"}), func(source string) Item {
			return Item{Word: word, Source: source}
		})
	})
	gen := pbt.SliceOfN(item, 0, 20)
	r := dupRunner()
	pbt.Check(t, func(t *pbt.T) {
		items := gen.Draw(t, "items")
		for i := range items {
			items[i].Info = fmt.Sprint(i) // which one it is
		}
		given := slices.Clone(items)
		got, want := r.dedupe(items), simpleDedupe(items)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("dedupe(%+v)\n= %+v,\nwant %+v", items, got, want)
		}
		if !reflect.DeepEqual(items, given) {
			t.Fatalf("the items given were changed: %+v, were %+v", items, given)
		}
	})
}

// BenchmarkDedupe is of a list whose second half has the words of the first.
func BenchmarkDedupe(b *testing.B) {
	r := dupRunner()
	for _, dup := range []string{"ignore", "keep", "force"} {
		for _, n := range []int{500, 2000} {
			items := make([]Item, n)
			for i := range items {
				items[i] = Item{Word: fmt.Sprintf("word%d", i%(n/2)), Source: dup}
			}
			b.Run(fmt.Sprintf("%s/%d", dup, n), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					r.dedupe(items)
				}
			})
		}
	}
}
