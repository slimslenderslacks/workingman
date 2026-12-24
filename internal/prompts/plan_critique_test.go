package prompts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
)

// A planning run an after_plan hook sent back is told the hook's critique and
// to revise the plan in place; without one the prompt is unchanged (the
// planning golden files).
func TestRenderPlanCritique(t *testing.T) {
	out, err := Render(agent.PlanningAgent, PlanCritiqueData())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"IMPORTANT — this run is a revision.",
		"the\n`plan-critic` plan hook (`pipeline.after_plan` in project.yaml)",
		"(revision 1 of at most 3): the api task is too large to review on its own",
		"Its critique:\n\nSplit api into api-handlers and api-tests.\nui depends on api but only needs its types.",
		"Revise the plan to address it.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("planning prompt misses %q:\n%s", want, out)
		}
	}
	golden := filepath.Join("testdata", "planning_critique.golden")
	if *updateGolden {
		if err := os.WriteFile(golden, []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
	} else if want, err := os.ReadFile(golden); err != nil {
		t.Fatalf("%v (run go test ./internal/prompts -run PlanCritique -update)", err)
	} else if out != string(want) {
		t.Errorf("planning critique differs from %s:\n%s", golden, out)
	}

	plain, err := Render(agent.PlanningAgent, PlanningData(Data{}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain, "this run is a revision") {
		t.Error("a planning run with no critique is told it is a revision")
	}
}

const hookTemplate = `Review the plan in {{.TasksDir}} against {{.Worktree}} at depth {{.Extra.depth}}.
Write your result to {{.HookResultPath}}.
`

func hookProfile(t *testing.T, extra string) agent.Profile {
	t.Helper()
	p, err := agent.ParseDeclared([]byte("name: plan-critic\nshape: project-hook\nprompt: plan-critic\n" + extra))
	if err != nil {
		t.Fatalf("ParseDeclared: %v", err)
	}
	return p
}

// A project hook's template is checked against planning's fixtures with its
// result path, and must reference .HookResultPath.
func TestCheckDeclaredProjectHook(t *testing.T) {
	s, _ := newLayers(t, Options{}, map[string]string{
		"plan-critic.tmpl": hookTemplate,
		"no-result.tmpl":   "Review {{.TasksDir}}.\n",
		"gate-field.tmpl":  "Review {{.TaskBranch}}; write {{.GateResultPath}}.\n",
	})
	p := hookProfile(t, "extra:\n  depth: deep\n")
	if err := s.CheckDeclared(p); err != nil {
		t.Errorf("CheckDeclared: %v", err)
	}
	noResult := p
	noResult.Prompt = "no-result"
	if err := s.CheckDeclared(noResult); err == nil || !strings.Contains(err.Error(), ".HookResultPath") {
		t.Errorf("CheckDeclared no result = %v", err)
	}
	gate := p
	gate.Prompt = "gate-field"
	if err := s.CheckDeclared(gate); err == nil || !strings.Contains(err.Error(), ".HookResultPath") {
		t.Errorf("CheckDeclared with a gate's result field = %v", err)
	}
	for _, f := range DeclaredFixtures(p) {
		if f.Data.HookResultPath == "" || f.Data.Extra["depth"] != "deep" {
			t.Errorf("fixture %s = %+v", f.Name, f.Data)
		}
	}
}
