package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Registry is the declared kinds: one profile per agents/<name>.yaml in Dir
// (~/.config/workingman/agents by default; orch daemon --agents-dir), see
// docs/proposals/agent-extensibility.md K.2. It is re-read when the dir's
// listing or a file's stat fingerprint changes, and each kind is re-checked
// against the harness registry and the prompt store (CheckHarness,
// CheckPrompt) at most every Recheck, so a template written after its kind
// file is picked up without a restart.
//
// A file that fails to read, parse or check is logged as
// agent_registry_invalid and keeps the last good profile it produced, if
// any. Check still reports it, so a caller that must not run a stale kind
// (a pipeline's gate) can refuse it. A missing dir has no kinds. A nil
// *Registry has no kinds.
type Registry struct {
	// Dir is the agents dir. Empty means no declared kinds.
	Dir string
	// Log, when set, receives agent_registry_* events (audit.Logger.Log).
	Log func(event string, kv ...string)
	// CheckHarness reports why a kind's harness: cannot be used (not in the
	// harness registry). Nil accepts any name.
	CheckHarness func(name string) error
	// CheckPrompt reports why a kind's prompt cannot be used: its template
	// is not in the prompt store, does not reach the profile's Requires, or
	// fails to render with its Extra. Nil accepts any prompt.
	CheckPrompt func(p Profile) error
	// Recheck is how often an access re-runs CheckHarness and CheckPrompt
	// when no file changed. Zero is DefaultRecheck; negative rechecks on
	// every access.
	Recheck time.Duration

	mu      sync.Mutex
	dirFP   string // the dir listing's fingerprint; "" before the first read
	checked time.Time
	files   map[string]*kindFile // by file name
	kinds   map[string]Profile   // by kind name: the last good profiles
	loaded  string               // the kinds last logged as loaded
}

// DefaultRecheck is the Registry's default Recheck.
const DefaultRecheck = 5 * time.Second

// ErrUnknownKind is Check's error for a name no kind file declares.
var ErrUnknownKind = errors.New("agent: no declared kind")

// kindFile is one kind file's state.
type kindFile struct {
	path   string
	fp     fileStat
	parsed Profile // the parse result, when parseErr is nil
	// parseErr is the read or parse error; err the last reported error,
	// parse or check.
	parseErr error
	err      error
	good     *Profile // the last good profile this file produced
}

type fileStat struct {
	size int64
	mod  time.Time
	mode fs.FileMode
}

// NewRegistry returns the registry over dir with its checks, loaded once so
// a bad file is reported at startup.
func NewRegistry(dir string, log func(event string, kv ...string), checkHarness func(string) error, checkPrompt func(Profile) error) *Registry {
	r := &Registry{Dir: dir, Log: log, CheckHarness: checkHarness, CheckPrompt: checkPrompt}
	r.Refresh()
	return r
}

// Lookup returns the declared kind called name: its last good profile.
func (r *Registry) Lookup(name string) (Profile, bool) {
	if r == nil {
		return Profile{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refresh(false)
	p, ok := r.kinds[name]
	return p, ok
}

// Kind is ParseKind for a declared kind of this registry: the dynamic Kind
// carrying name's profile.
func (r *Registry) Kind(name string) (Kind, bool) {
	p, ok := r.Lookup(name)
	if !ok {
		return 0, false
	}
	return dynamicKind(p), true
}

// Profiles are the declared kinds' last good profiles, by name.
func (r *Registry) Profiles() []Profile {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refresh(false)
	out := make([]Profile, 0, len(r.kinds))
	for _, p := range r.kinds {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Check reports whether name can run as it is on disk now: nil when a kind
// file declares it and passes every check, ErrUnknownKind (wrapped) when no
// file declares it, else the file's error. A kind whose file has gone bad
// still has a last good profile for Lookup; Check is what tells the two
// apart.
func (r *Registry) Check(name string) error {
	if r == nil {
		return fmt.Errorf("%w %q (no agents dir)", ErrUnknownKind, name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refresh(false)
	for _, fn := range r.fileNames() {
		f := r.files[fn]
		if f.parseErr == nil && f.parsed.Name == name {
			if f.err != nil {
				return fmt.Errorf("agent: kind %q (%s): %w", name, f.path, f.err)
			}
			return nil
		}
	}
	// A file that no longer parses may still be the one that declared it.
	for _, fn := range r.fileNames() {
		f := r.files[fn]
		if f.err != nil && f.good != nil && f.good.Name == name {
			return fmt.Errorf("agent: kind %q (%s): %w", name, f.path, f.err)
		}
	}
	return fmt.Errorf("%w %q in %s", ErrUnknownKind, name, r.Dir)
}

// Refresh re-reads the dir and re-runs every check now.
func (r *Registry) Refresh() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refresh(true)
}

// refresh is the stat pass, with r.mu held: it re-reads the files whose
// fingerprint changed and re-checks every kind when a file changed, when
// Recheck has passed, or when force is set.
func (r *Registry) refresh(force bool) {
	if strings.TrimSpace(r.Dir) == "" {
		return
	}
	changed, err := r.scan()
	if err != nil {
		if r.dirFP != "error:"+err.Error() {
			r.log("agent_registry_invalid", "path", r.Dir, "error", err.Error(), "outcome", "keeping the last good kinds")
			r.dirFP = "error:" + err.Error()
		}
		return
	}
	every := r.Recheck
	if every == 0 {
		every = DefaultRecheck
	}
	now := time.Now()
	if !changed && !force && every > 0 && now.Sub(r.checked) < every {
		return
	}
	r.checked = now
	r.validate()
}

// scan lists the dir and re-reads each kind file whose fingerprint changed.
// changed is true when any file was added, removed or re-read.
func (r *Registry) scan() (changed bool, err error) {
	entries, err := os.ReadDir(r.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		entries, err = nil, nil
	}
	if err != nil {
		return false, err
	}
	if r.files == nil {
		r.files = map[string]*kindFile{}
	}
	seen := map[string]bool{}
	var listing []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") || filepath.Ext(name) != ".yaml" {
			continue
		}
		path := filepath.Join(r.Dir, name)
		st, err := os.Stat(path)
		if err != nil {
			continue // gone between the listing and the stat
		}
		seen[name] = true
		fp := fileStat{size: st.Size(), mod: st.ModTime(), mode: st.Mode()}
		listing = append(listing, fmt.Sprintf("%s\x00%d\x00%d\x00%d", name, fp.size, fp.mod.UnixNano(), fp.mode))
		f := r.files[name]
		if f != nil && f.fp == fp {
			continue
		}
		if f == nil {
			f = &kindFile{path: path}
			r.files[name] = f
		}
		f.fp = fp
		changed = true
		data, err := os.ReadFile(path)
		if err != nil {
			f.parsed, f.parseErr = Profile{}, err
			continue
		}
		p, err := ParseDeclared(data)
		if err == nil {
			p.Source = path
		}
		f.parsed, f.parseErr = p, err
	}
	for name := range r.files {
		if !seen[name] {
			delete(r.files, name)
			changed = true
		}
	}
	fp := "dir:" + strings.Join(listing, "\x01")
	if fp != r.dirFP {
		changed = true
	}
	r.dirFP = fp
	return changed, nil
}

// validate checks every parsed file against the other files (a name
// declared twice: the first file by name wins), the harness registry and the
// prompt store, logs each file whose error changed, and rebuilds kinds from
// the files' last good profiles.
func (r *Registry) validate() {
	byName := map[string]string{} // kind name -> the file that has it
	for _, fn := range r.fileNames() {
		f := r.files[fn]
		err := f.parseErr
		if err == nil {
			err = r.check(f.parsed)
		}
		if err == nil {
			if other, dup := byName[f.parsed.Name]; dup {
				err = fmt.Errorf("kind %q is already declared in %s", f.parsed.Name, other)
			}
		}
		if err == nil {
			byName[f.parsed.Name] = f.path
			p := f.parsed
			f.good = &p
		}
		if errString(err) != errString(f.err) && err != nil {
			kind := f.parsed.Name
			outcome := "not registered"
			if f.good != nil {
				kind = f.good.Name
				outcome = "keeping the last good kind"
			}
			r.log("agent_registry_invalid", "path", f.path, "kind", kind, "error", err.Error(), "outcome", outcome)
		}
		f.err = err
	}
	kinds := map[string]Profile{}
	for _, fn := range r.fileNames() {
		f := r.files[fn]
		if f.good == nil {
			continue
		}
		if _, taken := kinds[f.good.Name]; taken {
			continue
		}
		kinds[f.good.Name] = *f.good
	}
	r.kinds = kinds
	names := make([]string, 0, len(kinds))
	for n, p := range kinds {
		names = append(names, n+"="+p.Source)
	}
	sort.Strings(names)
	if loaded := strings.Join(names, ","); loaded != r.loaded {
		r.loaded = loaded
		list := make([]string, 0, len(kinds))
		for n := range kinds {
			list = append(list, n)
		}
		sort.Strings(list)
		r.log("agent_registry_loaded", "path", r.Dir, "kinds", strings.Join(list, ","))
	}
}

// check runs the checks that depend on the daemon's other registries.
func (r *Registry) check(p Profile) error {
	if p.DefaultHarness != "" && r.CheckHarness != nil {
		if err := r.CheckHarness(p.DefaultHarness); err != nil {
			return fmt.Errorf("harness %q: %w", p.DefaultHarness, err)
		}
	}
	if r.CheckPrompt != nil {
		if err := r.CheckPrompt(p); err != nil {
			return fmt.Errorf("prompt %q: %w", p.Template(), err)
		}
	}
	return nil
}

func (r *Registry) fileNames() []string {
	out := make([]string, 0, len(r.files))
	for n := range r.files {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (r *Registry) log(event string, kv ...string) {
	if r.Log != nil {
		r.Log(event, kv...)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// declared is the registry ParseKind falls back to (UseRegistry).
var declared atomic.Pointer[Registry]

// UseRegistry makes r the registry ParseKind falls back to for a name that
// is not a built-in kind; nil clears it. The daemon calls it once at
// startup.
func UseRegistry(r *Registry) { declared.Store(r) }

// DeclaredKinds is the registry UseRegistry set, or nil.
func DeclaredKinds() *Registry { return declared.Load() }

// Dynamic kinds: a declared kind's Kind is a value at or above dynamicBase,
// interned by name so that it is stable for the daemon's lifetime (it can
// key maps and compare equal), and carrying the profile the registry last
// yielded for that name. A kind whose file is later removed keeps its
// profile; ParseKind no longer yields it.
const dynamicBase Kind = 1 << 16

var dynamic struct {
	mu       sync.Mutex
	byName   map[string]Kind
	profiles []Profile
}

// dynamicKind interns p's name and records p as its profile.
func dynamicKind(p Profile) Kind {
	dynamic.mu.Lock()
	defer dynamic.mu.Unlock()
	if k, ok := dynamic.byName[p.Name]; ok {
		dynamic.profiles[k-dynamicBase] = p
		return k
	}
	if dynamic.byName == nil {
		dynamic.byName = map[string]Kind{}
	}
	k := dynamicBase + Kind(len(dynamic.profiles))
	dynamic.byName[p.Name] = k
	dynamic.profiles = append(dynamic.profiles, p)
	return k
}

// dynamicProfile is the profile a dynamic kind carries.
func dynamicProfile(k Kind) (Profile, bool) {
	if k < dynamicBase {
		return Profile{}, false
	}
	dynamic.mu.Lock()
	defer dynamic.mu.Unlock()
	i := int(k - dynamicBase)
	if i >= len(dynamic.profiles) {
		return Profile{}, false
	}
	return dynamic.profiles[i], true
}

// IsDeclared reports whether k is a declared (dynamic) kind.
func (k Kind) IsDeclared() bool {
	_, ok := dynamicProfile(k)
	return ok
}
