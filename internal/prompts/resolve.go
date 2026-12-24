package prompts

import (
	"sort"
	"strings"
)

// Resolution is where each template of a store's current set comes from:
// what `orch prompts which` prints (docs/proposals/agent-extensibility.md
// X.2, X.6), offline or from the daemon's API.
type Resolution struct {
	// Layers are the store's layers, highest priority first: the prompt
	// dirs, then "embedded@<orch version>".
	Layers []string `json:"layers"`
	Strict bool     `json:"strict"`
	// Fingerprint is the current set's input fingerprint.
	Fingerprint string `json:"fingerprint"`
	// Error is why the store's newest inputs do not build: the templates
	// below are then the last good set's (at startup, the embedded
	// defaults'), and a strict store fails its launches.
	Error     string               `json:"error,omitempty"`
	Templates []TemplateResolution `json:"templates"`
}

// TemplateResolution is the layer one template file resolves to.
type TemplateResolution struct {
	// Template is the file, e.g. "task.tmpl" or "partials/house-style.tmpl".
	Template string `json:"template"`
	// Layer is the layer the file in effect is read from: "embedded", or
	// its prompt dir.
	Layer string `json:"layer"`
	// Source is embedded@<orch version>, or <dir>/<file> with its git state.
	Source string `json:"source"`
	// Version is the template_version a render of this top-level template
	// records (empty for a partial).
	Version string `json:"version,omitempty"`
	// Shadowed are the lower layers that hold the same file, whose copy the
	// one in effect replaces.
	Shadowed []string `json:"shadowed,omitempty"`
}

// Resolve reports the layer and version each template of the current set
// resolves to, sorted by file, partials last.
func (s *Store) Resolve() Resolution {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh()
	r := Resolution{Strict: s.strict, Fingerprint: s.good.fingerprint}
	for _, l := range s.layers {
		name := l.Name
		if l.Dir == "" {
			name = "embedded@" + OrchVersion
		}
		r.Layers = append(r.Layers, name)
	}
	if s.err != nil {
		r.Error = s.err.Error()
	}
	// The files are in parse order, lowest layer first, so the last one of
	// a name is the one in effect.
	byName := map[string]*TemplateResolution{}
	var names []string
	for _, f := range s.good.files {
		layer := s.layers[f.layer].Name
		t := byName[f.name]
		if t == nil {
			names = append(names, f.name)
			t = &TemplateResolution{Template: f.name}
			byName[f.name] = t
		} else {
			t.Shadowed = append([]string{t.Layer}, t.Shadowed...)
		}
		t.Layer, t.Source = layer, f.source
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := byName[names[i]], byName[names[j]]
		if pa, pb := strings.HasPrefix(a.Template, "partials/"), strings.HasPrefix(b.Template, "partials/"); pa != pb {
			return pb
		}
		return a.Template < b.Template
	})
	for _, n := range names {
		t := byName[n]
		if v, ok := s.good.versions[n]; ok {
			t.Version = v.version
		}
		r.Templates = append(r.Templates, *t)
	}
	return r
}
