package cmp_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode"

	"github.com/Shougo/goda-cmp.vim/cmp"
	"github.com/Shougo/goda-cmp.vim/cmp/cmptest"
	"github.com/Shougo/goda.vim/sdk"
	"go.ymotongpoo.com/pbt"
)

// menuUI is a UI that remembers what it was asked to show. It is no
// cmp.Visibler: "visible" answers what the engine knows.
type menuUI struct {
	mu    sync.Mutex
	shown []cmp.Item // nil until Show
	shows int
	hides int
}

func (*menuUI) Name() string { return "menu" }

func (u *menuUI) Show(_ context.Context, _ sdk.Host, r cmp.ShowRequest) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.shown = slices.Clone(r.Items)
	u.shows++
	return nil
}

func (u *menuUI) Hide(context.Context, sdk.Host) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.hides++
	return nil
}

// take returns what was shown since the last take (nil: nothing).
func (u *menuUI) take() []cmp.Item {
	u.mu.Lock()
	defer u.mu.Unlock()
	s := u.shown
	u.shown = nil
	return s
}

// doneSource offers its words and remembers the word accepted last.
type doneSource struct {
	words []string
	mu    *sync.Mutex
	done  *string
}

func (doneSource) Name() string { return "s" }

func (s doneSource) Gather(_ context.Context, _ sdk.Host, c *cmp.Context) (cmp.Gathered, error) {
	items := make([]cmp.Item, len(s.words))
	for i, w := range s.words {
		items[i] = cmp.Item{Word: w}
	}
	return cmp.Gathered{Start: c.KeywordStart(), Items: items}, nil
}

func (s doneSource) OnCompleteDone(_ context.Context, _ sdk.Host, a cmp.DoneArgs) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	*s.done = a.Item.Word
	return nil
}

const (
	menuMaxItems = 5
	keepShown    = 16 // the lists the engine keeps for done and select
)

// expected is what the engine shows for input: the words whose head is the
// keyword typed (the case ignored unless one is typed in upper case, as
// cmptest.NewHead), the shorter first, at most menuMaxItems; none when
// nothing is typed (minAutoCompleteLength 1).
func expected(words []string, input string) []string {
	typed := input[cmp.KeywordStart(input):]
	if typed == "" {
		return nil
	}
	fold := !strings.ContainsFunc(typed, unicode.IsUpper)
	var out []string
	for _, w := range words {
		s, p := w, typed
		if fold {
			s, p = strings.ToLower(s), strings.ToLower(p)
		}
		if strings.HasPrefix(s, p) {
			out = append(out, w)
		}
	}
	slices.SortStableFunc(out, func(a, b string) int { return len(a) - len(b) })
	if len(out) > menuMaxItems {
		out = out[:menuMaxItems]
	}
	return out
}

// menu is the model: what the test believes the engine holds.
type menu struct {
	visible bool
	last    []string         // the list shown last (show shows it again)
	lastID  int              // its id, the first part of the refs of its items
	lists   map[int][]string // the lists done and select still know, by id
	nextID  int              // the id of the list shown next
}

func (m menu) String() string {
	return fmt.Sprintf("visible=%v last=%d:%q kept=%v", m.visible, m.lastID, m.last, slices.Sorted(maps.Keys(m.lists)))
}

func ref(id, i int) string { return fmt.Sprintf("%d:%d", id, i) }

func wordsAndRefs(items []cmp.Item) ([]string, []string) {
	ws, rs := make([]string, len(items)), make([]string, len(items))
	for i, it := range items {
		ws[i], rs[i] = it.Word, it.Ref
	}
	return ws, rs
}

// The menu through the handlers of the engine: complete opens it (or closes
// it when nothing matches), select moves in it, done accepts an item, hide
// cancels, show opens the last list again, and visible says whether it is
// open. A reference stays valid for the keepShown lists shown last, whether
// the menu is open or not.
func TestPBTMenu(t *testing.T) {
	pbt.Check(t, func(t *pbt.T) {
		words := pbt.SliceOfNDistinct(pbt.StringOfN(pbt.Frequency(
			pbt.W(6, pbt.SampledFrom([]rune("aAbB_1"))),
			pbt.W(3, pbt.SampledFrom([]rune("あいアイ日本ーｱ"))),
			pbt.W(1, pbt.RuneIn(fullwidth)),
		), 1, 6), 1, 12, func(s string) string { return s }).Draw(t, "words")

		// The system: an engine, its UI and the word accepted last.
		var mu sync.Mutex
		var done string
		ui := &menuUI{}
		b := cmp.New().AddUI(ui).
			AddSource(doneSource{words: words, mu: &mu, done: &done}).
			AddFilter(cmptest.NewHead()).
			AddFilter(lengthSorter{}).
			PatchGlobal(cmp.Config{
				UI:      "menu",
				Sources: []string{"s"},
				SourceOptions: map[string]cmp.SourceOption{"_": {
					Matchers: []string{"head"}, Sorters: []string{"length"}, MaxItems: new(menuMaxItems),
				}},
			})
		p, err := b.Plugin()
		if err != nil {
			t.Fatal(err)
		}
		hs := p.Handlers()
		h := cmptest.Lines()
		ctx := context.Background()
		seq := int64(0)
		call := func(name string, params ...any) (any, error) {
			res, err := hs[name](ctx, h, params)
			cmptest.Wait(p)
			return res, err
		}
		accepted := func() string {
			mu.Lock()
			defer mu.Unlock()
			w := done
			done = ""
			return w
		}

		var m menu
		init := func() { m = menu{lists: map[int][]string{}, nextID: 1} }

		inputs := pbt.Frequency(
			pbt.W(3, pbt.Bind(pbt.SampledFrom(words), func(w string) pbt.Gen[string] {
				r := []rune(w)
				return pbt.Map(pbt.IntRange(1, len(r)), func(n int) string { return string(r[:n]) })
			})),
			pbt.W(1, text()),
		)
		complete := pbt.Map(inputs, func(input string) pbt.Command {
			want := expected(words, input)
			return pbt.Command{
				Name: "complete", Args: []any{input},
				Run: func(pbt.Env) any {
					seq++
					ui.take()
					if _, err := call("complete", map[string]any{
						"seq": seq, "tick": int64(1), "bufnr": int64(1), "lnum": int64(1),
						"col": int64(len(input) + 1), "input": input, "filetype": "",
					}); err != nil {
						return err
					}
					return ui.take()
				},
				Next: func(pbt.Var) {
					if len(want) == 0 {
						m.visible, m.last = false, nil
						return
					}
					m.visible, m.last, m.lastID = true, want, m.nextID
					m.lists[m.nextID] = want
					delete(m.lists, m.nextID-keepShown)
					m.nextID++
				},
				Post: func(_ pbt.Env, got any) error {
					if err, ok := got.(error); ok {
						return err
					}
					ws, rs := wordsAndRefs(got.([]cmp.Item))
					if !slices.Equal(ws, want) {
						return fmt.Errorf("shown %q, want %q", ws, want)
					}
					for i, r := range rs {
						if r != ref(m.nextID, i) {
							return fmt.Errorf("refs %q, want %q first", rs, ref(m.nextID, 0))
						}
					}
					return nil
				},
			}
		})

		// pick is a ref of a list the engine keeps, or one it forgot.
		type pick struct {
			id, i int
			word  string // "" when forgotten
		}
		pickGen := func() pbt.Gen[pick] {
			var kept []pick
			for _, id := range slices.Sorted(maps.Keys(m.lists)) {
				for i, w := range m.lists[id] {
					kept = append(kept, pick{id, i, w})
				}
			}
			forgotten := pbt.Map(pbt.IntRange(0, 3), func(n int) pick {
				id := m.nextID - keepShown - 1 - n // evicted, or never shown
				if id <= 0 {
					id = m.nextID + n
				}
				return pick{id, 0, ""}
			})
			if len(kept) == 0 {
				return forgotten
			}
			current := forgotten
			if m.visible {
				current = pbt.Map(pbt.IntRange(0, len(m.last)-1), func(i int) pick { return pick{m.lastID, i, m.last[i]} })
			}
			return pbt.Frequency(pbt.W(4, current), pbt.W(2, pbt.SampledFrom(kept)), pbt.W(1, forgotten))
		}
		// still says whether pk is as it was drawn: shrinking removes
		// commands before it.
		still := func(pk pick) func() bool {
			return func() bool {
				l, ok := m.lists[pk.id]
				if pk.word == "" {
					return !ok
				}
				return pk.i < len(l) && l[pk.i] == pk.word
			}
		}
		checkRef := func(pk pick, err error) error {
			if pk.word == "" {
				if err == nil {
					return fmt.Errorf("%s was accepted, but the engine forgot it", ref(pk.id, pk.i))
				}
				return nil
			}
			return err
		}
		selectItem := func() pbt.CommandGen {
			return pbt.Map(pickGen(), func(pk pick) pbt.Command {
				return pbt.Command{
					Name: "select", Args: []any{ref(pk.id, pk.i)},
					Pre: still(pk),
					Run: func(pbt.Env) any {
						_, err := call("select", ref(pk.id, pk.i))
						return err
					},
					Post: func(_ pbt.Env, got any) error {
						err, _ := got.(error)
						return checkRef(pk, err)
					},
				}
			})
		}
		accept := func() pbt.CommandGen {
			return pbt.Map(pickGen(), func(pk pick) pbt.Command {
				return pbt.Command{
					Name: "done", Args: []any{ref(pk.id, pk.i)},
					Pre: still(pk),
					Run: func(pbt.Env) any {
						accepted()
						_, err := call("done", ref(pk.id, pk.i))
						return [2]any{err, accepted()}
					},
					Next: func(pbt.Var) {
						if pk.word != "" {
							m.visible = false
						}
					},
					Post: func(_ pbt.Env, got any) error {
						r := got.([2]any)
						err, _ := r[0].(error)
						if err := checkRef(pk, err); err != nil {
							return err
						}
						if w := r[1].(string); w != pk.word {
							return fmt.Errorf("the source was told %q was accepted, want %q", w, pk.word)
						}
						return nil
					},
				}
			})
		}
		hide := pbt.Just(pbt.Command{
			Name: "hide",
			Run: func(pbt.Env) any {
				_, err := call("hide")
				return err
			},
			Next: func(pbt.Var) { m.visible, m.last = false, nil },
			Post: func(_ pbt.Env, got any) error {
				err, _ := got.(error)
				return err
			},
		})
		show := pbt.Just(pbt.Command{
			Name: "show",
			Run: func(pbt.Env) any {
				ui.take()
				if _, err := call("show", "menu"); err != nil {
					return err
				}
				return ui.take()
			},
			Next: func(pbt.Var) {
				if len(m.last) > 0 {
					m.visible = true
				}
			},
			Post: func(_ pbt.Env, got any) error {
				if err, ok := got.(error); ok {
					return err
				}
				ws, rs := wordsAndRefs(got.([]cmp.Item))
				if len(m.last) == 0 {
					if len(ws) > 0 {
						return fmt.Errorf("shown %q with no list", ws)
					}
					return nil
				}
				if !slices.Equal(ws, m.last) || len(rs) == 0 || rs[0] != ref(m.lastID, 0) {
					return fmt.Errorf("shown %q (%q), want %q of %d", ws, rs, m.last, m.lastID)
				}
				return nil
			},
		})
		visible := pbt.Just(pbt.Command{
			Name: "visible",
			Run: func(pbt.Env) any {
				v, err := call("visible")
				if err != nil {
					return err
				}
				return v
			},
			Post: func(_ pbt.Env, got any) error {
				if got != m.visible {
					return fmt.Errorf("visible = %v, want %v", got, m.visible)
				}
				return nil
			},
		})

		commands := func() pbt.CommandGen {
			return pbt.Frequency(
				pbt.W(4, complete),
				pbt.W(3, selectItem()),
				pbt.W(2, accept()),
				pbt.W(1, hide),
				pbt.W(1, show),
				pbt.W(2, visible),
			)
		}
		prog := pbt.Commands(init, commands, pbt.Length(1, 60), pbt.ModelState(func() any { return m.String() })).Draw(t, "cmds")
		prog.RunSequential(t)
	})
}
