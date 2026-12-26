package prompts

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"text/template"
	"text/template/parse"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
)

// OrchVersion is the version recorded in the source of an embedded template,
// embedded@<OrchVersion>. It defaults to the module version in the build info
// ("dev" when there is none); cmd/orch may set it to its stamped version
// before the first render.
var OrchVersion = buildVersion()

func buildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return "dev"
}

// Store holds the template set built from its layers (highest priority
// first, the embedded layer last) and keeps it current: before each render it
// stats every input and rebuilds and validates the set when one changed. If a
// rebuild fails, the store keeps rendering from the last set that built and
// validated, unless it is strict (docs/proposals/agent-extensibility.md X.3).
// A Store is safe for concurrent use.
type Store struct {
	// Logf reports prompt_set_invalid, prompt_contract_warning and validation
	// warnings (nil: log.Printf).
	Logf func(format string, args ...any)

	layers    []Layer
	strict    bool
	onInvalid func(InvalidSet)
	history   *History

	mu   sync.Mutex
	good *set
	// stat is the stat key (paths, sizes, mtimes) the inputs had when they
	// were last read; an unchanged key skips reading and hashing.
	stat string
	// bad is the fingerprint of the newest inputs that failed to build, so
	// the same failure is reported once rather than on every render.
	bad string
	// err is why the current inputs do not build; a strict store fails its
	// renders with it.
	err error
}

// Options configure a store beyond its layers.
type Options struct {
	// Logf is the store's Logf, set before the first build so that startup
	// reports reach it too.
	Logf func(format string, args ...any)
	// Strict turns falling back into failing: NewStoreWithOptions fails when
	// an override layer is bad, and a render fails while the inputs do not
	// build, instead of using the last good set (--prompts-strict).
	Strict bool
	// OnInvalid is called, with the store's lock held, once for each bad
	// fingerprint or read error, after it is logged: the hook for
	// the daemon's operator notification. It must not call back into the
	// store.
	OnInvalid func(InvalidSet)
	// History, when set, records each new template_version a render uses
	// (docs/proposals/agent-extensibility.md X.4). The daemon passes the
	// real one; nil records nothing.
	History *History
}

// InvalidSet is one prompt_set_invalid report.
type InvalidSet struct {
	// Fingerprint is the fingerprint of the inputs that failed; empty when
	// they could not be read.
	Fingerprint string
	// File is the source of the file at fault ("<dir>/task.tmpl"), when the
	// error names one.
	File string
	Err  error
	// Startup is set when the store had no good set yet: it then starts from
	// the lowest layer alone, or fails if strict.
	Startup bool
}

// NewStore builds a lenient store over layers, highest priority first (see
// [NewStoreWithOptions]).
func NewStore(layers ...Layer) (*Store, error) {
	return NewStoreWithOptions(Options{}, layers...)
}

// NewStoreWithOptions builds a store over layers, highest priority first. It
// fails if the set cannot be built and validated; when only an override layer
// is bad, it reports that and, unless opts.Strict, starts from the lowest
// layer (the embedded defaults) alone, the last known good of a store that has
// not built yet. Under go test it refuses a directory layer outside the temp
// dir (see [NewTestStore]).
func NewStoreWithOptions(opts Options, layers ...Layer) (*Store, error) {
	if len(layers) == 0 {
		return nil, errors.New("prompts: a store needs at least one layer")
	}
	if err := checkTestLayers(layers); err != nil {
		return nil, err
	}
	s := &Store{Logf: opts.Logf, layers: layers, strict: opts.Strict, onInvalid: opts.OnInvalid, history: opts.History}
	in, stat, err := load(layers)
	var good *set
	if err == nil {
		s.stat = stat
		if good, err = build(layers, in); err == nil {
			s.adopt(good)
			return s, nil
		}
		s.bad = fingerprint(in)
	}
	if len(layers) == 1 {
		return nil, err
	}
	base := layers[len(layers)-1:]
	if s.strict {
		s.invalid(InvalidSet{Fingerprint: s.bad, Err: err, Startup: true}, "the store is strict")
		return nil, err
	}
	s.invalid(InvalidSet{Fingerprint: s.bad, Err: err, Startup: true}, "starting from the "+base[0].Name+" layer only")
	bin, _, berr := load(base)
	if berr != nil {
		return nil, berr
	}
	if good, berr = build(base, bin); berr != nil {
		return nil, errors.Join(err, berr)
	}
	s.err = err
	s.adopt(good)
	return s, nil
}

var defaultStore = func() *Store {
	s, err := NewStore(EmbeddedLayer())
	if err != nil {
		panic(err)
	}
	return s
}()

// DefaultStore is the store [Render] and [Schedulable] use: the embedded
// layer only.
func DefaultStore() *Store { return defaultStore }

// Rendered is one render of a kind's template.
type Rendered struct {
	Kind agent.Kind
	Text string
	// TemplateVersion is the sha256 (hex) over the sources of every template
	// this render could reach: the kind's template, the templates it calls,
	// and the partials (docs/proposals/agent-extensibility.md X.4).
	TemplateVersion string
	// RenderedSHA is the sha256 (hex) of Text.
	RenderedSHA string
	// Sources are the reachable templates and the layer each came from,
	// sorted by template file.
	Sources []TemplateSource
	// files are the reachable templates' contents, for the prompt history.
	files []historyFile
}

// ShortVersion is the short form of r.TemplateVersion.
func (r Rendered) ShortVersion() string { return ShortVersion(r.TemplateVersion) }

// TemplateSource is where one template file came from.
type TemplateSource struct {
	// Template is the file, e.g. "task.tmpl" or "partials/house-style.tmpl".
	Template string
	// Source is embedded@<orch version>, or <dir>/<file>.
	Source string
}

// ShortVersion is the first 12 hex characters of a version, the form shown
// everywhere a version is displayed.
func ShortVersion(v string) string {
	if len(v) > 12 {
		return v[:12]
	}
	return v
}

// Render renders the template for kind from the store's current set.
func (s *Store) Render(kind agent.Kind, data Data) (Rendered, error) {
	set, err := s.use()
	if err != nil {
		return Rendered{}, err
	}
	name := kind.Profile().Template() + ".tmpl"
	v, ok := set.versions[name]
	if !ok {
		return Rendered{}, fmt.Errorf("prompts: no template for kind %q (looked for %s)", kind, name)
	}
	data.Kind = kind
	text, err := set.execute(name, data)
	if err != nil {
		return Rendered{}, err
	}
	sum := sha256.Sum256([]byte(text))
	r := Rendered{
		Kind:            kind,
		Text:            text,
		TemplateVersion: v.version,
		RenderedSHA:     hex.EncodeToString(sum[:]),
		Sources:         append([]TemplateSource(nil), v.sources...),
		files:           v.files,
	}
	s.recordHistory(r)
	return r, nil
}

// recordHistory stores r's version in the store's history, if it has one
// and the version is new. A failure is logged, not returned: the launch goes
// ahead without its history entry.
func (s *Store) recordHistory(r Rendered) {
	if s.history == nil {
		return
	}
	stored, err := s.history.Record(r)
	switch {
	case err != nil:
		s.logf("prompt_history_error kind=%s template_version=%s err=%q", r.Kind, r.ShortVersion(), err.Error())
	case stored:
		s.logf("prompt_history_stored kind=%s template_version=%s dir=%s", r.Kind, r.ShortVersion(), filepath.Join(s.history.Root(), r.TemplateVersion))
	}
}

// Version is the template version a render of kind would record now, without
// rendering: it depends only on the templates, not on the data. The daemon
// uses it to write a task's resolved_prompt before the launch renders.
func (s *Store) Version(kind agent.Kind) (string, error) {
	name := kind.Profile().Template() + ".tmpl"
	v, ok := s.current().versions[name]
	if !ok {
		return "", fmt.Errorf("prompts: no template for kind %q (looked for %s)", kind, name)
	}
	return v.version, nil
}

// Schedulable renders the schedulable sandbox prompt from the store's
// current set (see the package-level [Schedulable]).
func (s *Store) Schedulable(data SchedulableData) (string, error) {
	set, err := s.use()
	if err != nil {
		return "", err
	}
	return set.execute("schedulable.tmpl", data)
}

// Config is the merged prompts.yaml of the current set's layers: the reload
// policy overrides and contract-lint severities (see [Config]). A strict store
// whose inputs do not build returns the last good set's.
func (s *Store) Config() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	return s.good.config.clone()
}

// ContractWarnings are the current set's prompt_contract_warning findings:
// required fields a kind's template cannot reach.
func (s *Store) ContractWarnings() []ContractWarning {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	return append([]ContractWarning(nil), s.good.contract...)
}

// current refreshes the set if an input changed and returns the last good set.
func (s *Store) current() *set {
	set, _ := s.use()
	return set
}

// use is current for a render: a strict store fails it while its inputs do
// not build.
func (s *Store) use() (*set, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	if s.strict && s.err != nil {
		return s.good, fmt.Errorf("prompts: the prompt set is invalid (strict): %w", s.err)
	}
	return s.good, nil
}

// refresh is the stat pass. It reads and hashes the inputs only when a path,
// size or mtime changed, and rebuilds only when their content did. A failed
// rebuild keeps the last good set and records the error. Called with s.mu
// held.
func (s *Store) refresh() {
	in, stat, err := scan(s.layers)
	if err == nil && stat == s.stat {
		return
	}
	if err == nil {
		err = read(s.layers, in)
	}
	if err != nil {
		if s.err == nil || s.err.Error() != err.Error() {
			s.invalid(InvalidSet{Err: err}, "keeping the last good set")
		}
		s.err = err
		return
	}
	s.stat = stat
	fp := fingerprint(in)
	if fp == s.good.fingerprint {
		s.err = nil
		return
	}
	if fp == s.bad {
		return
	}
	next, err := build(s.layers, in)
	if err != nil {
		s.bad = fp
		s.err = err
		s.invalid(InvalidSet{Fingerprint: fp, Err: err}, "keeping the last good set")
		return
	}
	s.bad = ""
	s.err = nil
	s.adopt(next)
}

// invalid reports a set that failed: logs prompt_set_invalid and calls the
// OnInvalid hook.
func (s *Store) invalid(ev InvalidSet, outcome string) {
	var fe *fileError
	if errors.As(ev.Err, &fe) {
		ev.File = fe.file
	}
	msg := ""
	if ev.Fingerprint != "" {
		msg += " fingerprint=" + ShortVersion(ev.Fingerprint)
	}
	if ev.File != "" {
		msg += fmt.Sprintf(" file=%q", ev.File)
	}
	s.logf("prompt_set_invalid%s error=%q (%s)", msg, ev.Err, outcome)
	if s.onInvalid != nil {
		s.onInvalid(ev)
	}
}

// adopt makes next the good set and reports its warnings.
func (s *Store) adopt(next *set) {
	s.good = next
	for _, w := range next.warnings {
		s.logf("prompt_set_warning fingerprint=%s %s", ShortVersion(next.fingerprint), w)
	}
	for _, w := range next.contract {
		s.logf("prompt_contract_warning fingerprint=%s %s", ShortVersion(next.fingerprint), w)
	}
}

func (s *Store) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// fileError is a build error caused by one file, whose source it records for
// the prompt_set_invalid report.
type fileError struct {
	file string
	err  error
}

func (e *fileError) Error() string { return e.err.Error() }
func (e *fileError) Unwrap() error { return e.err }

// input is one template file, or the prompts.yaml, of one layer.
type input struct {
	layer   int // index into the layers, 0 = highest priority
	name    string
	partial bool
	config  bool // the layer's prompts.yaml
	// git is the layer's git state when scanned, so a commit that leaves
	// the file alone still changes the fingerprint and refreshes its source.
	git     string
	size    int64
	mtime   time.Time
	content []byte
	sum     [sha256.Size]byte
}

// scan lists and stats every template file of every layer, without reading
// them. The stat key covers what the stat pass compares.
func scan(layers []Layer) ([]*input, string, error) {
	var in []*input
	var key strings.Builder
	for i, l := range layers {
		git := l.state()
		fmt.Fprintf(&key, "%d\x00git\x00%s\n", i, git)
		for _, pattern := range []string{"*.tmpl", partialsGlob, ConfigFile} {
			names, err := fs.Glob(l.fsys, pattern)
			if err != nil {
				return nil, "", fmt.Errorf("prompts: %s: %w", l.Name, err)
			}
			sort.Strings(names)
			for _, name := range names {
				fi, err := fs.Stat(l.fsys, name)
				if err != nil {
					return nil, "", fmt.Errorf("prompts: %s: %w", l.Name, err)
				}
				if fi.IsDir() {
					continue
				}
				fmt.Fprintf(&key, "%d\x00%s\x00%d\x00%d\n", i, name, fi.Size(), fi.ModTime().UnixNano())
				in = append(in, &input{layer: i, name: name, partial: pattern == partialsGlob, config: pattern == ConfigFile,
					git: git, size: fi.Size(), mtime: fi.ModTime()})
			}
		}
	}
	return in, key.String(), nil
}

// read loads and hashes the content of every scanned input.
func read(layers []Layer, in []*input) error {
	for _, f := range in {
		b, err := fs.ReadFile(layers[f.layer].fsys, f.name)
		if err != nil {
			return fmt.Errorf("prompts: %s: %w", layers[f.layer].Name, err)
		}
		f.content = b
		f.sum = sha256.Sum256(b)
	}
	return nil
}

// load is scan then read.
func load(layers []Layer) ([]*input, string, error) {
	in, stat, err := scan(layers)
	if err == nil {
		err = read(layers, in)
	}
	return in, stat, err
}

// fingerprint is the sha256 over every input's layer, path, size, mtime,
// content hash and layer git state.
func fingerprint(in []*input) string {
	h := sha256.New()
	for _, f := range in {
		fmt.Fprintf(h, "%d\x00%s\x00%d\x00%d\x00%x\x00%s\n", f.layer, f.name, f.size, f.mtime.UnixNano(), f.sum, f.git)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// set is one built and validated template set.
type set struct {
	root        *template.Template
	fingerprint string
	// versions holds each top-level template's version and sources, by file.
	versions map[string]version
	// sources maps each template name to the source of the file whose
	// definition is in effect.
	sources  map[string]string
	config   Config
	warnings []string
	contract []ContractWarning
	// files are the set's template files, in parse order (lowest layer
	// first, partials last), for [Store.Resolve].
	files []*file
}

type version struct {
	version string
	sources []TemplateSource
	files   []historyFile
}

// file is a parsed input and the source it records.
type file struct {
	*input
	source string
}

// build parses the inputs into one set, lowest layer first so that a higher
// layer's file replaces the definitions of a lower one, then the partials
// (docs/proposals/agent-extensibility.md X.2); merges the layers'
// prompts.yaml; computes every top-level template's version; and validates
// and contract-lints the set (X.5).
func build(layers []Layer, in []*input) (*set, error) {
	ordered := append([]*input(nil), in...)
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if a.partial != b.partial {
			return !a.partial
		}
		return a.layer > b.layer
	})
	root := template.New("").Funcs(tmplFuncs).Option("missingkey=error")
	// defs maps each template name to the file whose definition is in effect.
	defs := map[string]*file{}
	var partials []*file
	var files []*file
	var cfg Config
	var cfgWarnings []string
	for _, in := range ordered {
		l := layers[in.layer]
		f := &file{input: in, source: l.source(in.name)}
		if in.config {
			c, warnings, err := parseConfig(in.content)
			if err != nil {
				return nil, &fileError{file: f.source, err: fmt.Errorf("prompts: %s: %w", f.source, err)}
			}
			for _, w := range warnings {
				cfgWarnings = append(cfgWarnings, fmt.Sprintf("file=%q %s", f.source, w))
			}
			cfg = cfg.merge(c)
			continue
		}
		alone, err := template.New(in.name).Funcs(tmplFuncs).Parse(string(in.content))
		if err != nil {
			return nil, &fileError{file: f.source, err: fmt.Errorf("prompts: %s: %w", f.source, err)}
		}
		if _, err := root.New(in.name).Parse(string(in.content)); err != nil {
			return nil, &fileError{file: f.source, err: fmt.Errorf("prompts: %s: %w", f.source, err)}
		}
		for _, t := range alone.Templates() {
			// An empty redefinition does not replace an existing body.
			if _, ok := defs[t.Name()]; ok && (t.Tree == nil || parse.IsEmptyTree(t.Tree.Root)) {
				continue
			}
			defs[t.Name()] = f
		}
		if in.partial {
			partials = append(partials, f)
		}
		files = append(files, f)
	}
	s := &set{root: root, fingerprint: fingerprint(in), versions: map[string]version{}, sources: map[string]string{}, config: cfg, files: files}
	for name, f := range defs {
		s.sources[name] = f.source
		if f.partial || name != f.name {
			continue
		}
		s.versions[name] = reachableVersion(root, name, defs, partials)
	}
	warnings, err := validate(s)
	if err != nil {
		return nil, err
	}
	contract, err := lintContract(root, s.sources, cfg)
	if err != nil {
		return nil, err
	}
	s.warnings = append(cfgWarnings, warnings...)
	s.contract = contract
	return s, nil
}

// reachableVersion hashes the files of the templates reachable from name, by
// walking the parse trees for {{template}} calls (which {{block}} is too),
// plus every partial. Files are hashed by name and content only, so the
// version is stable across runs and machines and moves only when an edit
// could change what this template renders.
func reachableVersion(root *template.Template, name string, defs map[string]*file, partials []*file) version {
	files := map[*file]bool{}
	seen := map[string]bool{}
	queue := []string{name}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		if seen[n] {
			continue
		}
		seen[n] = true
		if f := defs[n]; f != nil {
			files[f] = true
		}
		if t := root.Lookup(n); t != nil && t.Tree != nil {
			queue = append(queue, templateCalls(t.Tree.Root)...)
		}
	}
	for _, f := range partials {
		files[f] = true
	}
	// A file a higher layer replaces is not reached through it, even when
	// it still holds a definition in effect: an empty {{block}} the
	// override redefines empty stays the lower file's. Keep the file in
	// effect for each name, so a version records one file per name.
	byName := map[string]*file{}
	for f := range files {
		if f.partial {
			continue
		}
		if cur := byName[f.name]; cur == nil || f.layer < cur.layer {
			byName[f.name] = f
		}
	}
	list := make([]*file, 0, len(files))
	for f := range files {
		if f.partial || byName[f.name] == f {
			list = append(list, f)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].name != list[j].name {
			return list[i].name < list[j].name
		}
		return bytes.Compare(list[i].sum[:], list[j].sum[:]) < 0
	})
	h := sha256.New()
	v := version{sources: make([]TemplateSource, 0, len(list))}
	for _, f := range list {
		fmt.Fprintf(h, "%s\x00%d\x00", f.name, len(f.content))
		h.Write(f.content)
		v.sources = append(v.sources, TemplateSource{Template: f.name, Source: f.source})
		v.files = append(v.files, historyFile{name: f.name, source: f.source, content: f.content})
	}
	v.version = hex.EncodeToString(h.Sum(nil))
	return v
}

// templateCalls returns the names of the {{template}} calls under n.
func templateCalls(n parse.Node) []string {
	var out []string
	var walk func(parse.Node)
	walk = func(n parse.Node) {
		switch n := n.(type) {
		case *parse.ListNode:
			if n == nil {
				return
			}
			for _, c := range n.Nodes {
				walk(c)
			}
		case *parse.TemplateNode:
			out = append(out, n.Name)
		case *parse.IfNode:
			walk(n.List)
			walk(n.ElseList)
		case *parse.RangeNode:
			walk(n.List)
			walk(n.ElseList)
		case *parse.WithNode:
			walk(n.List)
			walk(n.ElseList)
		}
	}
	walk(n)
	return out
}

// execute renders the template called name with data.
func (s *set) execute(name string, data any) (string, error) {
	t := s.root.Lookup(name)
	if t == nil {
		return "", fmt.Errorf("prompts: no template %s", name)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("prompts: render %s: %w", name, err)
	}
	return buf.String(), nil
}
