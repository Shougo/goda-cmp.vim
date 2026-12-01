package cmp

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"

	"github.com/Shougo/goda.vim/host"
	"github.com/Shougo/goda.vim/sdk"
)

// Builder collects extensions and configuration. It is what a user's config.go
// is written against:
//
//	b := cmp.New()
//	b.AddSource(around.New(around.Params{}))
//	b.AddFilter(matcherhead.New(matcherhead.Params{}))
//	b.PatchGlobal(cmp.Config{UI: "pum", Sources: []string{"around"}})
//	b.Main()
type Builder struct {
	sources map[string]Source
	// sourceOrder is the order of AddSource; Close runs in reverse.
	sourceOrder []string
	filters     map[string]Filter
	uis         map[string]UI

	// aliases are those of AddSourceAlias, AddFilterAlias and AddUIAlias.
	aliases aliases

	global Config
	ft     map[string]Config
	errs   []string
}

// New returns an empty Builder: sources, filters and UIs are all added by
// the configuration.
func New() *Builder {
	b := &Builder{
		sources: map[string]Source{},
		filters: map[string]Filter{},
		uis:     map[string]UI{},
		aliases: aliases{Source: map[string]string{}, Filter: map[string]string{}, UI: map[string]string{}},
		global:  defaultConfig(),
		ft:      map[string]Config{},
	}
	return b
}

func (b *Builder) fail(format string, args ...any) {
	b.errs = append(b.errs, fmt.Sprintf(format, args...))
}

// AddSource registers a source under its Name.
func (b *Builder) AddSource(s Source) *Builder {
	if _, dup := b.sources[s.Name()]; dup {
		b.fail("source %q registered twice", s.Name())
	}
	b.sources[s.Name()] = s
	b.sourceOrder = append(b.sourceOrder, s.Name())
	return b
}

// AddFilter registers a filter under its Name.
func (b *Builder) AddFilter(f Filter) *Builder {
	if _, dup := b.filters[f.Name()]; dup {
		b.fail("filter %q registered twice", f.Name())
	}
	b.filters[f.Name()] = f
	return b
}

// AddUI registers a UI under its Name.
func (b *Builder) AddUI(u UI) *Builder {
	if _, dup := b.uis[u.Name()]; dup {
		b.fail("ui %q registered twice", u.Name())
	}
	b.uis[u.Name()] = u
	return b
}

// AddSourceAlias names the source base also alias, as ddc#custom#alias():
// the alias has options and params of its own (sourceOptions and
// sourceParams under the alias), next to base:
//
//	b.AddSourceAlias("around_long", "around")
//	b.PatchGlobal(cmp.Config{
//		Sources:      []string{"around", "around_long"},
//		SourceParams: map[string]cmp.Params{"around_long": {"minLength": 10}},
//	})
func (b *Builder) AddSourceAlias(alias, base string) *Builder {
	b.addAlias(b.aliases.Source, "source", alias, base)
	return b
}

// AddFilterAlias names the filter base also alias, as AddSourceAlias.
func (b *Builder) AddFilterAlias(alias, base string) *Builder {
	b.addAlias(b.aliases.Filter, "filter", alias, base)
	return b
}

// AddUIAlias names the UI base also alias, as AddSourceAlias.
func (b *Builder) AddUIAlias(alias, base string) *Builder {
	b.addAlias(b.aliases.UI, "ui", alias, base)
	return b
}

func (b *Builder) addAlias(m map[string]string, kind, alias, base string) {
	if _, dup := m[alias]; dup {
		b.fail("%s alias %q made twice", kind, alias)
	}
	m[alias] = base
}

// PatchGlobal merges c into the configuration used for every filetype.
func (b *Builder) PatchGlobal(c Config) *Builder {
	b.global = merge(b.global, c)
	return b
}

// PatchFiletype merges c into the configuration of one filetype, on top of
// the global one. Call it again for the same filetype to patch further.
func (b *Builder) PatchFiletype(filetype string, c Config) *Builder {
	b.ft[filetype] = merge(b.ft[filetype], c)
	return b
}

// PatchFiletypes is PatchFiletype for several filetypes at once.
func (b *Builder) PatchFiletypes(filetypes []string, c Config) *Builder {
	for _, ft := range filetypes {
		b.PatchFiletype(ft, c)
	}
	return b
}

// resolve is the configuration for a filetype and the run-time patches: the
// Go settings and the Vim-side settings of each scope, from the widest scope
// (global) to the narrowest (buffer). A dotted filetype such as "cpp.doxygen"
// applies the patches of each part in order.
func (b *Builder) resolve(filetype string, rt patches) Config {
	cfg := merge(b.global, rt.Global)
	for part := range strings.SplitSeq(filetype, ".") {
		if p, ok := b.ft[part]; ok {
			cfg = merge(cfg, p)
		}
		if p, ok := rt.Filetype[part]; ok {
			cfg = merge(cfg, p)
		}
	}
	return merge(merge(cfg, rt.Buffer), rt.Manual)
}

// checkConfig lists the problems of one configuration: names that were never
// added (nor aliased), parameters the extension does not take, patterns that
// do not compile and values out of range. filetype is set for the
// configuration of a filetype.
func (b *Builder) checkConfig(where string, cfg Config, al aliases, filetype bool) []string {
	c := &configCheck{where: where, al: al,
		srcs: names(b.sources), filters: names(b.filters), uis: names(b.uis)}
	c.aliases()
	c.names(cfg)
	b.checkParams(c, cfg)
	c.contextFiletype(cfg, filetype)
	for name, o := range cfg.SourceOptions {
		c.sourceOption(name, o)
	}
	return c.errs
}

// configCheck is the check of one configuration (where): the names added,
// the aliases, and the problems found.
type configCheck struct {
	where              string
	al                 aliases
	srcs, filters, uis map[string]bool
	errs               []string
}

func (c *configCheck) add(format string, args ...any) {
	c.errs = append(c.errs, c.where+": "+fmt.Sprintf(format, args...))
}

// known is whether name is in reg, or an alias of one of it.
func known(reg map[string]bool, aliases map[string]string, name string) bool {
	if reg[name] {
		return true
	}
	base, ok := aliases[name]
	return ok && reg[base]
}

// aliases: the names aliased must have been added.
func (c *configCheck) aliases() {
	for alias, base := range c.al.Source {
		if !c.srcs[base] {
			c.add("alias %q: unknown source %q", alias, base)
		}
	}
	for alias, base := range c.al.Filter {
		if !c.filters[base] {
			c.add("alias %q: unknown filter %q", alias, base)
		}
	}
	for alias, base := range c.al.UI {
		if !c.uis[base] {
			c.add("alias %q: unknown ui %q", alias, base)
		}
	}
}

// names: the ui, the sources and the post filters of cfg.
func (c *configCheck) names(cfg Config) {
	if cfg.UI != "" && !known(c.uis, c.al.UI, cfg.UI) {
		c.add("unknown ui %q", cfg.UI)
	}
	for _, s := range cfg.Sources {
		if !known(c.srcs, c.al.Source, s) {
			c.add("unknown source %q", s)
		}
	}
	for typ, list := range cfg.CmdlineSources {
		for _, s := range list {
			if !known(c.srcs, c.al.Source, s) {
				c.add("unknown source %q in cmdlineSources[%q]", s, typ)
			}
		}
	}
	for _, f := range cfg.PostFilters {
		if !known(c.filters, c.al.Filter, f) {
			c.add("unknown filter %q in postFilters", f)
		}
	}
}

// checkParams: the extensions must take their parameters (made on a
// throwaway set).
func (b *Builder) checkParams(c *configCheck, cfg Config) {
	var tmp instances
	for name, p := range cfg.SourceParams {
		if _, _, err := lookup(&tmp, "source", b.sources, c.al.Source, name, p); err != nil {
			c.add("sourceParams: %v", err)
		}
	}
	for name, p := range cfg.FilterParams {
		if _, _, err := lookup(&tmp, "filter", b.filters, c.al.Filter, name, p); err != nil {
			c.add("filterParams: %v", err)
		}
	}
	for name, p := range cfg.UIParams {
		if _, _, err := lookup(&tmp, "ui", b.uis, c.al.UI, name, p); err != nil {
			c.add("uiParams: %v", err)
		}
	}
}

// contextFiletype: one of its values, and not for a filetype.
func (c *configCheck) contextFiletype(cfg Config, filetype bool) {
	switch cfg.ContextFiletype {
	case "", "none", "context_filetype", "treesitter":
	default:
		c.add("contextFiletype must be \"none\", \"context_filetype\" or \"treesitter\", not %q", cfg.ContextFiletype)
	}
	if filetype && cfg.ContextFiletype != "" {
		c.add("contextFiletype decides the filetype, so it cannot be set for one: set it globally or for a buffer")
	}
}

// sourceOption: the source and the filters of the options of a source,
// their patterns, and the values of dup and matcherKey.
func (c *configCheck) sourceOption(name string, o SourceOption) {
	if name != "_" && !known(c.srcs, c.al.Source, name) {
		c.add("sourceOptions for unknown source %q", name)
	}
	for _, list := range [][]string{o.Matchers, o.Sorters, o.Converters} {
		for _, f := range list {
			if !known(c.filters, c.al.Filter, f) {
				c.add("source %q uses unknown filter %q", name, f)
			}
		}
	}
	for _, kp := range [][2]string{{"keywordPattern", o.KeywordPattern}, {"forceCompletionPattern", o.ForceCompletionPattern}, {"volatilePattern", o.VolatilePattern}} {
		if kp[1] == "" {
			continue
		}
		if _, err := keywordRegexp(kp[1]); err != nil {
			c.add("source %q: %s: %v", name, kp[0], err)
		}
	}
	if o.ReplaceSourceInputPattern != "" {
		if _, err := regexp.Compile(o.ReplaceSourceInputPattern); err != nil {
			c.add("source %q: replaceSourceInputPattern: %v", name, err)
		}
	}
	switch o.Dup {
	case "", "ignore", "keep", "force":
	default:
		c.add("source %q: dup must be \"ignore\", \"keep\" or \"force\", not %q", name, o.Dup)
	}
	switch o.MatcherKey {
	case "", "word", "abbr", "menu", "kind", "info":
	default:
		c.add("source %q: matcherKey must be \"abbr\", \"menu\", \"kind\" or \"info\", not %q", name, o.MatcherKey)
	}
}

func names[T any](m map[string]T) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

// checkCmdlineUI reports command-line sources set with a UI that cannot show
// them (cfg is a resolved configuration).
func (b *Builder) checkCmdlineUI(where string, cfg Config) []string {
	if !hasCmdlineSources(cfg) {
		return nil
	}
	u, ok := b.uis[cfg.UI]
	if !ok {
		return nil // reported as an unknown ui
	}
	if !slices.Contains(uiModes(u), "c") {
		return []string{fmt.Sprintf("%s: cmdlineSources are set, but ui %q cannot show candidates on the command line (use one that can, such as \"pum\")", where, cfg.UI)}
	}
	return nil
}

func hasCmdlineSources(cfg Config) bool {
	for _, names := range cfg.CmdlineSources {
		if len(names) > 0 {
			return true
		}
	}
	return false
}

// Validate reports every problem of the configuration made in Go.
func (b *Builder) Validate() error {
	errs := append([]string{}, b.errs...)
	errs = append(errs, b.checkEvents()...)
	errs = append(errs, b.checkConfig("global", b.global, b.aliases, false)...)
	if b.global.UI == "" {
		errs = append(errs, `global: no ui is set: add one (b.AddUI(native.New()), see ext/ui) and set Config.UI to its name`)
	}
	errs = append(errs, b.checkCmdlineUI("global", b.global)...)
	for ft, c := range b.ft {
		errs = append(errs, b.checkCmdlineUI("filetype "+ft, merge(b.global, c))...)
	}
	for ft, c := range b.ft {
		errs = append(errs, b.checkConfig("filetype "+ft, c, b.aliases, true)...)
	}
	if len(errs) > 0 {
		return fmt.Errorf("goda-cmp configuration:\n  %s", joinErrs(errs))
	}
	return nil
}

// Plugin validates the configuration and returns the plugin to hand to
// host.Main. Main(others...) is the simpler way to serve other plugins too.
func (b *Builder) Plugin() (sdk.Plugin, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	return newEngine(b), nil
}

// Main runs the plugin as the whole program: the last line of a config.go
// main function. The binary also serves the other plugins given (an input
// method whose completion sources are in this configuration, say).
//
// A configuration error does not end the program: it still starts, so that
// goda_cmp#enable() can show the error in the editor (cmp.status), and every
// other request fails with it; the other plugins work as usual. It is also
// written to the plugin log.
func (b *Builder) Main(others ...sdk.Plugin) {
	host.Main(b.mainPlugins(others)...)
}

// mainPlugins are the plugins Main serves: this one first.
func (b *Builder) mainPlugins(others []sdk.Plugin) []sdk.Plugin {
	return append([]sdk.Plugin{b.mainPlugin()}, others...)
}

// mainPlugin is the plugin Main serves: the engine, or with a configuration
// error a stand-in that reports it.
func (b *Builder) mainPlugin() sdk.Plugin {
	p, err := b.Plugin()
	if err != nil {
		log.Print(err)
		return brokenPlugin{err: err, methods: newEngine(b).Handlers()}
	}
	return p
}

// brokenPlugin answers status with the configuration error and fails every
// other method of the engine with it.
type brokenPlugin struct {
	err     error
	methods map[string]sdk.Handler
}

func (brokenPlugin) Name() string { return PluginName }

// ScriptVersion: a broken configuration says why, not that the binary is to
// be built again.
func (brokenPlugin) ScriptVersion() int { return ScriptVersion }

func (p brokenPlugin) Handlers() map[string]sdk.Handler {
	hs := make(map[string]sdk.Handler, len(p.methods))
	for name := range p.methods {
		hs[name] = func(context.Context, sdk.Host, []any) (any, error) { return nil, p.err }
	}
	hs["status"] = func(context.Context, sdk.Host, []any) (any, error) { return p.err.Error(), nil }
	return hs
}
