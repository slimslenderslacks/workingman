package prompts

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"text/template"
	"text/template/parse"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	defaults "github.com/slimslenderslacks/work/prompts"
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

// partialsGlob matches the partials of a layer: extra {{define}} blocks parsed
// after every layer's top-level templates, so they reach every template
// (docs/proposals/agent-extensibility.md X.1, X.2).
const partialsGlob = "partials/*.tmpl"

// Layer is one source of template files: the embedded defaults, or a host
// prompt directory laid out like the top-level prompts/ package.
type Layer struct {
	// Name labels the layer in logs and errors: "embedded", or the directory.
	Name string
	// Dir is the host directory the layer reads; empty for the embedded layer.
	Dir    string
	fsys   fs.FS
	source func(file string) string
}

// EmbeddedLayer is the shipped defaults, defaults.FS. Its templates' source is
// embedded@<OrchVersion>.
func EmbeddedLayer() Layer {
	return Layer{
		Name:   "embedded",
		fsys:   defaults.FS,
		source: func(string) string { return "embedded@" + OrchVersion },
	}
}

// DirLayer reads templates from the host directory dir. A template's source
// is its path, <dir>/<file>. A missing directory is an empty layer.
func DirLayer(dir string) Layer {
	return Layer{
		Name:   dir,
		Dir:    dir,
		fsys:   os.DirFS(dir),
		source: func(file string) string { return filepath.Join(dir, filepath.FromSlash(file)) },
	}
}

// Store holds the template set built from its layers (highest priority
// first, the embedded layer last) and keeps it current: before each render it
// stats every input and rebuilds and validates the set when one changed. If a
// rebuild fails, the store keeps rendering from the last set that built and
// validated (docs/proposals/agent-extensibility.md X.3). A Store is safe for
// concurrent use.
type Store struct {
	// Logf reports prompt_set_invalid and validation warnings (nil: log.Printf).
	Logf func(format string, args ...any)

	layers []Layer

	mu   sync.Mutex
	good *set
	// stat is the stat key (paths, sizes, mtimes) the inputs had when they
	// were last read; an unchanged key skips reading and hashing.
	stat string
	// bad is the fingerprint of the newest inputs that failed to build, so
	// the same failure is reported once rather than on every render.
	bad string
}

// NewStore builds a store over layers, highest priority first. It fails if
// the set cannot be built and validated; when only an override layer is bad,
// it reports that and starts from the lowest layer (the embedded defaults)
// alone, the last known good of a store that has not built yet. Under go test
// it refuses a directory layer outside the temp dir (see [NewTestStore]).
func NewStore(layers ...Layer) (*Store, error) {
	if len(layers) == 0 {
		return nil, errors.New("prompts: a store needs at least one layer")
	}
	if err := checkTestLayers(layers); err != nil {
		return nil, err
	}
	s := &Store{layers: layers}
	in, stat, err := load(layers)
	if err != nil {
		return nil, err
	}
	s.stat = stat
	good, err := build(layers, in)
	if err == nil {
		s.adopt(good)
		return s, nil
	}
	if len(layers) == 1 {
		return nil, err
	}
	s.bad = fingerprint(in)
	s.logf("prompt_set_invalid fingerprint=%s error=%q (starting from the %s layer only)", ShortVersion(s.bad), err, layers[len(layers)-1].Name)
	base := layers[len(layers)-1:]
	bin, _, berr := load(base)
	if berr != nil {
		return nil, berr
	}
	if good, berr = build(base, bin); berr != nil {
		return nil, errors.Join(err, berr)
	}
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
	set := s.current()
	name := kind.String() + ".tmpl"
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
	return Rendered{
		Kind:            kind,
		Text:            text,
		TemplateVersion: v.version,
		RenderedSHA:     hex.EncodeToString(sum[:]),
		Sources:         append([]TemplateSource(nil), v.sources...),
	}, nil
}

// Schedulable renders the schedulable sandbox prompt from the store's
// current set (see the package-level [Schedulable]).
func (s *Store) Schedulable(data SchedulableData) (string, error) {
	return s.current().execute("schedulable.tmpl", data)
}

// current refreshes the set if an input changed and returns the set to render
// from.
func (s *Store) current() *set {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	return s.good
}

// refresh is the stat pass. It reads and hashes the inputs only when a path,
// size or mtime changed, and rebuilds only when their content did. A failed
// rebuild keeps the last good set. Called with s.mu held.
func (s *Store) refresh() {
	in, stat, err := scan(s.layers)
	if err != nil {
		s.logf("prompt_set_invalid error=%q (keeping the last good set)", err)
		return
	}
	if stat == s.stat {
		return
	}
	if err := read(s.layers, in); err != nil {
		s.logf("prompt_set_invalid error=%q (keeping the last good set)", err)
		return
	}
	s.stat = stat
	fp := fingerprint(in)
	if fp == s.good.fingerprint || fp == s.bad {
		return
	}
	next, err := build(s.layers, in)
	if err != nil {
		s.bad = fp
		s.logf("prompt_set_invalid fingerprint=%s error=%q (keeping the last good set)", ShortVersion(fp), err)
		return
	}
	s.bad = ""
	s.adopt(next)
}

// adopt makes next the good set and reports its warnings.
func (s *Store) adopt(next *set) {
	s.good = next
	for _, w := range next.warnings {
		s.logf("prompt_set_warning fingerprint=%s %s", ShortVersion(next.fingerprint), w)
	}
}

func (s *Store) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// input is one template file of one layer.
type input struct {
	layer   int // index into the layers, 0 = highest priority
	name    string
	partial bool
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
		for _, pattern := range []string{"*.tmpl", partialsGlob} {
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
				in = append(in, &input{layer: i, name: name, partial: pattern == partialsGlob, size: fi.Size(), mtime: fi.ModTime()})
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

// fingerprint is the sha256 over every input's layer, path, size, mtime and
// content hash.
func fingerprint(in []*input) string {
	h := sha256.New()
	for _, f := range in {
		fmt.Fprintf(h, "%d\x00%s\x00%d\x00%d\x00%x\n", f.layer, f.name, f.size, f.mtime.UnixNano(), f.sum)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// set is one built and validated template set.
type set struct {
	root        *template.Template
	fingerprint string
	// versions holds each top-level template's version and sources, by file.
	versions map[string]version
	warnings []string
}

type version struct {
	version string
	sources []TemplateSource
}

// file is a parsed input and the source it records.
type file struct {
	*input
	source string
}

// build parses the inputs into one set, lowest layer first so that a higher
// layer's file replaces the definitions of a lower one, then the partials
// (docs/proposals/agent-extensibility.md X.2); computes every top-level
// template's version; and validates the set.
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
	for _, in := range ordered {
		l := layers[in.layer]
		f := &file{input: in, source: l.source(in.name)}
		alone, err := template.New(in.name).Funcs(tmplFuncs).Parse(string(in.content))
		if err != nil {
			return nil, fmt.Errorf("prompts: %s: %w", f.source, err)
		}
		if _, err := root.New(in.name).Parse(string(in.content)); err != nil {
			return nil, fmt.Errorf("prompts: %s: %w", f.source, err)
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
	}
	s := &set{root: root, fingerprint: fingerprint(in), versions: map[string]version{}}
	for name, f := range defs {
		if f.partial || name != f.name {
			continue
		}
		s.versions[name] = reachableVersion(root, name, defs, partials)
	}
	warnings, err := validate(s)
	if err != nil {
		return nil, err
	}
	s.warnings = warnings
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
	list := make([]*file, 0, len(files))
	for f := range files {
		list = append(list, f)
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
