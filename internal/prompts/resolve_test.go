package prompts

import (
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
)

// Resolve names the layer each template is read from, the lower layers it
// shadows, and the version of each top-level template.
func TestStoreResolve(t *testing.T) {
	s, dir := NewTestStore(t, map[string]string{
		"task.tmpl":           "custom task {{.TaskPath}} {{.TaskBranch}} {{.Workspace}}\n",
		"partials/style.tmpl": `{{define "style"}}house style{{end}}`,
	})
	r := s.Resolve()
	if len(r.Layers) != 2 || r.Layers[0] != dir || !strings.HasPrefix(r.Layers[1], "embedded@") {
		t.Fatalf("Layers = %q", r.Layers)
	}
	if r.Error != "" || r.Fingerprint == "" {
		t.Fatalf("Error = %q, Fingerprint = %q", r.Error, r.Fingerprint)
	}
	byName := map[string]TemplateResolution{}
	for _, tr := range r.Templates {
		byName[tr.Template] = tr
	}
	task := byName["task.tmpl"]
	if task.Layer != dir || len(task.Shadowed) != 1 || task.Shadowed[0] != "embedded" {
		t.Errorf("task.tmpl = %+v", task)
	}
	if want, _ := s.Version(agent.TaskAgent); task.Version != want || want == "" {
		t.Errorf("task.tmpl version = %q, want %q", task.Version, want)
	}
	if p := byName["partials/style.tmpl"]; p.Layer != dir || p.Version != "" {
		t.Errorf("partial = %+v", p)
	}
	if e := byName["escalation.tmpl"]; e.Layer != "embedded" || e.Version == "" || len(e.Shadowed) != 0 {
		t.Errorf("escalation.tmpl = %+v", e)
	}
	if last := r.Templates[len(r.Templates)-1]; last.Template != "partials/style.tmpl" {
		t.Errorf("partials are not last: %q", last.Template)
	}
}
