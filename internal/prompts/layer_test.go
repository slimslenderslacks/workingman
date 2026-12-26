package prompts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
)

// newLayers writes one temp dir per file map and returns a lenient store over
// them, highest priority first, above the embedded layer.
func newLayers(t *testing.T, opts Options, files ...map[string]string) (*Store, []string) {
	t.Helper()
	var layers []Layer
	var dirs []string
	for _, f := range files {
		dir := t.TempDir()
		WriteTestFiles(t, dir, f)
		layers = append(layers, DirLayer(dir))
		dirs = append(dirs, dir)
	}
	if opts.Logf == nil {
		opts.Logf = t.Logf
	}
	s, err := NewStoreWithOptions(opts, append(layers, EmbeddedLayer())...)
	if err != nil {
		t.Fatalf("NewStoreWithOptions: %v", err)
	}
	return s, dirs
}

func sourceOf(r Rendered, template string) string {
	for _, src := range r.Sources {
		if src.Template == template {
			return src.Source
		}
	}
	return ""
}

// The first dir wins over the second, which wins over the embedded layer;
// removing the higher file falls through to the next layer down.
func TestLayerOrder(t *testing.T) {
	s, dirs := newLayers(t, Options{},
		map[string]string{"task.tmpl": "high {{.TaskPath}}"},
		map[string]string{"task.tmpl": "low {{.TaskPath}}"},
	)
	d := WorktreeData()
	if r := mustRender(t, s, agent.TaskAgent, d); r.Text != "high "+d.TaskPath {
		t.Fatalf("got %q, want the first layer", r.Text)
	} else if got := sourceOf(r, "task.tmpl"); got != filepath.Join(dirs[0], "task.tmpl") {
		t.Errorf("source %q", got)
	}
	if err := os.Remove(filepath.Join(dirs[0], "task.tmpl")); err != nil {
		t.Fatal(err)
	}
	if r := mustRender(t, s, agent.TaskAgent, d); r.Text != "low "+d.TaskPath {
		t.Fatalf("got %q, want the second layer", r.Text)
	}
	if err := os.Remove(filepath.Join(dirs[1], "task.tmpl")); err != nil {
		t.Fatal(err)
	}
	want, _ := Render(agent.TaskAgent, d)
	if r := mustRender(t, s, agent.TaskAgent, d); r.Text != want {
		t.Errorf("did not fall back to the embedded layer: %q", r.Text)
	}
}

// Lookup is per template name: each name resolves from the highest layer
// that has it, and a lower layer's template calls the higher layer's
// definition.
func TestPerNameReplacement(t *testing.T) {
	s, dirs := newLayers(t, Options{},
		map[string]string{"escalation.tmpl": `{{define "escalation"}}HIGH-ESC{{end}}`},
		map[string]string{"task.tmpl": `low {{.TaskPath}} {{template "escalation" .}}`},
	)
	d := WorktreeData()
	r := mustRender(t, s, agent.TaskAgent, d)
	if r.Text != "low "+d.TaskPath+" HIGH-ESC" {
		t.Fatalf("got %q", r.Text)
	}
	if got := sourceOf(r, "task.tmpl"); got != filepath.Join(dirs[1], "task.tmpl") {
		t.Errorf("task source %q", got)
	}
	if got := sourceOf(r, "escalation.tmpl"); got != filepath.Join(dirs[0], "escalation.tmpl") {
		t.Errorf("escalation source %q", got)
	}
	// Every other kind that calls escalation gets the override too, and keeps
	// its embedded template.
	commit := mustRender(t, s, agent.CommitAgent, d)
	if !strings.Contains(commit.Text, "HIGH-ESC") || sourceOf(commit, "commit.tmpl") != "embedded@"+OrchVersion {
		t.Errorf("commit: %v\n%s", commit.Sources, commit.Text)
	}
}

// Partials are parsed after every layer's top-level templates, so a partial
// in a low layer fills a {{block}} hook of a template in a higher one.
func TestPartials(t *testing.T) {
	s, dirs := newLayers(t, Options{},
		map[string]string{"task.tmpl": `{{.TaskPath}} [{{block "task-extra" .}}default{{end}}]`},
		map[string]string{"partials/extra.tmpl": `{{define "task-extra"}}from {{.TaskName}}{{end}}`},
	)
	d := WorktreeData()
	r := mustRender(t, s, agent.TaskAgent, d)
	if r.Text != d.TaskPath+" [from "+d.TaskName+"]" {
		t.Fatalf("got %q", r.Text)
	}
	if got := sourceOf(r, "partials/extra.tmpl"); got != filepath.Join(dirs[1], "partials", "extra.tmpl") {
		t.Errorf("partial source %q in %v", got, r.Sources)
	}
	// Without the partial the block's default renders.
	if err := os.Remove(filepath.Join(dirs[1], "partials", "extra.tmpl")); err != nil {
		t.Fatal(err)
	}
	if r := mustRender(t, s, agent.TaskAgent, d); r.Text != d.TaskPath+" [default]" {
		t.Errorf("got %q", r.Text)
	}
}

// A bad edit is reported through OnInvalid with the file at fault, once per
// fingerprint, and the store keeps rendering the last good set.
func TestOnInvalid(t *testing.T) {
	var got []InvalidSet
	s, dirs := newLayers(t, Options{OnInvalid: func(ev InvalidSet) { got = append(got, ev) }},
		map[string]string{"task.tmpl": "good {{.TaskPath}}", "escalation.tmpl": `{{define "escalation"}}e{{end}}`},
	)
	d := WorktreeData()
	good := mustRender(t, s, agent.TaskAgent, d)
	writeLater(t, dirs[0], "task.tmpl", "{{.TaskPath", 1)
	for range 2 {
		if r := mustRender(t, s, agent.TaskAgent, d); r.Text != good.Text {
			t.Fatalf("got %q, want the last good set", r.Text)
		}
	}
	if len(got) != 1 || got[0].File != filepath.Join(dirs[0], "task.tmpl") || got[0].Err == nil || got[0].Startup || got[0].Fingerprint == "" {
		t.Fatalf("reports %+v", got)
	}
	// An execution error is blamed on the template it happened in.
	writeLater(t, dirs[0], "task.tmpl", "good {{.TaskPath}}", 2)
	writeLater(t, dirs[0], "escalation.tmpl", `{{define "escalation"}}{{.NoSuchField}}{{end}}`, 3)
	mustRender(t, s, agent.TaskAgent, d)
	if len(got) != 2 || got[1].File != filepath.Join(dirs[0], "escalation.tmpl") {
		t.Fatalf("reports %+v", got)
	}
}

// At startup a bad override layer is skipped when lenient and is an error
// when strict.
func TestStartupBadLayerLenientAndStrict(t *testing.T) {
	dir := t.TempDir()
	WriteTestFiles(t, dir, map[string]string{"task.tmpl": "{{.NoSuchField}}"})

	var got []InvalidSet
	s, err := NewStoreWithOptions(Options{Logf: t.Logf, OnInvalid: func(ev InvalidSet) { got = append(got, ev) }}, DirLayer(dir), EmbeddedLayer())
	if err != nil {
		t.Fatalf("lenient: %v", err)
	}
	want, _ := Render(agent.TaskAgent, WorktreeData())
	if r := mustRender(t, s, agent.TaskAgent, WorktreeData()); r.Text != want {
		t.Errorf("lenient store did not start from the embedded layer")
	}
	if len(got) != 1 || !got[0].Startup || got[0].File != filepath.Join(dir, "task.tmpl") {
		t.Errorf("startup reports %+v", got)
	}

	got = nil
	if _, err := NewStoreWithOptions(Options{Logf: t.Logf, Strict: true, OnInvalid: func(ev InvalidSet) { got = append(got, ev) }}, DirLayer(dir), EmbeddedLayer()); err == nil || !strings.Contains(err.Error(), "NoSuchField") {
		t.Errorf("strict: err = %v, want the bad layer's error", err)
	}
	if len(got) != 1 || !got[0].Startup {
		t.Errorf("strict startup reports %+v", got)
	}
}

// A strict store fails renders while its inputs do not build, and recovers
// when they are fixed.
func TestStrictRebuild(t *testing.T) {
	s, dirs := newLayers(t, Options{Strict: true}, map[string]string{"task.tmpl": "good {{.TaskPath}}"})
	d := WorktreeData()
	mustRender(t, s, agent.TaskAgent, d)
	writeLater(t, dirs[0], "task.tmpl", "{{.TaskPath", 1)
	for range 2 {
		if _, err := s.Render(agent.TaskAgent, d); err == nil || !strings.Contains(err.Error(), "strict") {
			t.Fatalf("Render = %v, want the strict error", err)
		}
	}
	if _, err := s.Schedulable(SchedulableData{}); err == nil {
		t.Errorf("Schedulable rendered from a strict store with a bad set")
	}
	writeLater(t, dirs[0], "task.tmpl", "fixed {{.TaskPath}}", 2)
	if r := mustRender(t, s, agent.TaskAgent, d); r.Text != "fixed "+d.TaskPath {
		t.Errorf("got %q", r.Text)
	}
	// Reverting to the last good content also clears the error.
	writeLater(t, dirs[0], "task.tmpl", "{{.TaskPath", 3)
	if _, err := s.Render(agent.TaskAgent, d); err == nil {
		t.Fatalf("bad edit rendered")
	}
	writeLater(t, dirs[0], "task.tmpl", "fixed {{.TaskPath}}", 4)
	if _, err := s.Render(agent.TaskAgent, d); err != nil {
		t.Errorf("revert: %v", err)
	}
}
