// Command config is a user's goda-cmp configuration: an ordinary Go program.
// Build it with :call goda#rebuild('cmp') (or go build) and goda-cmp.vim runs the result.
//
// It is the counterpart of a ddc.ts: extensions are imported (and so type
// checked and completed by your editor), and configured with PatchGlobal and
// PatchFiletype.
package main

import (
	"github.com/Shougo/goda-cmp-ext/ext/filter/convertertruncateabbr"
	"github.com/Shougo/goda-cmp-ext/ext/filter/matcherhead"
	"github.com/Shougo/goda-cmp-ext/ext/filter/sorterlength"
	"github.com/Shougo/goda-cmp-ext/ext/source/around"
	"github.com/Shougo/goda-cmp-ui-native.vim/ext/ui/native"
	"github.com/Shougo/goda-cmp-ui-pum.vim/ext/ui/pum"
	"github.com/Shougo/goda-cmp.vim/cmp"
)

func main() {
	b := cmp.New()

	// Extensions: anything implementing cmp.Source / cmp.Filter / cmp.UI,
	// from this repository or from your own modules. Nothing is built in:
	// even the popup is an extension, chosen with Config.UI.
	b.AddUI(native.New())
	b.AddUI(pum.New()) // needs pum.vim when it is chosen
	b.AddSource(around.New(around.Params{MinLength: 2}))
	b.AddFilter(matcherhead.New(matcherhead.Params{}))
	b.AddFilter(sorterlength.New())
	b.AddFilter(convertertruncateabbr.New(convertertruncateabbr.Params{MaxWidth: 40}))

	configure(b)
	b.Main()
}
