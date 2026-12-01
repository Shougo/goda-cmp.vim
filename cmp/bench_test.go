package cmp_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/Shougo/goda-cmp.vim/cmp"
	"github.com/Shougo/goda-cmp.vim/cmp/cmptest"
)

// BenchmarkComplete is what a key typed in insert mode does: a source of
// n items gathered, matched by their head and sorted by their length (the
// test filters: real ones are in goda-cmp-ext), and shown. "plain" has no
// filters: the work of the engine alone.
func BenchmarkComplete(b *testing.B) {
	for _, filters := range []bool{true, false} {
		for _, n := range []int{100, 1000, 10000} {
			name := fmt.Sprintf("filters/%d", n)
			if !filters {
				name = fmt.Sprintf("plain/%d", n)
			}
			b.Run(name, func(b *testing.B) {
				benchComplete(b, n, filters)
			})
		}
	}
}

func benchComplete(b *testing.B, n int, filters bool) {
	words := make([]string, n)
	for i := range words {
		words[i] = fmt.Sprintf("fooBar%dBaz%d", i%97, i)
	}
	bld := newBuilder()
	bld.AddSource(fakeSource{name: "many", items: words})
	option := cmp.SourceOption{}
	if filters {
		bld.AddFilter(cmptest.NewHead())
		bld.AddFilter(lengthSorter{})
		option = cmp.SourceOption{Matchers: []string{"head"}, Sorters: []string{"length"}}
	}
	bld.PatchGlobal(cmp.Config{
		Sources:       []string{"many"},
		SourceOptions: map[string]cmp.SourceOption{"_": option},
	})
	p, err := bld.Plugin()
	if err != nil {
		b.Fatal(err)
	}
	complete := p.Handlers()["complete"]
	h := uiHost("fo")
	seq := int64(0)
	b.ReportAllocs()
	for b.Loop() {
		seq++
		if _, err := complete(context.Background(), h, []any{ctxMap(seq, "fo", "go")}); err != nil {
			b.Fatal(err)
		}
		cmptest.Wait(p)
	}
}
