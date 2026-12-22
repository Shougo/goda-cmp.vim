package cmp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Shougo/goda.vim/sdk"
)

// PluginName is the name the Vim side addresses: goda#request('cmp', ...).
const PluginName = "cmp"

type engine struct {
	b *Builder

	mu       sync.Mutex
	latest   int64
	cancel   context.CancelFunc
	keywords map[string]*keywordEntry

	inits     map[string]*initState
	ev        *events
	nextShow  int64
	shows     map[int64]*shown
	showOrder []int64
	inst      instances // extensions made by WithParams

	// What the sources gathered, by source (see prevResult).
	cacheMu sync.Mutex
	prev    map[string]*prevResult

	// visible is what the engine knows of the popup: shown by the last
	// request and not hidden since. last is the list shown last, for
	// goda_cmp#map#complete(). manual is set while a list from
	// goda_cmp#complete() is open: typing on narrows it as a manual
	// completion with the same sources and UI (as in ddc.vim).
	visible bool
	last    *lastList
	manual  *manualState
	// shownUI is the UI that showed the last list. When DynamicUI picks
	// another one, it is hidden first, as in ddc.vim.
	shownUI UI

	// gathering counts the completions gathering after their notification
	// was handled (complete).
	gathering sync.WaitGroup

	// selectCancel cancels the resolving of the item selected last
	// (selectItem), under mu. selecting counts the items resolving after
	// their notification was handled.
	selectCancel context.CancelFunc
	selecting    sync.WaitGroup
}

// Wait waits for what the engine does after a request returned: the
// completions gathering after "complete", and the items resolving after
// "select". For tests (cmptest.Wait): not part of sdk.Plugin.
func (e *engine) Wait() {
	e.gathering.Wait()
	e.selecting.Wait()
}

type lastList struct {
	c     *Context
	col   int
	items []Item
	cfg   Config
	al    aliases
}

type manualState struct {
	bufnr   int
	mode    string
	input   string
	sources []string
	ui      string
}

// initState tracks the Init of one source.
type initState struct {
	done chan struct{}
	err  error
}

// shown is a list a UI displayed, kept so that an item the user picks can be
// found again (Item.Ref is "<show id>:<index>").
type shown struct {
	c       *Context
	items   []Item
	timeout time.Duration
	ui      UI                // the UI that showed the list
	srcs    map[string]Source // the sources of the items, by name
	preview map[string]bool   // the preview option of each
}

// How many shown lists are kept. Streaming makes several per request.
const keepShown = 16

type keywordEntry struct {
	re  *regexp.Regexp
	err error
}

func newEngine(b *Builder) *engine {
	e := &engine{
		b:        b,
		keywords: map[string]*keywordEntry{},
		inits:    map[string]*initState{},
		shows:    map[int64]*shown{},
		prev:     map[string]*prevResult{},
	}
	e.ev = newEvents(e)
	return e
}

// source, filter and uiFor find an extension by the name a configuration
// uses: an added one or an alias, with the parameters the configuration
// gives that name.
func (e *engine) source(cfg Config, al aliases, name string) (Source, string, error) {
	return lookup(&e.inst, "source", e.b.sources, al.Source, name, cfg.SourceParams[name])
}

func (e *engine) filter(cfg Config, al aliases, name string) (Filter, error) {
	f, _, err := lookup(&e.inst, "filter", e.b.filters, al.Filter, name, cfg.FilterParams[name])
	return f, err
}

func (e *engine) uiFor(cfg Config, al aliases, name string) (UI, error) {
	u, _, err := lookup(&e.inst, "ui", e.b.uis, al.UI, name, cfg.UIParams[name])
	return u, err
}

func (e *engine) Name() string { return PluginName }

// ScriptVersion is the version of the Vim script (autoload/goda_cmp.vim) this
// binary goes with (sdk.ScriptVersioner): goda.vim refuses a binary of
// another one and says to build it again. An update builds the binary again
// anyway (goda#outdated() of goda.vim), so bump it with s:version there only
// when an older binary would go wrong without saying so: a request or a
// function of the Vim script whose arguments or results changed, or a
// function removed. A new method needs no bump: an older binary says
// "unknown method".
const ScriptVersion = 3

func (e *engine) ScriptVersion() int { return ScriptVersion }

func (e *engine) Handlers() map[string]sdk.Handler {
	return map[string]sdk.Handler{
		// complete(context): run the pipeline and show the result. Meant to
		// be sent as a notification; newer requests cancel older ones. The
		// context carries the run-time patches under "patches", and may
		// carry "options" (a patch for this request only, from
		// goda_cmp#complete()), "hide" (close the popup first),
		// "backspace" (close the popup instead, see below) and "update"
		// ({name, items}: goda_cmp#update_items()).
		"complete": e.complete,
		// hide(filetype, patches): close the popup.
		"hide": e.hide,
		// options(filetype, patches) -> {ui, autoComplete, delay, ...}:
		// what the Vim side needs to know before it asks.
		"options": e.options,
		// current(filetype, patches) -> the configuration in effect.
		"current": e.current,
		// visible(filetype, patches) -> whether the popup is open.
		"visible": e.visibleHandler,
		// show(ui, filetype, patches): show the last list again with the
		// UI ui (goda_cmp#map#complete()).
		"show": e.showLast,
		// items(ref) -> the items of the list that the item of this
		// user_data is in, for the goda_cmp#map#*() functions that need
		// them: goda_cmp#_items() is told of a list without its items.
		"items": e.itemsHandler,
		// done(ref): the user accepted the item the UI showed with this
		// user_data; calls the source's OnCompleteDone. Meant as a
		// notification.
		"done": e.done,
		// resolve(ref) -> item: asks the source to complete the item
		// (Info, ...). Returns the item in complete-items form.
		"resolve": e.resolve,
		// select(ref): the user moved to this item; resolves it and tells
		// the Vim side through goda_cmp#_resolved. Meant as a notification.
		"select": e.selectItem,
		// preview(ref) -> previewer: what the source's Previewer shows for
		// the item ({"kind": "empty"} when it has none), in ddc.vim's
		// previewer format. See goda_cmp#get_previewer().
		"preview": e.preview,
		// events() -> [{event, filetypes}]: the autocmd events the sources
		// want (see EventHandler), for the Vim side to listen to.
		"events": e.eventsHandler,
		// event(ev): one autocmd event of a buffer, numbered by the Vim
		// side. Meant as a notification.
		"event": e.event,
		// status() -> "" or the configuration error. A binary built from
		// an invalid configuration still starts and answers this, so that
		// the Vim side can show the error (see Builder.Main).
		"status": func(context.Context, sdk.Host, []any) (any, error) { return "", nil },
		// validate(config, scope): checks a patch the Vim side is about
		// to store, of the scope "global", "filetype" or "buffer".
		"validate": e.validate,
		// sources() -> sorted names, for diagnostics.
		"sources": func(context.Context, sdk.Host, []any) (any, error) {
			names := make([]string, 0, len(e.b.sources))
			for n := range e.b.sources {
				names = append(names, n)
			}
			sort.Strings(names)
			return names, nil
		},
	}
}

// The keys of the context dictionary that are not Context fields.
var requestKeys = []string{"patches", "options", "hide", "backspace", "update"}

func (e *engine) complete(ctx context.Context, h sdk.Host, params []any) (any, error) {
	raw, c, rt, err := decodeComplete(params)
	if err != nil {
		return nil, err
	}
	if u, ok := raw["update"].(map[string]any); ok {
		if updated, err := e.update(u); err != nil || !updated {
			return nil, err // nothing to update: no completion either
		}
	}
	al := e.b.aliases
	// asked is a request of goda_cmp#complete() itself: requestConfig
	// makes c.Manual also typing on in its list (continueManual).
	asked := c.Manual
	cfg := e.requestConfig(ctx, h, &c, rt)
	if !c.Manual && c.Event != "Update" && !autoCompletes(&c, cfg) {
		return nil, nil
	}

	ui, err := e.uiFor(cfg, al, cfg.UI)
	if err != nil {
		return nil, err
	}
	// A change the UI made itself (selecting an item inserts it) is not
	// typing: the UI says so (Skipper), as in ddc.vim. That holds for a
	// backspace too: the item inserted may be one character shorter, and
	// in the list of a manual completion, which the item goes on.
	backspace, _ := raw["backspace"].(bool)
	if (!asked || backspace) && skips(ctx, h, ui, &c, cfg) {
		return nil, nil
	}
	// A backspace closes the popup instead of completing again
	// (BackspaceCompletion is off).
	if backspace {
		return nil, e.hideUI(ctx, h, ui)
	}

	ctx, cancel := context.WithCancel(ctx)
	// Cancelled when this returns, unless the gathering goes on (below).
	gathering := false
	defer func() {
		if !gathering {
			cancel()
		}
	}()
	if !e.begin(c.Seq, cancel) {
		return nil, nil
	}

	// Nothing to complete (a command-line type without sources, input()
	// for instance): nothing to show either, whatever the UI.
	if len(cfg.Sources) == 0 {
		return nil, nil
	}
	if err := e.checkSources(cfg, al, ui, c.Mode); err != nil {
		return nil, err
	}

	// The sources are waited for after the notification is handled:
	// goda.vim handles the notifications of the editor one after the other,
	// and a request after the ones before it, so those after this one would
	// wait for the sources. A newer complete or hide cancels ctx (above).
	gathering = true
	e.gathering.Go(func() {
		defer cancel()
		if err := e.gather(ctx, h, &c, cfg, al, ui, raw); err != nil {
			log.Printf("cmp: complete: %v", err)
		}
	})
	return nil, nil
}

// decodeComplete decodes the context dictionary of a complete: the
// dictionary, its Context (the keys not of requestKeys), and its patches
// and options.
func decodeComplete(params []any) (map[string]any, Context, patches, error) {
	var raw map[string]any
	var c Context
	if err := sdk.DecodeArgs(params, &raw); err != nil {
		return nil, c, patches{}, fmt.Errorf("cmp.complete needs a context dictionary: %w", err)
	}
	plain := make(map[string]any, len(raw))
	for k, v := range raw {
		if !slices.Contains(requestKeys, k) {
			plain[k] = v
		}
	}
	if err := sdk.Decode(plain, &c); err != nil {
		return nil, c, patches{}, err
	}
	rt, err := decodePatches(raw["patches"])
	if err != nil {
		return nil, c, patches{}, err
	}
	if o, ok := raw["options"]; ok && o != nil {
		if rt.Manual, err = decodeConfig(o); err != nil {
			return nil, c, patches{}, fmt.Errorf("options: %w", err)
		}
	}
	return raw, c, rt, nil
}

// update replaces the items of the source of {"name", "items"} in the
// list shown (goda_cmp#update_items()): false when it is not there.
func (e *engine) update(u map[string]any) (bool, error) {
	name, _ := u["name"].(string)
	var items []Item
	if err := sdk.Decode(u["items"], &items); err != nil {
		return false, fmt.Errorf("update: %w", err)
	}
	for i := range items {
		items[i].Ref = ""
	}
	return e.updateItems(name, items), nil
}

// requestConfig is the configuration of the request c: that of its
// filetype and patches, dynamicConfig, the sources of the command line,
// dynamicSources, and a manual completion going on (c.Manual set then).
func (e *engine) requestConfig(ctx context.Context, h sdk.Host, c *Context, rt patches) Config {
	cfg := e.b.resolve(c.Filetype, rt)
	if cfg.DynamicConfig != nil {
		patch, err := sdk.Guard(ctx, func() (Config, error) {
			return cfg.DynamicConfig(ctx, h, DynamicConfigArgs{Context: c})
		})
		if err != nil {
			log.Printf("cmp: dynamicConfig: %v", err)
		} else {
			cfg = merge(cfg, patch)
		}
	}

	// The command line has its own sources.
	if c.Mode == "c" {
		cfg.Sources = cfg.CmdlineSources[c.CmdType]
	}
	if cfg.DynamicSources != nil {
		names, err := sdk.Guard(ctx, func() ([]string, error) {
			return cfg.DynamicSources(ctx, h, DynamicSourcesArgs{Context: c, Sources: cfg.Sources})
		})
		if err != nil {
			log.Printf("cmp: dynamicSources: %v", err)
		} else if names != nil {
			cfg.Sources = names
		}
	}
	// Typing on in a list of goda_cmp#complete() narrows it as a manual
	// completion with the same sources and UI.
	if !c.Manual && c.Event != "Update" {
		if m := e.continueManual(c, cfg); m != nil {
			cfg.Sources, cfg.UI = m.sources, m.ui
			c.Manual = true
		}
	}
	return cfg
}

// autoCompletes is whether an automatic completion is on for the event
// of c (autoComplete, autoCompleteEvents).
func autoCompletes(c *Context, cfg Config) bool {
	if !deref(cfg.AutoComplete, true) {
		return false
	}
	return c.Event == "" || slices.Contains(cfg.AutoCompleteEvents, c.Event)
}

// skips is whether the UI says the change is its own (Skipper).
func skips(ctx context.Context, h sdk.Host, ui UI, c *Context, cfg Config) bool {
	sk, ok := ui.(Skipper)
	if !ok {
		return false
	}
	sctx, cancel := context.WithTimeout(ctx, cfg.timeout())
	defer cancel()
	skip, err := sdk.Guard(sctx, func() (bool, error) { return sk.SkipCompletion(sctx, h, c) })
	if err != nil {
		log.Printf("cmp: ui %s: skipCompletion: %v", ui.Name(), err)
		return false
	}
	return skip
}

// begin makes the request seq the latest, with cancel to cancel it (and
// the one before cancelled): false when a newer one came already.
func (e *engine) begin(seq int64, cancel context.CancelFunc) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if seq < e.latest {
		return false
	}
	e.latest = seq
	if e.cancel != nil {
		e.cancel()
	}
	e.cancel = cancel
	// The item selected is of the list before.
	e.cancelSelect()
	return true
}

// checkSources is an error when the UI cannot show candidates in the mode
// (ModesUI; no mode is insert mode, an older Vim side), or a source of cfg
// cannot be made.
func (e *engine) checkSources(cfg Config, al aliases, ui UI, mode string) error {
	if mode == "" {
		mode = "i"
	}
	if !slices.Contains(uiModes(ui), mode) {
		return fmt.Errorf("ui %q cannot show candidates %s", cfg.UI, modeName(mode))
	}
	for _, s := range cfg.Sources {
		if _, _, err := e.source(cfg, al, s); err != nil {
			return err
		}
	}
	return nil
}

// logHide logs the error of hiding u, but not when its context was canceled:
// a newer request took its place (it hides or shows the UI itself).
func logHide(u UI, err error) {
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("cmp: ui %s: hide: %v", u.Name(), err)
	}
}

// gather gathers the candidates of the sources of a complete and shows them.
func (e *engine) gather(ctx context.Context, h sdk.Host, c *Context, cfg Config, al aliases, ui UI, raw map[string]any) error {
	g := &showing{e: e, ctx: ctx, h: h, c: c, cfg: cfg, al: al, ui: ui}
	if b, _ := raw["hide"].(bool); b {
		g.hide(ui)
	}
	g.srcs, g.previews = e.listSources(cfg, al)
	if err := e.run(ctx, h, c, cfg, al, func() { g.hide(ui) }, g.show); err != nil {
		return err
	}
	return g.keepManual()
}

// showing is the showing of the lists of a gather: each list the sources
// give, as they give them.
type showing struct {
	e   *engine
	ctx context.Context
	h   sdk.Host
	c   *Context
	cfg Config
	al  aliases
	// ui: the UI configured (dynamicUi may choose another for a list).
	ui UI
	// srcs and previews: what done, resolve and preview need of the
	// sources of a list.
	srcs     map[string]Source
	previews map[string]bool
	// shown: the number of items of the list shown last.
	shown int
}

// listSources is the sources of cfg that can be made, and whether each
// previews.
func (e *engine) listSources(cfg Config, al aliases) (map[string]Source, map[string]bool) {
	srcs := map[string]Source{}
	previews := map[string]bool{}
	for _, name := range cfg.Sources {
		if s, _, err := e.source(cfg, al, name); err == nil {
			srcs[name] = s
			previews[name] = deref(cfg.sourceOption(name).Preview, true)
		}
	}
	return srcs, previews
}

func (g *showing) hide(u UI) {
	logHide(u, u.Hide(g.ctx, g.h))
	g.e.setVisible(false)
}

// show shows a list of the items (none: hides the UI).
func (g *showing) show(items []Item, start int, final bool, pending []string) error {
	u, ok, err := g.uiFor(items)
	if !ok || err != nil {
		return err
	}
	prev, ok := g.swapShown(u, len(items) > 0)
	if !ok {
		return nil
	}
	g.shown = len(items)
	if len(items) == 0 {
		g.e.setLast(nil)
		g.e.notifyItems(g.ctx, g.h, g.c, 0, "", nil)
		g.hide(u)
	}
	if prev != nil && prev.Name() != u.Name() {
		logHide(prev, prev.Hide(g.ctx, g.h))
	}
	if len(items) == 0 {
		return nil
	}
	items = g.e.remember(g.c, g.cfg.timeout(), u, items, g.srcs, g.previews)
	g.e.setLast(&lastList{c: g.c, col: start + 1, items: items, cfg: g.cfg, al: g.al})
	g.e.notifyItems(g.ctx, g.h, g.c, start+1, items[0].Ref, g.cfg.Sources)
	if err := u.Show(g.ctx, g.h, ShowRequest{Context: g.c, Col: start + 1, Items: items, Final: final, Pending: pending}); err != nil {
		log.Printf("cmp: ui %s: %v", u.Name(), err)
		return err
	}
	g.e.setVisible(true)
	return nil
}

// uiFor is the UI to show items with: the one dynamicUi chooses, or the
// one configured. ok is false when the request was superseded meanwhile:
// not the configured UI instead.
func (g *showing) uiFor(items []Item) (_ UI, ok bool, _ error) {
	if len(items) == 0 || g.cfg.DynamicUI == nil {
		return g.ui, true, nil
	}
	name, err := sdk.Guard(g.ctx, func() (string, error) {
		return g.cfg.DynamicUI(g.ctx, g.h, DynamicUIArgs{Context: g.c, Items: items})
	})
	if g.ctx.Err() != nil {
		return nil, false, nil
	}
	if err != nil {
		log.Printf("cmp: dynamicUi: %v", err)
		return g.ui, true, nil
	}
	if name == "" {
		return g.ui, true, nil
	}
	u, err := g.e.uiFor(g.cfg, g.al, name)
	if err != nil {
		return nil, false, err
	}
	return u, true, nil
}

// swapShown records u as the UI shown (none without items), and returns
// the one shown before. The UI shown is changed only by the latest
// request: a newer one cancels ctx under e.mu before it shows anything, so
// a superseded request cannot record its UI after the newer one did (the
// UI the newer one shows would then never be hidden). ok is false for a
// superseded request.
func (g *showing) swapShown(u UI, items bool) (prev UI, ok bool) {
	e := g.e
	e.mu.Lock()
	defer e.mu.Unlock()
	if g.ctx.Err() != nil {
		return nil, false
	}
	prev = e.shownUI
	e.shownUI = nil
	if items {
		e.shownUI = u
	}
	return prev, true
}

// keepManual remembers a manual completion that showed items, for the
// keys typed on (continueManual), and forgets it otherwise. Under e.mu, as
// the newer complete cancels ctx and reads e.manual: a superseded one must
// not change it after that.
func (g *showing) keepManual() error {
	e, c, cfg := g.e, g.c, g.cfg
	e.mu.Lock()
	defer e.mu.Unlock()
	if g.ctx.Err() != nil {
		return nil // superseded
	}
	if c.Manual && g.shown > 0 {
		e.manual = &manualState{bufnr: c.Bufnr, mode: c.Mode, input: c.Input, sources: cfg.Sources, ui: cfg.UI}
	} else if c.Event != "Update" {
		e.manual = nil
	}
	return nil
}

// continueManual returns the manual completion that c continues, if any:
// the list of goda_cmp#complete() is open, and c only adds to the word that
// was completed (ddc.vim's rule).
func (e *engine) continueManual(c *Context, cfg Config) *manualState {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.manual
	if m == nil || !e.visible || m.bufnr != c.Bufnr || m.mode != c.Mode {
		return nil
	}
	if c.Event != "" && !slices.Contains(cfg.AutoCompleteEvents, c.Event) {
		return nil
	}
	if !strings.HasPrefix(c.Input, m.input) || trimWord(c.Input) != trimWord(m.input) {
		return nil
	}
	return m
}

// trimWord removes the trailing non-blank characters.
func trimWord(s string) string {
	return strings.TrimRightFunc(s, func(r rune) bool { return !unicode.IsSpace(r) })
}

func (e *engine) setVisible(v bool) {
	e.mu.Lock()
	e.visible = v
	if !v {
		e.manual = nil
	}
	e.mu.Unlock()
}

func (e *engine) setLast(l *lastList) {
	e.mu.Lock()
	e.last = l
	e.mu.Unlock()
}

// notifyItems tells the core Vim script what is shown, for the
// goda_cmp#map#*() functions (its own script: no extension is called). ref
// is the reference of the first item, "" when nothing is shown. The items
// themselves are not sent: the UI gets them already, at every key, and the
// few functions that need them ask for them ("items").
func (e *engine) notifyItems(ctx context.Context, h sdk.Host, c *Context, col int, ref string, sources []string) {
	if sources == nil { // an empty list, not null
		sources = []string{}
	}
	if err := h.Notify(ctx, "goda_cmp#_items", map[string]any{
		"seq": c.Seq, "col": col, "ref": ref, "sources": sources,
	}); err != nil && ctx.Err() == nil {
		log.Printf("cmp: goda_cmp#_items: %v", err)
	}
}

// remember keeps the list for done/resolve and returns a copy whose items
// carry their reference.
func (e *engine) remember(c *Context, timeout time.Duration, ui UI, items []Item, srcs map[string]Source, previews map[string]bool) []Item {
	out := make([]Item, len(items))
	copy(out, items)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.nextShow++
	id := e.nextShow
	for i := range out {
		out[i].Ref = strconv.FormatInt(id, 10) + ":" + strconv.Itoa(i)
	}
	e.shows[id] = &shown{c: c, items: out, timeout: timeout, ui: ui, srcs: srcs, preview: previews}
	e.showOrder = append(e.showOrder, id)
	for len(e.showOrder) > keepShown {
		delete(e.shows, e.showOrder[0])
		e.showOrder = e.showOrder[1:]
	}
	return out
}

func (e *engine) lookup(params []any) (Item, *shown, error) {
	var ref string
	if err := sdk.DecodeArgs(params, &ref); err != nil {
		return Item{}, nil, fmt.Errorf("a reference is needed: %w", err)
	}
	idStr, idxStr, ok := strings.Cut(ref, ":")
	id, err1 := strconv.ParseInt(idStr, 10, 64)
	idx, err2 := strconv.Atoi(idxStr)
	if !ok || err1 != nil || err2 != nil {
		return Item{}, nil, fmt.Errorf("bad reference %q", ref)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	sh := e.shows[id]
	if sh == nil || idx < 0 || idx >= len(sh.items) {
		return Item{}, nil, fmt.Errorf("reference %q is no longer known", ref)
	}
	return sh.items[idx], sh, nil
}

func (e *engine) itemsHandler(_ context.Context, _ sdk.Host, params []any) (any, error) {
	_, sh, err := e.lookup(params)
	if err != nil {
		return nil, err
	}
	// A copy: resolving changes an item of the list.
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(sh.items), nil
}

// sourceOf is the source of an item of a shown list.
func (sh *shown) sourceOf(it Item) Source {
	if s, ok := sh.srcs[it.Source]; ok {
		return s
	}
	return nil
}

func (e *engine) done(ctx context.Context, h sdk.Host, params []any) (any, error) {
	it, sh, err := e.lookup(params)
	if err != nil {
		return nil, err
	}
	// The popup is closed by accepting.
	e.setVisible(false)
	d, ok := sh.sourceOf(it).(CompleteDoner)
	if !ok {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, sh.timeout)
	defer cancel()
	_, err = sdk.Guard(ctx, func() (struct{}, error) {
		return struct{}{}, d.OnCompleteDone(ctx, h, DoneArgs{Context: sh.c, Item: it})
	})
	if err != nil {
		log.Printf("cmp: source %s: onCompleteDone: %v", it.Source, err)
	}
	return nil, err
}

func (e *engine) resolveItem(ctx context.Context, h sdk.Host, params []any) (*Item, *shown, error) {
	it, sh, err := e.lookup(params)
	if err != nil {
		return nil, nil, err
	}
	out, err := e.resolveFound(ctx, h, it, sh)
	return out, sh, err
}

// resolveFound asks the source of it to resolve it (nil when it is not a
// Resolver), and keeps the result for a later done.
func (e *engine) resolveFound(ctx context.Context, h sdk.Host, it Item, sh *shown) (*Item, error) {
	r, ok := sh.sourceOf(it).(Resolver)
	if !ok {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, sh.timeout)
	defer cancel()
	out, err := sdk.Guard(ctx, func() (Item, error) {
		return r.Resolve(ctx, h, DoneArgs{Context: sh.c, Item: it})
	})
	if err != nil {
		// (Not when cancelled: a newer select cancels the one before, as
		// the user moves through the popup.)
		if !cancelled(ctx) {
			log.Printf("cmp: source %s: resolve: %v", it.Source, err)
		}
		return nil, err
	}
	out.Ref = it.Ref
	out.Source = it.Source
	// Keep the resolved item for a later done.
	e.mu.Lock()
	if id, idx, ok := splitRef(it.Ref); ok {
		if s := e.shows[id]; s != nil && idx < len(s.items) {
			s.items[idx] = out
		}
	}
	e.mu.Unlock()
	return &out, nil
}

func (e *engine) resolve(ctx context.Context, h sdk.Host, params []any) (any, error) {
	it, _, err := e.resolveItem(ctx, h, params)
	if err != nil || it == nil {
		return nil, err
	}
	return sdk.Generic(*it)
}

// selectItem resolves the item the user moved to and hands it to the UI
// that showed it (InfoUpdater), which knows how to show it.
//
// The item is resolved after the notification is handled, as complete
// gathers the sources: goda.vim handles the notifications of the editor one
// after the other, and a request after the ones before it, so those after
// this one would wait for the source (one resolve after another, as the user
// moves through the popup). Only the item the user is on matters: a newer
// select, a complete or a hide cancels the resolving of the one before. (The
// complete of inserting the selected item is skipped before it cancels.)
func (e *engine) selectItem(ctx context.Context, h sdk.Host, params []any) (any, error) {
	it, sh, err := e.lookup(params)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	e.mu.Lock()
	if e.selectCancel != nil {
		e.selectCancel()
	}
	e.selectCancel = cancel
	e.mu.Unlock()
	e.selecting.Go(func() {
		defer cancel()
		out, err := e.resolveFound(ctx, h, it, sh)
		if err != nil || out == nil || ctx.Err() != nil {
			return
		}
		u, ok := sh.ui.(InfoUpdater)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(ctx, sh.timeout)
		defer cancel()
		_, err = sdk.Guard(ctx, func() (struct{}, error) { return struct{}{}, u.UpdateInfo(ctx, h, *out) })
		if err != nil && !cancelled(ctx) {
			log.Printf("cmp: ui %s: updateInfo: %v", sh.ui.Name(), err)
		}
	})
	return nil, nil
}

// cancelled: ctx was cancelled (not timed out), so whatever failed was not
// wanted any more.
func cancelled(ctx context.Context) bool {
	return errors.Is(ctx.Err(), context.Canceled)
}

// cancelSelect cancels the resolving of the item selected last. Under e.mu.
func (e *engine) cancelSelect() {
	if e.selectCancel != nil {
		e.selectCancel()
		e.selectCancel = nil
	}
}

func (e *engine) preview(ctx context.Context, h sdk.Host, params []any) (any, error) {
	empty := map[string]any{"kind": PreviewEmpty}
	it, sh, err := e.lookup(params)
	if err != nil {
		return nil, err
	}
	if on, ok := sh.preview[it.Source]; ok && !on {
		return empty, nil
	}
	p, ok := sh.sourceOf(it).(Previewer)
	if !ok {
		return empty, nil
	}
	ctx, cancel := context.WithTimeout(ctx, sh.timeout)
	defer cancel()
	pv, err := sdk.Guard(ctx, func() (Preview, error) {
		return p.Preview(ctx, h, DoneArgs{Context: sh.c, Item: it})
	})
	if err != nil {
		log.Printf("cmp: source %s: preview: %v", it.Source, err)
		return nil, err
	}
	if pv.Kind == "" {
		pv.Kind = PreviewEmpty
	}
	return sdk.Generic(pv)
}

func splitRef(ref string) (int64, int, bool) {
	a, b, ok := strings.Cut(ref, ":")
	id, err1 := strconv.ParseInt(a, 10, 64)
	idx, err2 := strconv.Atoi(b)
	return id, idx, ok && err1 == nil && err2 == nil
}

// ensureInit runs the source's Init once per key (see lookup). The first
// request that needs it starts it; others wait for it. Init is not tied to a
// request, so a request that is superseded does not abort it.
func (e *engine) ensureInit(ctx context.Context, h sdk.Host, key string, src Source, timeout time.Duration) error {
	in, ok := src.(Initializer)
	if !ok {
		return nil
	}
	e.mu.Lock()
	st := e.inits[key]
	if st == nil {
		st = &initState{done: make(chan struct{})}
		e.inits[key] = st
		go func() {
			ictx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			_, err := sdk.Guard(ictx, func() (struct{}, error) { return struct{}{}, in.Init(ictx, h) })
			st.err = err
			close(st.done)
		}()
	}
	e.mu.Unlock()
	select {
	case <-st.done:
		return st.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close closes the sources that implement Closer: those made by WithParams
// first, then the added ones in the reverse order of their registration.
// goda.vim's host calls it (sdk.Closer) when the plugin stops.
func (e *engine) Close(ctx context.Context) error {
	e.mu.Lock()
	if e.cancel != nil {
		e.cancel()
	}
	e.cancelSelect()
	e.mu.Unlock()
	e.gathering.Wait()
	e.selecting.Wait()
	e.ev.close()
	var errs []string
	closeOne := func(what string, v any) {
		c, ok := v.(Closer)
		if !ok {
			return
		}
		if _, err := sdk.Guard(ctx, func() (struct{}, error) { return struct{}{}, c.Close(ctx) }); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", what, err))
		}
	}
	made := e.inst.all()
	for _, m := range slices.Backward(made) {
		if s, ok := m.(Source); ok {
			closeOne("source "+s.Name(), s)
		}
	}
	for _, name := range slices.Backward(e.b.sourceOrder) {
		closeOne("source "+name, e.b.sources[name])
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// scope reads the (filetype, patches) arguments that several handlers take,
// and resolves the configuration.
func (e *engine) scope(params []any) (Config, aliases, error) {
	var ft string
	var patches any
	if err := sdk.DecodeArgs(params, sdk.Optional(&ft), sdk.Optional(&patches)); err != nil {
		return Config{}, aliases{}, err
	}
	rt, err := decodePatches(patches)
	if err != nil {
		return Config{}, aliases{}, err
	}
	return e.b.resolve(ft, rt), e.b.aliases, nil
}

func (e *engine) hide(ctx context.Context, h sdk.Host, params []any) (any, error) {
	e.stop()
	cfg, al, err := e.scope(params)
	if err != nil {
		return nil, err
	}
	ui, err := e.uiFor(cfg, al, cfg.UI)
	if err != nil {
		return nil, err
	}
	e.hideShownUI(ctx, h, ui)
	return nil, ui.Hide(ctx, h)
}

// hideUI stops the completion and closes the popup of ui.
func (e *engine) hideUI(ctx context.Context, h sdk.Host, ui UI) error {
	e.stop()
	e.hideShownUI(ctx, h, ui)
	return ui.Hide(ctx, h)
}

// stop cancels the running completion and forgets the list shown.
func (e *engine) stop() {
	e.mu.Lock()
	if e.cancel != nil {
		e.cancel()
		e.cancel = nil
	}
	e.cancelSelect()
	e.mu.Unlock()
	e.setVisible(false)
	e.setLast(nil)
}

// hideShownUI hides the UI that showed the last list when it is not ui (a
// UI DynamicUI chose), and forgets it.
func (e *engine) hideShownUI(ctx context.Context, h sdk.Host, ui UI) {
	e.mu.Lock()
	prev := e.shownUI
	e.shownUI = nil
	e.mu.Unlock()
	if prev != nil && prev.Name() != ui.Name() {
		logHide(prev, prev.Hide(ctx, h))
	}
}

func (e *engine) options(_ context.Context, _ sdk.Host, params []any) (any, error) {
	cfg, _, err := e.scope(params)
	if err != nil {
		return nil, err
	}
	events := []any{}
	for _, ev := range cfg.AutoCompleteEvents {
		events = append(events, ev)
	}
	return map[string]any{
		"ui":                      cfg.UI,
		"autoComplete":            deref(cfg.AutoComplete, true),
		"delay":                   deref(cfg.AutoCompleteDelay, 0),
		"sources":                 cfg.Sources,
		"autoCompleteEvents":      events,
		"backspaceCompletion":     deref(cfg.BackspaceCompletion, false),
		"hideOnEvents":            deref(cfg.HideOnEvents, false),
		"specialBufferCompletion": deref(cfg.SpecialBufferCompletion, false),
		"contextFiletype":         cmpOr(cfg.ContextFiletype, "none"),
	}, nil
}

func (e *engine) current(_ context.Context, _ sdk.Host, params []any) (any, error) {
	cfg, _, err := e.scope(params)
	if err != nil {
		return nil, err
	}
	return sdk.Generic(cfg)
}

func (e *engine) visibleHandler(ctx context.Context, h sdk.Host, params []any) (any, error) {
	cfg, al, err := e.scope(params)
	if err != nil {
		return nil, err
	}
	if ui, err := e.uiFor(cfg, al, cfg.UI); err == nil {
		if v, ok := ui.(Visibler); ok {
			return sdk.Guard(ctx, func() (bool, error) { return v.Visible(ctx, h) })
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.visible, nil
}

// showLast shows the last list again with another UI (ddc#map#complete()).
func (e *engine) showLast(ctx context.Context, h sdk.Host, params []any) (any, error) {
	var name string
	if err := sdk.DecodeArgs(params, &name); err != nil {
		return nil, fmt.Errorf("cmp.show needs a ui name: %w", err)
	}
	e.mu.Lock()
	l := e.last
	e.mu.Unlock()
	if l == nil || len(l.items) == 0 {
		return nil, nil
	}
	ui, err := e.uiFor(l.cfg, l.al, name)
	if err != nil {
		return nil, err
	}
	// The UI that showed the list is hidden, as ddc.vim does.
	e.mu.Lock()
	prev := e.shownUI
	e.shownUI = ui
	e.mu.Unlock()
	if prev != nil && prev.Name() != ui.Name() {
		logHide(prev, prev.Hide(ctx, h))
	}
	if err := ui.Show(ctx, h, ShowRequest{Context: l.c, Col: l.col, Items: l.items, Final: true}); err != nil {
		return nil, err
	}
	e.mu.Lock()
	for _, sh := range e.shows {
		if len(sh.items) > 0 && len(l.items) > 0 && sh.items[0].Ref == l.items[0].Ref {
			sh.ui = ui
		}
	}
	e.mu.Unlock()
	e.setVisible(true)
	return nil, nil
}

func (e *engine) validate(_ context.Context, _ sdk.Host, params []any) (any, error) {
	var rawCfg any
	var scope string
	if err := sdk.DecodeArgs(params, &rawCfg, sdk.Optional(&scope)); err != nil {
		return nil, fmt.Errorf("cmp.validate needs a config dictionary: %w", err)
	}
	cfg, err := decodeConfig(rawCfg)
	if err != nil {
		return nil, err
	}
	filetype := scope == "filetype"
	if errs := e.b.checkConfig("config", cfg, e.b.aliases, filetype); len(errs) > 0 {
		return nil, fmt.Errorf("%s", joinErrs(errs))
	}
	return nil, nil
}

// keyword returns the compiled keywordPattern, compiling each pattern once.
func (e *engine) keyword(pattern string) (*regexp.Regexp, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if k, ok := e.keywords[pattern]; ok {
		return k.re, k.err
	}
	re, err := keywordRegexp(pattern)
	e.keywords[pattern] = &keywordEntry{re, err}
	return re, err
}

// pattern returns a compiled regular expression (not anchored), compiling
// each pattern once.
func (e *engine) pattern(pattern string) (*regexp.Regexp, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	key := "\x00" + pattern
	if k, ok := e.keywords[key]; ok {
		return k.re, k.err
	}
	re, err := regexp.Compile(pattern)
	e.keywords[key] = &keywordEntry{re, err}
	return re, err
}

func cmpOr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
