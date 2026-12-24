package prompts

import (
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
)

func gateProfile(t *testing.T, extra string) agent.Profile {
	t.Helper()
	p, err := agent.ParseDeclared([]byte("name: security-review\nshape: task-gate\nprompt: security-review\n" + extra))
	if err != nil {
		t.Fatalf("ParseDeclared: %v", err)
	}
	return p
}

const gateTemplate = `Review {{.TaskBranch}} in {{.TaskWorktree}} at severity {{.Extra.severity_threshold}}.
Write your result to {{.GateResultPath}}.
`

func TestCheckDeclared(t *testing.T) {
	s, _ := newLayers(t, Options{}, map[string]string{"security-review.tmpl": gateTemplate, "no-result.tmpl": "Review {{.TaskBranch}}.\n"})
	withExtra := gateProfile(t, "extra:\n  severity_threshold: medium\n")
	if err := s.CheckDeclared(withExtra); err != nil {
		t.Errorf("CheckDeclared: %v", err)
	}

	// A key the template reads but the file does not set fails
	// (missingkey=error).
	if err := s.CheckDeclared(gateProfile(t, "")); err == nil || !strings.Contains(err.Error(), "severity_threshold") {
		t.Errorf("CheckDeclared without extra = %v", err)
	}

	// No template.
	missing := withExtra
	missing.Prompt = "nope"
	if err := s.CheckDeclared(missing); err == nil || !strings.Contains(err.Error(), "no template nope.tmpl") {
		t.Errorf("CheckDeclared missing = %v", err)
	}

	// A gate must reference .GateResultPath.
	noResult := withExtra
	noResult.Prompt = "no-result"
	if err := s.CheckDeclared(noResult); err == nil || !strings.Contains(err.Error(), ".GateResultPath") {
		t.Errorf("CheckDeclared no result = %v", err)
	}

	// A typo in a field fails like it does for a built-in.
	typo, _ := newLayers(t, Options{}, map[string]string{"security-review.tmpl": "{{.GateResultPath}} {{.TaksPath}}"})
	if err := typo.CheckDeclared(gateProfile(t, "")); err == nil || !strings.Contains(err.Error(), "TaksPath") {
		t.Errorf("CheckDeclared typo = %v", err)
	}
}

// A declared kind renders its profile's template with its Extra, and a
// declared kind's template does not need to exist for the set to build.
func TestRenderDeclared(t *testing.T) {
	s, _ := newLayers(t, Options{}, map[string]string{"security-review.tmpl": gateTemplate})
	dir := t.TempDir()
	WriteTestFiles(t, dir, map[string]string{"security-review.yaml": "name: security-review\nshape: task-gate\nprompt: security-review\nextra:\n  severity_threshold: high\n"})
	r := agent.NewRegistry(dir, nil, nil, s.CheckDeclared)
	k, ok := r.Kind("security-review")
	if !ok {
		t.Fatalf("kind not registered: %v", r.Check("security-review"))
	}
	d := GateData(k.Profile().Extra)
	out, err := s.Render(k, d)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if !strings.Contains(out.Text, "severity high") || !strings.Contains(out.Text, d.GateResultPath) {
		t.Errorf("rendered %q", out.Text)
	}
	if v, err := s.Version(k); err != nil || v != out.TemplateVersion {
		t.Errorf("Version = %q, %v; want %q", v, err, out.TemplateVersion)
	}
	// The embedded set alone has no template for it.
	if _, err := DefaultStore().Render(k, d); err == nil {
		t.Error("embedded store rendered a declared kind")
	}
}
