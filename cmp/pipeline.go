package cmp

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Shougo/goda.vim/sdk"
)

// slot is what one source contributed so far.
type slot struct {
	name  string
	start int
	items []Item
	done  bool // the source returned (or failed); later emits are ignored
}

// showFunc receives the merged result. final is false while stream sources
// are still working; pending names them.
type showFunc func(items []Item, start int, final bool, pending []string) error

type runner struct {
	e       *engine
	h       sdk.Host
	c       *Context
	cfg     Config
	al      aliases
	timeout time.Duration

	// The sources of the request, resolved (aliases, params), and the key
	// of each (see lookup).
	srcs map[string]Source
	keys map[string]string

	// hide closes the popup; hideStale calls it at most once, and only when
	// this request has shown nothing yet (hideTimeout).
	hide     func()
	hideOnce sync.Once
	shown    atomic.Bool

	mu    sync.Mutex
	slots []slot
	kick  chan struct{}
}

// run gathers, filters and merges, calling show as results arrive. Without a
// StreamSource among the enabled sources show is called once, when every
// source has answered, exactly like a plain gather. With one, it is called
// whenever something new is there, at most every PartialInterval.
func (e *engine) run(ctx context.Context, h sdk.Host, c *Context, cfg Config, al aliases, hide func(), show showFunc) error {
	r := &runner{
		e: e, h: h, c: c, cfg: cfg, al: al, timeout: cfg.timeout(),
		srcs:  map[string]Source{},
		keys:  map[string]string{},
		hide:  hide,
		slots: make([]slot, len(cfg.Sources)),
		kick:  make(chan struct{}, 1),
	}
	// kick: nil (never ready) without a StreamSource, which alone kicks.
	kick := r.kick
	if !r.makeSources() {
		kick = nil
	}
	allDone := r.start(ctx)
	interval := time.Duration(deref(cfg.PartialInterval, 50)) * time.Millisecond
	for {
		select {
		case <-kick:
		case <-allDone:
		case <-ctx.Done():
			return nil
		}
		final := closed(allDone)
		if ctx.Err() != nil {
			return nil // superseded
		}
		if err := r.showMerged(show, final); err != nil {
			return err
		}
		if final {
			return nil
		}
		select {
		case <-time.After(interval):
		case <-allDone:
		case <-ctx.Done():
			return nil
		}
	}
}

// makeSources makes the sources of the slots (an error is logged, and the
// source left out): whether one of them is a StreamSource.
func (r *runner) makeSources() (stream bool) {
	for i, name := range r.cfg.Sources {
		r.slots[i].name = name
		src, key, err := r.e.source(r.cfg, r.al, name)
		if err != nil {
			log.Printf("cmp: %v", err)
			continue
		}
		r.srcs[name], r.keys[name] = src, key
		if _, ok := src.(StreamSource); ok {
			stream = true
		}
	}
	return stream
}

// start gathers each source in its own goroutine: the channel is closed
// when all are done.
func (r *runner) start(ctx context.Context) <-chan struct{} {
	var wg sync.WaitGroup
	for i := range r.cfg.Sources {
		wg.Go(func() {
			r.gatherOne(ctx, i)
		})
	}
	allDone := make(chan struct{})
	go func() { wg.Wait(); close(allDone) }()
	return allDone
}

// closed is whether ch is closed (it is never sent to).
func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// showMerged shows what the sources have, merged: when there is something,
// or for the final list (empty: to hide).
func (r *runner) showMerged(show showFunc, final bool) error {
	items, start, pending := r.merge()
	if len(items) == 0 && !final {
		return nil
	}
	if len(items) > 0 {
		r.shown.Store(true)
	}
	return show(items, start, final, pending)
}

// hideStale closes the popup of an earlier request when a source is slow
// (hideTimeout), unless this request already shows something.
func (r *runner) hideStale() {
	if r.hide == nil || r.shown.Load() {
		return
	}
	r.hideOnce.Do(r.hide)
}

// merge combines the slots. Sources may start at different columns;
// everything is moved to the leftmost one by prepending the text in between
// to the words. Items with an empty word are dropped, and duplicated words
// are handled as the "dup" option of their source says.
func (r *runner) merge() ([]Item, int, []string) {
	r.mu.Lock()
	slots := make([]slot, len(r.slots))
	copy(slots, r.slots)
	r.mu.Unlock()

	var pending []string
	minStart := -1
	for _, s := range slots {
		if !s.done {
			pending = append(pending, s.name)
		}
		if len(s.items) > 0 && (minStart < 0 || s.start < minStart) {
			minStart = s.start
		}
	}
	if minStart < 0 {
		return nil, 0, pending
	}
	var merged []Item
	for _, s := range slots {
		if len(s.items) == 0 {
			continue // its start means nothing (0 when it never answered)
		}
		prefix := r.c.Input[minStart:s.start]
		for _, it := range s.items {
			if prefix != "" {
				it.Word = prefix + it.Word
			}
			merged = append(merged, it)
		}
	}
	if len(r.cfg.PostFilters) > 0 {
		var err error
		merged, err = r.chain(context.Background(), r.c.Input[minStart:], merged, r.cfg.PostFilters, false, r.timeout)
		if err != nil {
			log.Printf("cmp: postFilters: %v", err)
		}
	}
	return r.dedupe(merged), minStart, pending
}

// dedupe applies the "dup" option of each item's source, as ddc.vim does.
func (r *runner) dedupe(items []Item) []Item {
	dups := map[string]string{}
	out := make([]Item, 0, len(items))
	seen := map[string]bool{}
	// forced: by word, where the last "force" item is in out. Those of the
	// word before it are dropped at the end, all at once.
	forced := map[string]int{}
	for _, it := range items {
		if it.Word == "" {
			continue
		}
		dup, ok := dups[it.Source]
		if !ok {
			dup = r.cfg.sourceOption(it.Source).Dup
			dups[it.Source] = dup
		}
		if seen[it.Word] {
			switch dup {
			case "force":
				forced[it.Word] = len(out)
			case "keep":
			default: // "ignore"
				continue
			}
		}
		if dup == "keep" {
			it.Dup = 1
		}
		seen[it.Word] = true
		out = append(out, it)
	}
	if len(forced) == 0 {
		return out
	}
	kept := out[:0]
	for i, it := range out {
		if i >= forced[it.Word] {
			kept = append(kept, it)
		}
	}
	return kept
}

func (r *runner) store(i int, start int, items []Item, done bool) {
	r.mu.Lock()
	s := &r.slots[i]
	if s.done {
		r.mu.Unlock()
		return
	}
	s.start, s.items, s.done = start, items, done
	r.mu.Unlock()
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

func (r *runner) finish(i int) { // mark done, keeping what was emitted
	r.mu.Lock()
	r.slots[i].done = true
	r.mu.Unlock()
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// truthy is Vim's notion of true for the result of an expression.
func truthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case int:
		return x != 0
	case int64:
		return x != 0
	case uint64:
		return x != 0
	case int8:
		return x != 0
	case float64:
		return x != 0
	case string:
		n, _ := strconv.Atoi(x)
		return n != 0
	}
	return false
}

// gathering is the gathering of one source of a request (slot i): what
// gatherOne finds out before asking the source, for the steps after.
type gathering struct {
	r    *runner
	i    int
	name string
	src  Source
	opt  SourceOption
	// sc is the context the source sees: its keyword pattern, and its
	// input without replaceSourceInputPattern.
	sc Context
	// lengthOK is whether the completed text is long enough (or
	// forceCompletionPattern matches).
	lengthOK func(complete string) bool
	// kw is where the completed text starts (the keyword, or what the
	// source says); positioned false: the source said nothing valid (nothing
	// to complete, but an incomplete result to retry). cacheKey and prev:
	// its cache.
	kw         int
	positioned bool
	cacheKey   string
	prev       *prevResult
	// sctx is the request with the timeout of the source.
	sctx    context.Context
	timeout time.Duration
	// at and cut: the match of replaceSourceInputPattern taken out of the
	// input of the source (cut 0: none).
	at, cut int
}

func (r *runner) gatherOne(ctx context.Context, i int) {
	name := r.slots[i].name
	defer r.finish(i)
	src := r.srcs[name]
	if src == nil {
		return // unknown, already logged
	}
	opt := r.cfg.sourceOption(name)
	g := &gathering{r: r, i: i, name: name, src: src, opt: opt, sc: *r.c,
		timeout: r.cfg.sourceTimeout(opt)}
	if !r.enabled(ctx, name, opt) || !g.keywordPattern() || !g.lengths() {
		return
	}
	g.position(ctx)
	gather, ok := g.checkCache()
	if !ok {
		return
	}

	var cancel context.CancelFunc
	g.sctx, cancel = context.WithTimeout(ctx, g.timeout)
	defer cancel()

	if !gather {
		if items, ok := g.process(Gathered{Start: g.prev.start, Items: g.prev.items}); ok {
			r.store(i, g.prev.start, items, true)
		}
		return
	}
	g.gatherNew(ctx)
}

// checkCache looks for what the source gathered before (prev), and
// decides whether to gather again. ok is false when there is nothing to
// gather nor to reuse: the input is not a keyword of the source, and
// nothing incomplete is to be retried.
func (g *gathering) checkCache() (gather, ok bool) {
	e, c, opt := g.r.e, g.r.c, g.opt
	g.cacheKey = g.r.keys[g.name] + "\x00" + g.name
	g.prev = e.cached(g.cacheKey, c, g.kw, deref(opt.CacheTimeout, 0))
	valid := g.positioned && g.lengthOK(c.Input[g.kw:])
	retry := g.prev != nil && g.prev.incomplete && valid
	if !valid && !retry {
		if deref(opt.CacheTimeout, 0) <= 0 && g.prev != nil {
			e.uncache(g.cacheKey)
		}
		return false, false
	}
	return g.prev == nil || retry || c.Manual || (g.volatile() && c.Event != "Update"), true
}

// gatherNew initializes the source if needed and gathers from it.
func (g *gathering) gatherNew(ctx context.Context) {
	if err := g.r.e.ensureInit(g.sctx, g.r.h, g.r.keys[g.name], g.src, g.timeout); err != nil {
		if ctx.Err() == nil {
			log.Printf("cmp: source %s: init: %v", g.name, err)
		}
		return
	}
	g.replaceInput()
	if ss, ok := g.src.(StreamSource); ok {
		g.gatherStream(ctx, ss)
	} else {
		g.gather(ctx)
	}
}

// enabled is whether the enabledIf of the source is true (no enabledIf:
// true).
func (r *runner) enabled(ctx context.Context, name string, opt SourceOption) bool {
	if opt.EnabledIf == "" {
		return true
	}
	v, err := r.h.Eval(ctx, opt.EnabledIf)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("cmp: source %s: enabledIf: %v", name, err)
		}
		return false
	}
	return truthy(v)
}

// keywordPattern gives the source its own keyword pattern, if any: false
// when the pattern is wrong.
func (g *gathering) keywordPattern() bool {
	p := g.opt.KeywordPattern
	if p == "" {
		return true
	}
	re, err := g.r.e.keyword(p)
	if err != nil {
		log.Printf("cmp: source %s: %v", g.name, err)
		return false
	}
	words, err := g.r.e.pattern(p)
	if err != nil {
		log.Printf("cmp: source %s: %v", g.name, err)
		return false
	}
	g.sc.keyword, g.sc.words, g.sc.pattern = re, words, p
	return true
}

// lengths sets lengthOK: the completed lengths, unless
// forceCompletionPattern matches (ddc.vim's rule). The word before the
// cursor decides whether the source is asked at all; what the source
// answers is checked again (process), against its own start. False when
// the pattern is wrong.
func (g *gathering) lengths() bool {
	opt, c := g.opt, g.r.c
	force := false
	if opt.ForceCompletionPattern != "" {
		re, err := g.r.e.keyword(opt.ForceCompletionPattern)
		if err != nil {
			log.Printf("cmp: source %s: %v", g.name, err)
			return false
		}
		force = re.MatchString(c.Input)
	}
	minLen, maxLen := deref(opt.MinAutoCompleteLength, 1), deref(opt.MaxAutoCompleteLength, 80)
	if c.Manual {
		minLen, maxLen = deref(opt.MinManualCompleteLength, 0), deref(opt.MaxManualCompleteLength, 80)
	}
	g.lengthOK = func(complete string) bool {
		n := utf8.RuneCountInString(complete)
		return force || (n >= minLen && (maxLen <= 0 || n <= maxLen))
	}
	return true
}

// position sets kw: where the completed text starts, the keyword or what
// the source says (CompletePositioner); positioned false when the source
// says nothing valid (kw the keyword then).
func (g *gathering) position(ctx context.Context) {
	g.kw, g.positioned = g.sc.KeywordStart(), true
	cp, ok := g.src.(CompletePositioner)
	if !ok {
		return
	}
	pos, err := sdk.Guard(ctx, func() (int, error) { return cp.CompletePosition(ctx, g.r.h, &g.sc), nil })
	if err != nil || pos < 0 || pos > len(g.r.c.Input) {
		if err != nil && ctx.Err() == nil {
			log.Printf("cmp: source %s: completePosition: %v", g.name, err)
		}
		g.positioned = false
		return
	}
	g.kw = pos
}

// volatile is whether the source is volatile for this input
// (isVolatile, and volatilePattern if any).
func (g *gathering) volatile() bool {
	volatile := deref(g.opt.IsVolatile, false)
	if volatile && g.opt.VolatilePattern != "" {
		re, err := g.r.e.keyword(g.opt.VolatilePattern)
		if err != nil {
			log.Printf("cmp: source %s: volatilePattern: %v", g.name, err)
		}
		volatile = re != nil && re.MatchString(g.r.c.Input)
	}
	return volatile
}

// replaceInput applies replaceSourceInputPattern: the source sees the
// input without the first match; mapStart maps its start back.
func (g *gathering) replaceInput() {
	p := g.opt.ReplaceSourceInputPattern
	if p == "" {
		return
	}
	re, err := g.r.e.pattern(p)
	if err != nil {
		log.Printf("cmp: source %s: replaceSourceInputPattern: %v", g.name, err)
	}
	if re == nil {
		return
	}
	if loc := re.FindStringIndex(g.sc.Input); loc != nil && loc[1] > loc[0] {
		g.at, g.cut = loc[0], loc[1]-loc[0]
		g.sc.Input = g.sc.Input[:loc[0]] + g.sc.Input[loc[1]:]
	}
}

// mapStart is the start of what the source gathered in the real input.
func (g *gathering) mapStart(gd Gathered) Gathered {
	if g.cut > 0 && gd.Start > g.at {
		gd.Start += g.cut
	}
	return gd
}

// remember caches what the source gathered.
func (g *gathering) remember(gd Gathered) {
	c := g.r.c
	g.r.e.cache(g.cacheKey, &prevResult{
		bufnr: c.Bufnr, lnum: c.Lnum, mode: c.Mode + c.CmdType, kwStart: g.kw,
		start: gd.Start, prefix: c.Input[:min(gd.Start, len(c.Input))],
		items: slices.Clone(gd.Items), incomplete: gd.Incomplete, at: time.Now(),
	})
}

// process turns what the source returned into the items of its slot: ok
// false when there is nothing to store.
func (g *gathering) process(gd Gathered) ([]Item, bool) {
	c := g.r.c
	if gd.Start < 0 || gd.Start > len(c.Input) {
		log.Printf("cmp: source %s: start %d is outside the input", g.name, gd.Start)
		return nil, false
	}
	complete := c.Input[gd.Start:]
	if !g.lengthOK(complete) {
		return nil, true
	}
	items, err := g.r.filterItems(g.sctx, g.name, g.opt, complete, gd.Items, g.timeout)
	if err != nil {
		log.Printf("cmp: source %s: %v", g.name, err)
		return nil, false
	}
	return items, true
}

// hideAfter is the hideTimeout of the source.
func (g *gathering) hideAfter() time.Duration {
	return time.Duration(deref(g.opt.HideTimeout, 200)) * time.Millisecond
}

// gatherStream gathers from a StreamSource: what it emits is stored as it
// comes, and the last cached.
func (g *gathering) gatherStream(ctx context.Context, ss StreamSource) {
	r := g.r
	var timer *time.Timer
	if hideAfter := g.hideAfter(); hideAfter > 0 {
		timer = time.AfterFunc(hideAfter, r.hideStale)
		defer timer.Stop()
	}
	var last Gathered
	got := false
	_, err := sdk.Guard(g.sctx, func() (struct{}, error) {
		return struct{}{}, ss.GatherStream(g.sctx, r.h, &g.sc, func(gd Gathered) error {
			if err := g.sctx.Err(); err != nil {
				return err
			}
			if timer != nil {
				timer.Stop()
			}
			gd = g.mapStart(gd)
			last, got = gd, true
			if items, ok := g.process(gd); ok {
				r.store(g.i, gd.Start, items, false)
			}
			return nil
		})
	})
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("cmp: source %s: %v", g.name, err)
		}
		return // what was emitted stays
	}
	if got && ctx.Err() == nil {
		g.remember(last)
	}
}

// gather gathers from a Source: left out of the request when it does not
// answer within hideTimeout.
func (g *gathering) gather(ctx context.Context) {
	r := g.r
	type result struct {
		g   Gathered
		err error
	}
	ch := make(chan result, 1)
	go func() {
		gd, err := sdk.Guard(g.sctx, func() (Gathered, error) { return g.src.Gather(g.sctx, r.h, &g.sc) })
		ch <- result{gd, err}
	}()
	var res result
	if hideAfter := g.hideAfter(); hideAfter > 0 {
		t := time.NewTimer(hideAfter)
		select {
		case res = <-ch:
			t.Stop()
		case <-t.C:
			// Too slow: the popup is hidden and the source left out of this
			// request, as in ddc.vim.
			r.hideStale()
			if ctx.Err() == nil {
				log.Printf("cmp: source %s: no answer within hideTimeout (%v)", g.name, hideAfter)
			}
			return
		}
	} else {
		res = <-ch
	}
	if res.err != nil {
		if ctx.Err() == nil { // a superseded request is not worth a log line
			log.Printf("cmp: source %s: %v", g.name, res.err)
		}
		return
	}
	gd := g.mapStart(res.g)
	if ctx.Err() == nil {
		g.remember(gd)
	}
	if items, ok := g.process(gd); ok {
		r.store(g.i, gd.Start, items, true)
	}
}

// filterItems runs what a source gathered through its filters: the keyword
// lengths, the matchers (on matcherKey), the sorters, maxItems and the
// converters. raw is not modified.
func (r *runner) filterItems(ctx context.Context, name string, opt SourceOption, complete string, raw []Item, timeout time.Duration) ([]Item, error) {
	items := sourceItems(name, opt, raw)
	fs := r.filters(ctx, name, opt, complete, items)
	ignoreCase := deref(opt.IgnoreCase, false)
	items, err := r.match(ctx, complete, items, fs.Matchers, opt.MatcherKey, ignoreCase, timeout)
	if err != nil {
		return nil, err
	}
	// The cap applies after sorting, so the best candidates survive.
	if items, err = r.chain(ctx, complete, items, fs.Sorters, ignoreCase, timeout); err != nil {
		return nil, err
	}
	if m := deref(opt.MaxItems, 0); m > 0 && len(items) > m {
		items = items[:m]
	}
	return r.chain(ctx, complete, items, fs.Converters, ignoreCase, timeout)
}

// sourceItems is the items of raw of the keyword lengths of the source,
// with its name and its mark (when they have no menu). raw is not
// modified.
func sourceItems(name string, opt SourceOption, raw []Item) []Item {
	minKw, maxKw := deref(opt.MinKeywordLength, 0), deref(opt.MaxKeywordLength, 0)
	items := make([]Item, 0, len(raw))
	for _, it := range raw {
		if minKw > 0 || maxKw > 0 {
			n := utf8.RuneCountInString(it.Word)
			if (minKw > 0 && n < minKw) || (maxKw > 0 && n > maxKw) {
				continue
			}
		}
		it.Source = name
		if it.Menu == "" {
			it.Menu = opt.Mark
		}
		items = append(items, it)
	}
	return items
}

// filters is the filters of the source: those of its options, or those
// dynamicFilters gives (each kind it gives).
func (r *runner) filters(ctx context.Context, name string, opt SourceOption, complete string, items []Item) Filters {
	fs := Filters{Matchers: opt.Matchers, Sorters: opt.Sorters, Converters: opt.Converters}
	if opt.DynamicFilters == nil {
		return fs
	}
	d, err := sdk.Guard(ctx, func() (Filters, error) {
		return opt.DynamicFilters(ctx, r.h, DynamicFiltersArgs{Context: r.c, Source: name, Complete: complete, Items: slices.Clone(items)})
	})
	if err != nil {
		log.Printf("cmp: source %s: dynamicFilters: %v", name, err)
		return fs
	}
	if d.Matchers != nil {
		fs.Matchers = d.Matchers
	}
	if d.Sorters != nil {
		fs.Sorters = d.Sorters
	}
	if d.Converters != nil {
		fs.Converters = d.Converters
	}
	return fs
}

// match runs the matchers. With a matcherKey, they see the attribute as
// FilterText; each item remembers its own through Ref, which the engine
// sets only later.
func (r *runner) match(ctx context.Context, complete string, items []Item, matchers []string, key string, ignoreCase bool, timeout time.Duration) ([]Item, error) {
	if key == "" {
		return r.chain(ctx, complete, items, matchers, ignoreCase, timeout)
	}
	saved := make([]string, len(items))
	for k := range items {
		saved[k] = items[k].FilterText
		items[k].FilterText = attribute(items[k], key)
		items[k].Ref = strconv.Itoa(k)
	}
	items, err := r.chain(ctx, complete, items, matchers, ignoreCase, timeout)
	if err != nil {
		return nil, err
	}
	for k := range items {
		if n, err := strconv.Atoi(items[k].Ref); err == nil && n < len(saved) {
			items[k].FilterText = saved[n]
		}
		items[k].Ref = ""
	}
	return items, nil
}

// attribute is the value of a complete-item attribute (matcherKey).
func attribute(it Item, key string) string {
	switch key {
	case "abbr":
		return it.Abbr
	case "menu":
		return it.Menu
	case "kind":
		return it.Kind
	case "info":
		return it.Info
	}
	return it.Word
}

// chain applies filters in order. A failing filter aborts the chain with its
// error.
func (r *runner) chain(ctx context.Context, complete string, items []Item, names []string, ignoreCase bool, timeout time.Duration) ([]Item, error) {
	for _, n := range names {
		if len(items) == 0 {
			return items, nil
		}
		f, err := r.e.filter(r.cfg, r.al, n)
		if err != nil {
			return items, err
		}
		fctx, cancel := context.WithTimeout(ctx, timeout)
		out, err := sdk.Guard(fctx, func() ([]Item, error) {
			return f.Filter(fctx, FilterInput{Context: r.c, Complete: complete, Items: items, Host: r.h, IgnoreCase: ignoreCase})
		})
		cancel()
		if err != nil {
			return items, fmt.Errorf("filter %s: %w", n, err)
		}
		items = out
	}
	return items, nil
}

// prevResult is what a source gathered, kept for the next keystrokes. It is
// not changed once it is in engine.prev: a gathering reads the one cached gave
// it without a lock.
type prevResult struct {
	bufnr, lnum int
	mode        string // Mode and CmdType
	kwStart     int    // the keyword start it was gathered for
	start       int    // Gathered.Start
	prefix      string // Input[:start] then
	items       []Item
	incomplete  bool
	at          time.Time
}

// cached returns the kept result of a source when it is still good for c:
// the same buffer, line and mode, the same keyword start, and the text before
// the start unchanged. Results that are not are forgotten.
func (e *engine) cached(key string, c *Context, kw int, cacheTimeout int) *prevResult {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	p := e.prev[key]
	if p == nil {
		return nil
	}
	ok := p.bufnr == c.Bufnr && p.lnum == c.Lnum && p.mode == c.Mode+c.CmdType &&
		p.kwStart == kw && p.start <= len(c.Input) && c.Input[:p.start] == p.prefix
	if ok && cacheTimeout > 0 && time.Since(p.at) > time.Duration(cacheTimeout)*time.Second {
		ok = false
	}
	if !ok {
		delete(e.prev, key)
		return nil
	}
	return p
}

func (e *engine) cache(key string, p *prevResult) {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	e.prev[key] = p
}

func (e *engine) uncache(key string) {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	delete(e.prev, key)
}

// updateItems replaces the kept items of the source name (every set of
// params of it), as ddc#update_items() does. It reports whether there were
// any.
func (e *engine) updateItems(name string, items []Item) bool {
	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()
	found := false
	for k, p := range e.prev {
		if k == name || (len(k) > len(name) && k[len(k)-len(name)-1:] == "\x00"+name) {
			np := *p
			np.items, np.incomplete = slices.Clone(items), false
			e.prev[k] = &np
			found = true
		}
	}
	return found
}
