package runner

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/slimslenderslacks/work/internal/task"
)

// Registry is the set of harnesses a session can launch under: the two
// built-ins, derived from the Runner's flags exactly as before (claude-acp
// from Image and Kit, codex-acp from CodexImage), followed by the entries of
// the harnesses file (HarnessFile), in file order. A Registry is a snapshot:
// Runner.Registry builds a fresh one from the current flags and the file's
// last known good entries. See docs/proposals/agent-extensibility.md I.1.
type Registry struct {
	entries []registryEntry
}

// registryEntry is one harness and, for a built-in that cannot launch (the
// claude-acp harness with neither Image nor Kit), why not.
type registryEntry struct {
	h   Harness
	err error
}

// Registry returns the harnesses the runner knows right now. The harnesses
// file, when configured, is re-read if it changed since the last call.
func (r *Runner) Registry() Registry {
	var g Registry
	claude := Harness{Name: task.HarnessDefault, Agent: AgentClaude, Kit: r.Kit, Image: r.Image, RoleHook: true, Prewarm: true}
	var claudeErr error
	if strings.TrimSpace(r.Kit) == "" && strings.TrimSpace(r.Image) == "" {
		claudeErr = fmt.Errorf("runner: acp launch requires Image (the prebuilt ACP sandbox image) or Kit")
	}
	img := strings.TrimSpace(r.CodexImage)
	if img == "" {
		img = DefaultCodexImage
	}
	g.entries = append(g.entries,
		registryEntry{h: claude, err: claudeErr},
		registryEntry{h: Harness{Name: task.HarnessCodex, Agent: AgentCodex, Image: img, RoleHook: true, Prewarm: true}},
	)
	for _, h := range r.HarnessFile.Entries() {
		if h.Kit == KitInherit {
			h.Kit = r.Kit
		}
		g.entries = append(g.entries, registryEntry{h: h})
	}
	return g
}

// Names lists every harness name, the default (claude-acp) first, then
// codex-acp, then the file's entries in file order.
func (g Registry) Names() []string {
	names := make([]string, 0, len(g.entries))
	for _, e := range g.entries {
		names = append(names, e.h.Name)
	}
	return names
}

// Harnesses lists the harnesses that can launch, in Names order.
func (g Registry) Harnesses() []Harness {
	var out []Harness
	for _, e := range g.entries {
		if e.err == nil {
			out = append(out, e.h)
		}
	}
	return out
}

// Lookup resolves a harness name (empty for the default) to the harness to
// launch with. An unknown name, or a built-in that cannot launch, is an
// error.
func (g Registry) Lookup(name string) (Harness, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = task.HarnessDefault
	}
	for _, e := range g.entries {
		if e.h.Name == name {
			return e.h, e.err
		}
	}
	return Harness{}, fmt.Errorf("runner: unknown harness %q (available: %s)", name, strings.Join(g.Names(), ", "))
}

// Kit values of a harnesses-file entry: KitNone (the default) layers no kit,
// KitInherit the daemon's --acp-kit; anything else is a kit reference.
const (
	KitNone    = "none"
	KitInherit = "inherit"
)

// HarnessFile is the harnesses file (~/.config/workingman/harnesses.yaml by
// default; orch daemon --harnesses-file): the registry entries beyond the
// built-ins. It is re-read when its stat fingerprint (size, mtime, mode)
// changes. A missing file has no entries. A file that fails to read, parse
// or validate is logged as harness_registry_invalid and the last good
// entries are kept. A nil *HarnessFile has no entries.
type HarnessFile struct {
	// Path is the file. Empty means no file.
	Path string
	// Log, when set, receives harness_registry_* events (audit.Logger.Log).
	Log func(event string, kv ...string)

	mu      sync.Mutex
	fp      fileFingerprint
	checked bool
	entries []Harness
}

// fileFingerprint is what a change check compares: a file that is missing
// has the zero fingerprint with missing set.
type fileFingerprint struct {
	missing bool
	size    int64
	mod     time.Time
	mode    fs.FileMode
}

// NewHarnessFile returns the harnesses file at path, loaded once so an
// invalid file is reported at startup.
func NewHarnessFile(path string, log func(event string, kv ...string)) *HarnessFile {
	f := &HarnessFile{Path: path, Log: log}
	f.Entries()
	return f
}

// Entries returns the file's harnesses, re-reading the file first if it
// changed. Kit is "" for kit: none, KitInherit for kit: inherit (which
// Runner.Registry resolves to the daemon's kit), else the reference.
func (f *HarnessFile) Entries() []Harness {
	if f == nil || strings.TrimSpace(f.Path) == "" {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	fp, err := statFingerprint(f.Path)
	if err != nil {
		if !f.checked || f.fp != (fileFingerprint{}) {
			f.log("harness_registry_invalid", "path", f.Path, "error", err.Error())
		}
		f.fp, f.checked = fileFingerprint{}, true
		return cloneHarnesses(f.entries)
	}
	if f.checked && fp == f.fp {
		return cloneHarnesses(f.entries)
	}
	f.fp, f.checked = fp, true
	if fp.missing {
		if len(f.entries) > 0 {
			f.log("harness_registry_loaded", "path", f.Path, "harnesses", "")
		}
		f.entries = nil
		return nil
	}
	data, err := os.ReadFile(f.Path)
	if err != nil {
		f.log("harness_registry_invalid", "path", f.Path, "error", err.Error())
		return cloneHarnesses(f.entries)
	}
	entries, warnings, err := ParseHarnesses(data)
	if err != nil {
		f.log("harness_registry_invalid", "path", f.Path, "error", err.Error())
		return cloneHarnesses(f.entries)
	}
	for _, w := range warnings {
		f.log("harness_registry_warning", "path", f.Path, "warning", w)
	}
	f.entries = entries
	names := make([]string, len(entries))
	for i, h := range entries {
		names[i] = h.Name
	}
	f.log("harness_registry_loaded", "path", f.Path, "harnesses", strings.Join(names, ","))
	return cloneHarnesses(entries)
}

func (f *HarnessFile) log(event string, kv ...string) {
	if f.Log != nil {
		f.Log(event, kv...)
	}
}

func statFingerprint(path string) (fileFingerprint, error) {
	st, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fileFingerprint{missing: true}, nil
	}
	if err != nil {
		return fileFingerprint{}, err
	}
	return fileFingerprint{size: st.Size(), mod: st.ModTime(), mode: st.Mode()}, nil
}

func cloneHarnesses(hs []Harness) []Harness {
	if hs == nil {
		return nil
	}
	out := make([]Harness, len(hs))
	for i, h := range hs {
		h.Tools = append([]string(nil), h.Tools...)
		out[i] = h
	}
	return out
}

// harnessesDoc is the harnesses file.
type harnessesDoc struct {
	Harnesses []harnessDoc `yaml:"harnesses"`
}

// harnessDoc is one entry of the harnesses file. RoleHook defaults from the
// agent (true for claude and codex) and Prewarm to true.
type harnessDoc struct {
	Name        string   `yaml:"name"`
	Agent       string   `yaml:"agent"`
	Image       string   `yaml:"image"`
	Kit         string   `yaml:"kit"`
	RoleHook    *bool    `yaml:"role_hook"`
	Description string   `yaml:"description"`
	Tools       []string `yaml:"tools"`
	Prewarm     *bool    `yaml:"prewarm"`
}

// harnessNameRE is a kebab-case harness name.
var harnessNameRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// agentRoleHook is each agent's role_hook default: whether its attach
// arguments can carry role instructions.
var agentRoleHook = map[string]bool{AgentClaude: true, AgentCodex: true}

// ParseHarnesses parses and validates a harnesses file. Names must be
// kebab-case, unique and not a built-in's; agent must be claude or codex;
// image is required; a codex entry takes no kit (a kit installs
// claude-acp-client). Unknown keys are errors. warnings are problems that do
// not reject the file: an image on a mutable tag (latest, or none).
func ParseHarnesses(data []byte) (entries []Harness, warnings []string, err error) {
	var doc harnessesDoc
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, fmt.Errorf("parse: %w", err)
	}
	seen := map[string]bool{task.HarnessDefault: true, task.HarnessCodex: true}
	var errs []string
	for i, d := range doc.Harnesses {
		name := strings.TrimSpace(d.Name)
		where := fmt.Sprintf("harnesses[%d]", i)
		if name != "" {
			where = fmt.Sprintf("harness %q", name)
		}
		switch {
		case name == "":
			errs = append(errs, where+": name is required")
		case !harnessNameRE.MatchString(name):
			errs = append(errs, where+": name must be kebab-case")
		case name == task.HarnessDefault || name == task.HarnessCodex:
			errs = append(errs, where+": redefines a built-in harness")
		case seen[name]:
			errs = append(errs, where+": duplicate name")
		}
		seen[name] = true
		agentName := strings.TrimSpace(d.Agent)
		roleHook, known := agentRoleHook[agentName]
		if !known {
			errs = append(errs, fmt.Sprintf("%s: agent %q is not one of %s, %s", where, d.Agent, AgentClaude, AgentCodex))
		}
		image := strings.TrimSpace(d.Image)
		if image == "" {
			errs = append(errs, where+": image is required")
		} else if mutableImageTag(image) {
			warnings = append(warnings, fmt.Sprintf("%s: image %q is on a mutable tag; sandboxes are created with --pull missing, so give each rebuild a new tag", where, image))
		}
		kit := strings.TrimSpace(d.Kit)
		if kit == KitNone {
			kit = ""
		}
		if kit != "" && agentName == AgentCodex {
			errs = append(errs, where+": a codex harness takes no kit")
		}
		if d.RoleHook != nil {
			roleHook = *d.RoleHook
		}
		prewarm := true
		if d.Prewarm != nil {
			prewarm = *d.Prewarm
		}
		var tools []string
		for _, t := range d.Tools {
			if t = strings.TrimSpace(t); t != "" {
				tools = append(tools, t)
			}
		}
		entries = append(entries, Harness{
			Name: name, Agent: agentName, Kit: kit, Image: image, RoleHook: roleHook,
			Description: strings.TrimSpace(d.Description), Tools: tools, Prewarm: prewarm,
		})
	}
	if len(errs) > 0 {
		return nil, nil, errors.New(strings.Join(errs, "; "))
	}
	return entries, warnings, nil
}

// mutableImageTag reports whether image names a tag that may be re-pushed:
// latest, or no tag at all (which is latest). A digest is immutable.
func mutableImageTag(image string) bool {
	if strings.Contains(image, "@") {
		return false
	}
	last := image[strings.LastIndex(image, "/")+1:]
	_, tag, ok := strings.Cut(last, ":")
	return !ok || tag == "" || tag == "latest"
}
