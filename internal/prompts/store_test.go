package prompts

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
)

// logs collects a store's Logf lines.
type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logs) count(substr string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, line := range l.lines {
		if strings.Contains(line, substr) {
			n++
		}
	}
	return n
}

// writeLater rewrites a store input with an mtime clearly after the last one,
// so the stat pass sees the change however coarse the file system's clock is.
func writeLater(t *testing.T, dir, name, content string, step int) {
	t.Helper()
	WriteTestFiles(t, dir, map[string]string{name: content})
	when := time.Now().Add(time.Duration(step) * time.Minute)
	if err := os.Chtimes(filepath.Join(dir, filepath.FromSlash(name)), when, when); err != nil {
		t.Fatal(err)
	}
}

func mustRender(t *testing.T, s *Store, kind agent.Kind, d Data) Rendered {
	t.Helper()
	r, err := s.Render(kind, d)
	if err != nil {
		t.Fatalf("Render(%s): %v", kind, err)
	}
	return r
}

// Every embedded template validates against every fixture of its kind, with
// no size warnings, and every fixture renders through the default store.
func TestEmbeddedTemplatesValidate(t *testing.T) {
	in, _, err := load([]Layer{EmbeddedLayer()})
	if err != nil {
		t.Fatal(err)
	}
	set, err := build([]Layer{EmbeddedLayer()}, in)
	if err != nil {
		t.Fatalf("embedded set does not validate: %v", err)
	}
	if len(set.warnings) > 0 {
		t.Errorf("embedded set has warnings: %v", set.warnings)
	}
	for _, k := range Kinds() {
		if len(Fixtures(k)) == 0 {
			t.Errorf("kind %s has no fixtures", k)
		}
		for _, f := range Fixtures(k) {
			if _, err := Render(k, f.Data); err != nil {
				t.Errorf("%s/%s: %v", k, f.Name, err)
			}
		}
	}
}

// Validation runs every fixture, so a typo in a branch only one fixture
// reaches fails the build.
func TestValidationCatchesBranchTypo(t *testing.T) {
	dir := t.TempDir()
	WriteTestFiles(t, dir, map[string]string{
		"task.tmpl": `{{.TaskName}}{{if .Integration}}{{.Integration.Reslt}}{{end}}`,
	})
	layers := []Layer{DirLayer(dir), EmbeddedLayer()}
	in, _, err := load(layers)
	if err != nil {
		t.Fatal(err)
	}
	_, err = build(layers, in)
	if err == nil || !strings.Contains(err.Error(), "Reslt") || !strings.Contains(err.Error(), "task/integration-conflict") {
		t.Fatalf("build error = %v, want the Reslt typo in the integration fixture", err)
	}
}

func TestValidationWarnsOverSizeLimit(t *testing.T) {
	s, _ := NewTestStore(t, nil)
	l := &logs{}
	s.Logf = l.logf
	dir := s.layers[0].Dir
	writeLater(t, dir, "task.tmpl", strings.Repeat("x", MaxPromptSize+1), 1)
	r := mustRender(t, s, agent.TaskAgent, WorktreeData())
	if len(r.Text) != MaxPromptSize+1 {
		t.Fatalf("oversized template not used: %d bytes", len(r.Text))
	}
	if l.count("prompt_set_warning") == 0 || l.count("template=task.tmpl") == 0 {
		t.Errorf("no size warning in %v", l.lines)
	}
}

// The version covers exactly the reachable files: task.tmpl calls
// escalation, workingman.tmpl calls nothing.
func TestVersionSources(t *testing.T) {
	task := mustRender(t, DefaultStore(), agent.TaskAgent, WorktreeData())
	src := "embedded@" + OrchVersion
	want := []TemplateSource{{"escalation.tmpl", src}, {"task.tmpl", src}}
	if fmt.Sprint(task.Sources) != fmt.Sprint(want) {
		t.Errorf("task sources = %v, want %v", task.Sources, want)
	}
	wm := mustRender(t, DefaultStore(), agent.WorkingmanAgent, Data{Workspace: "/ws"})
	if fmt.Sprint(wm.Sources) != fmt.Sprint([]TemplateSource{{"workingman.tmpl", src}}) {
		t.Errorf("workingman sources = %v", wm.Sources)
	}
	sum := sha256.Sum256([]byte(task.Text))
	if task.RenderedSHA != hex.EncodeToString(sum[:]) {
		t.Errorf("rendered sha %s is not the sha256 of the text", task.RenderedSHA)
	}
	if len(task.TemplateVersion) != 64 || task.ShortVersion() != task.TemplateVersion[:12] {
		t.Errorf("version %q / short %q", task.TemplateVersion, task.ShortVersion())
	}
}

// Versions are stable across stores and renders, and do not depend on the
// data or the layer a file came from, only on the reachable sources.
func TestVersionStable(t *testing.T) {
	a := mustRender(t, DefaultStore(), agent.TaskAgent, WorktreeData())
	b := mustRender(t, DefaultStore(), agent.TaskAgent, Data{Workspace: "/other"})
	s, err := NewStore(EmbeddedLayer())
	if err != nil {
		t.Fatal(err)
	}
	c := mustRender(t, s, agent.TaskAgent, WorktreeData())
	if a.TemplateVersion != b.TemplateVersion || a.TemplateVersion != c.TemplateVersion {
		t.Errorf("versions differ: %s %s %s", a.TemplateVersion, b.TemplateVersion, c.TemplateVersion)
	}
	if a.RenderedSHA == b.RenderedSHA {
		t.Errorf("different data rendered the same sha")
	}
	// The same text in an override layer is the same version.
	esc, err := os.ReadFile(filepath.Join("..", "..", "prompts", "escalation.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	o, _ := NewTestStore(t, map[string]string{"escalation.tmpl": string(esc)})
	d := mustRender(t, o, agent.TaskAgent, WorktreeData())
	if d.TemplateVersion != a.TemplateVersion {
		t.Errorf("identical override changed the version: %s vs %s", d.TemplateVersion, a.TemplateVersion)
	}
	if d.Sources[0].Source == a.Sources[0].Source {
		t.Errorf("override source not recorded: %v", d.Sources)
	}
}

// An edit changes the version of the kinds that can reach it and no other.
func TestVersionChangesOnlyForReachable(t *testing.T) {
	base := map[agent.Kind]string{}
	for _, k := range Kinds() {
		base[k] = mustRender(t, DefaultStore(), k, Data{}).TemplateVersion
	}
	escalating := map[agent.Kind]bool{}
	for _, k := range ephemeralKinds {
		escalating[k] = true
	}
	cases := []struct {
		name    string
		files   map[string]string
		changed func(agent.Kind) bool
	}{
		{"escalation", map[string]string{"escalation.tmpl": `{{define "escalation"}}escalate differently{{end}}`},
			func(k agent.Kind) bool { return escalating[k] }},
		{"workingman", map[string]string{"workingman.tmpl": `observe {{.Workspace}}`},
			func(k agent.Kind) bool { return k == agent.WorkingmanAgent }},
		{"partial", map[string]string{"partials/house-style.tmpl": `{{define "house-style"}}be brief{{end}}`},
			func(agent.Kind) bool { return true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := NewTestStore(t, tc.files)
			for _, k := range Kinds() {
				r := mustRender(t, s, k, Data{})
				if got := r.TemplateVersion != base[k]; got != tc.changed(k) {
					t.Errorf("%s: version changed = %v, want %v", k, got, tc.changed(k))
				}
				for name := range tc.files {
					want := filepath.Join(dir, filepath.FromSlash(name))
					found := false
					for _, src := range r.Sources {
						found = found || src.Source == want
					}
					if found != tc.changed(k) {
						t.Errorf("%s: sources %v include %s = %v", k, r.Sources, want, found)
					}
				}
			}
		})
	}
	if len(escalating) == len(Kinds()) || len(escalating) == 0 {
		t.Fatalf("the escalation case needs both kinds that call it and kinds that do not")
	}
}

// An edited input is picked up at the next render; an untouched one does not
// rebuild the set.
func TestFingerprintRebuild(t *testing.T) {
	s, dir := NewTestStore(t, map[string]string{"task.tmpl": "v1 {{.TaskName}}"})
	r1 := mustRender(t, s, agent.TaskAgent, WorktreeData())
	if r1.Text != "v1 api" {
		t.Fatalf("got %q", r1.Text)
	}
	before := s.good
	mustRender(t, s, agent.TaskAgent, WorktreeData())
	if s.good != before {
		t.Errorf("an unchanged input rebuilt the set")
	}
	writeLater(t, dir, "task.tmpl", "v2 {{.TaskName}}", 1)
	r2 := mustRender(t, s, agent.TaskAgent, WorktreeData())
	if r2.Text != "v2 api" || r2.TemplateVersion == r1.TemplateVersion {
		t.Errorf("edit not picked up: %q %s", r2.Text, r2.ShortVersion())
	}
	// A new file in a layer is an input too.
	writeLater(t, dir, "partials/extra.tmpl", `{{define "extra"}}x{{end}}`, 2)
	r3 := mustRender(t, s, agent.TaskAgent, WorktreeData())
	if r3.TemplateVersion == r2.TemplateVersion {
		t.Errorf("new partial not picked up")
	}
	// Removing the override falls back to the embedded template.
	if err := os.Remove(filepath.Join(dir, "task.tmpl")); err != nil {
		t.Fatal(err)
	}
	r4 := mustRender(t, s, agent.TaskAgent, WorktreeData())
	if !strings.Contains(r4.Text, "/orch/p/tasks/api.yaml") {
		t.Errorf("removed override still in effect: %q", r4.Text)
	}
}

// A bad edit keeps the last good set, is reported once, and a fix is picked
// up.
func TestLastKnownGood(t *testing.T) {
	s, dir := NewTestStore(t, map[string]string{"task.tmpl": "good {{.TaskName}}"})
	l := &logs{}
	s.Logf = l.logf
	good := mustRender(t, s, agent.TaskAgent, WorktreeData())

	for i, bad := range []string{"{{.TaskName", "{{.NoSuchField}}", "{{nosuchfunc}}"} {
		writeLater(t, dir, "task.tmpl", bad, 2*i+1)
		for range 2 {
			r := mustRender(t, s, agent.TaskAgent, WorktreeData())
			if r.Text != good.Text || r.TemplateVersion != good.TemplateVersion {
				t.Fatalf("%q: rendered %q, want the last good set", bad, r.Text)
			}
		}
		if n := l.count("prompt_set_invalid"); n != i+1 {
			t.Fatalf("%q: %d prompt_set_invalid reports, want %d: %v", bad, n, i+1, l.lines)
		}
	}
	writeLater(t, dir, "task.tmpl", "fixed {{.TaskName}}", 10)
	if r := mustRender(t, s, agent.TaskAgent, WorktreeData()); r.Text != "fixed api" {
		t.Errorf("fix not picked up: %q", r.Text)
	}
}

// At startup a bad override layer is skipped: the store starts from the
// embedded layer and still picks up a later fix. A bad set with no lower
// layer to fall back to is an error.
func TestStartupWithBadLayer(t *testing.T) {
	dir := t.TempDir()
	WriteTestFiles(t, dir, map[string]string{"task.tmpl": "{{.NoSuchField}}"})
	s, err := NewStore(DirLayer(dir), EmbeddedLayer())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	s.Logf = t.Logf
	want, _ := Render(agent.TaskAgent, WorktreeData())
	if r := mustRender(t, s, agent.TaskAgent, WorktreeData()); r.Text != want {
		t.Errorf("did not start from the embedded layer:\n%s", r.Text)
	}
	writeLater(t, dir, "task.tmpl", "fixed", 1)
	if r := mustRender(t, s, agent.TaskAgent, WorktreeData()); r.Text != "fixed" {
		t.Errorf("fix not picked up: %q", r.Text)
	}

	if _, err := NewStore(DirLayer(dir)); err == nil {
		t.Errorf("a store of one layer without every kind built")
	}
}

// Under go test a store may only read directories in the temp dir.
func TestStoreRefusesNonTempLayer(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{wd, "/etc/workingman/prompts"} {
		if _, err := NewStore(DirLayer(dir), EmbeddedLayer()); err == nil || !strings.Contains(err.Error(), "outside the temp dir") {
			t.Errorf("NewStore(%s) = %v, want the temp-dir refusal", dir, err)
		}
	}
	if _, err := NewStore(DirLayer(t.TempDir()), EmbeddedLayer()); err != nil {
		t.Errorf("temp dir layer refused: %v", err)
	}
}

func TestSchedulableFromStore(t *testing.T) {
	s, _ := NewTestStore(t, map[string]string{"schedulable.tmpl": "I am {{.Sandbox}}"})
	out, err := s.Schedulable(SchedulableData{Sandbox: "ix-foo"})
	if err != nil || out != "I am ix-foo" {
		t.Errorf("Schedulable = %q, %v", out, err)
	}
}

func TestStoreVersionMatchesRender(t *testing.T) {
	s := DefaultStore()
	for _, kind := range []agent.Kind{agent.TaskAgent, agent.CommitAgent} {
		v, err := s.Version(kind)
		if err != nil {
			t.Fatalf("Version(%s): %v", kind, err)
		}
		r, err := s.Render(kind, Data{})
		if err != nil {
			t.Fatalf("Render(%s): %v", kind, err)
		}
		if v != r.TemplateVersion {
			t.Errorf("Version(%s) = %s, render recorded %s", kind, v, r.TemplateVersion)
		}
	}
	if _, err := s.Version(agent.Kind(-1)); err == nil {
		t.Error("Version of an unknown kind: want an error")
	}
}
