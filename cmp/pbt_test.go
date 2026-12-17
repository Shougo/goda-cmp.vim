package cmp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/Shougo/goda-cmp.vim/cmp"
	"github.com/Shougo/goda-cmp.vim/cmp/cmptest"
	"github.com/Shougo/goda.vim/host/vim"
	"github.com/Shougo/goda.vim/sdk"
	"go.ymotongpoo.com/pbt"
)

// fullwidth is the full-width forms (ＡＢＣ, ！) and the ideographic space.
var fullwidth = &unicode.RangeTable{R16: []unicode.Range16{
	{Lo: 0x3000, Hi: 0x3000, Stride: 1},
	{Lo: 0xff01, Hi: 0xff60, Stride: 1},
}}

// text is a word of a candidate: mostly ASCII from a small alphabet (so
// that words share their heads), Japanese, full-width forms and the rest of
// Unicode.
func text() pbt.Gen[string] {
	return pbt.StringOfN(pbt.Frequency(
		pbt.W(6, pbt.SampledFrom([]rune("aAbB_1"))),
		pbt.W(3, pbt.SampledFrom([]rune("あいアイ日本ーｱ"))),
		pbt.W(2, pbt.RuneIn(unicode.Hiragana, unicode.Katakana, unicode.Han)),
		pbt.W(2, pbt.RuneIn(fullwidth)),
		pbt.W(1, pbt.Rune()),
	), 0, 8)
}

// completion is a source's words and what is typed: often the head of a
// word.
type completion struct {
	Words []string
	Typed string
}

var completionGen = pbt.Bind(pbt.SliceOfN(text(), 0, 40), func(words []string) pbt.Gen[completion] {
	typed := text()
	if len(words) > 0 {
		head := pbt.Bind(pbt.SampledFrom(words), func(w string) pbt.Gen[string] {
			r := []rune(w)
			return pbt.Map(pbt.IntRange(0, len(r)), func(n int) string { return string(r[:n]) })
		})
		typed = pbt.Frequency(pbt.W(3, head), pbt.W(1, text()))
	}
	return pbt.Map(typed, func(s string) completion { return completion{words, s} })
})

// showItems runs one completion with the source "s" of c.Words, the matcher
// "head", the sorter "length" and maxItems, and returns what the UI was
// given (nil when it was not shown).
func showItems(t *pbt.T, c completion, maxItems int) []cmp.Item {
	t.Helper()
	b := newBuilder()
	b.AddSource(fakeSource{name: "s", items: c.Words})
	b.AddFilter(cmptest.NewHead())
	b.AddFilter(lengthSorter{})
	b.PatchGlobal(cmp.Config{
		Sources: []string{"s"},
		SourceOptions: map[string]cmp.SourceOption{"_": {
			Matchers: []string{"head"}, Sorters: []string{"length"}, MaxItems: new(maxItems),
		}},
	})
	p, err := b.Plugin()
	if err != nil {
		t.Fatal(err)
	}
	h := uiHost(c.Typed)
	var items []cmp.Item
	h.Funcs["goda_cmp_testui#insert#show"] = func(args ...any) (any, error) {
		items = args[0].(map[string]any)["items"].([]cmp.Item)
		return nil, nil
	}
	if _, err := p.Handlers()["complete"](context.Background(), h, []any{ctxMap(1, c.Typed, "")}); err != nil {
		t.Fatalf("complete: %v", err)
	}
	cmptest.Wait(p)
	return items
}

// What the engine shows is words of the source (but the empty one), each
// once, no more than maxItems, and the same input shows the same list.
func TestPBTCompleteItems(t *testing.T) {
	pbt.Check(t, func(t *pbt.T) {
		c := completionGen.Draw(t, "completion")
		maxItems := pbt.IntRange(1, 20).Draw(t, "maxItems")
		items := showItems(t, c, maxItems)
		t.Classify(len(items) > 0, "shown")
		t.Classify(len(items) == maxItems, "capped")
		t.Classify(strings.ContainsFunc(c.Typed, func(r rune) bool { return r > unicode.MaxASCII }), "non-ASCII typed")
		if len(items) > maxItems {
			t.Fatalf("%d items shown, maxItems %d", len(items), maxItems)
		}
		seen := map[string]bool{}
		for _, it := range items {
			if it.Word == "" || !slices.Contains(c.Words, it.Word) {
				t.Fatalf("%q is not a word of the source %q", it.Word, c.Words)
			}
			if seen[it.Word] {
				t.Fatalf("%q is shown twice: %q", it.Word, wordsOf(items))
			}
			seen[it.Word] = true
		}
		if again := showItems(t, c, maxItems); !reflect.DeepEqual(wordsOf(again), wordsOf(items)) {
			t.Fatalf("another list for the same input:\n first %q\nsecond %q", wordsOf(items), wordsOf(again))
		}
	})
}

func wordsOf(items []cmp.Item) []string {
	w := make([]string, len(items))
	for i, it := range items {
		w[i] = it.Word
	}
	return w
}

// wire is it as the editor sees it: the fields without JSON names stay in
// the plugin.
func wire(it cmp.Item) cmp.Item {
	it.FilterText, it.SortText, it.UserData, it.Source = "", "", nil, ""
	return it
}

// The items a UI hands to the editor come back as they were sent (but the
// fields that stay in the plugin), through the channel of Vim. The path of
// Neovim (msgpack) is checked in goda.vim, whose codec is internal.
func TestPBTItemsWire(t *testing.T) {
	itemGen := pbt.Make[cmp.Item](
		pbt.WithType(text()),
		pbt.WithField[cmp.Item]("UserData", pbt.Just[any](nil)),
	)
	pbt.Check(t, func(t *pbt.T) {
		items := pbt.SliceOfN(itemGen, 1, 10).Draw(t, "items")
		table := map[string]sdk.Handler{
			"t.items": func(context.Context, sdk.Host, []any) (any, error) { return items, nil },
		}
		var out bytes.Buffer
		in := strings.NewReader(`[1, ["t.items"]]` + "\n")
		if err := vim.ServeIO(context.Background(), in, &out, table, func(string, ...any) {}); err != nil {
			t.Fatalf("vim.ServeIO: %v", err)
		}
		var msg []json.RawMessage
		var env struct{ Result []cmp.Item }
		if err := json.Unmarshal(out.Bytes(), &msg); err != nil || len(msg) != 2 {
			t.Fatalf("answer %q: %v", out.String(), err)
		}
		if err := json.Unmarshal(msg[1], &env); err != nil {
			t.Fatalf("answer %q: %v", out.String(), err)
		}
		want := make([]cmp.Item, len(items))
		for i, it := range items {
			want[i] = wire(it)
		}
		if !reflect.DeepEqual(env.Result, want) {
			t.Fatalf("answer %s:\n got %#v\nwant %#v", msg[1], env.Result, want)
		}
	})
}
