package runner

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/task"
)

func TestHookResultPath(t *testing.T) {
	if got, want := HookResultPath("/orch/s/project.yaml", "after_plan", "critic"), "/orch/s/hooks/after_plan/critic.yaml"; got != want {
		t.Errorf("HookResultPath = %q, want %q", got, want)
	}
	if got := HookResultPath("", "after_plan", "critic"); got != "" {
		t.Errorf("HookResultPath without a project = %q", got)
	}
}

func TestReadHookResult(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		p := filepath.Join(dir, "r.yaml")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	r, err := ReadHookResult(write("result: revise\nsummary: |\n  too large\n  more\ncritique: split api\n"), AfterPlanResults)
	if err != nil || r.Result != HookRevise || r.Summary != "too large" || r.Critique != "split api" {
		t.Errorf("ReadHookResult = %+v, %v", r, err)
	}
	long := strings.Repeat("x", task.MaxGateFindings+100)
	if r, err := ReadHookResult(write("result: revise\ncritique: "+long+"\n"), AfterPlanResults); err != nil || len(r.Critique) > task.MaxGateFindings {
		t.Errorf("critique not capped: %d bytes, %v", len(r.Critique), err)
	}
	if _, err := ReadHookResult(filepath.Join(dir, "missing.yaml"), AfterPlanResults); !errors.Is(err, ErrNoHookResult) {
		t.Errorf("missing file: err = %v, want ErrNoHookResult", err)
	}
	for _, bad := range []string{"result: fail\n", "result: running\n", "summary: no verdict\n", "result: [\n"} {
		if _, err := ReadHookResult(write(bad), AfterPlanResults); err == nil || errors.Is(err, ErrNoHookResult) {
			t.Errorf("ReadHookResult(%q) err = %v, want an invalid-result error", bad, err)
		}
	}
}

// A project hook works in the control dir, writable for its result file, and
// mounts the source worktree read-only (K.2); planning's stays read-write.
func TestHookSandboxWorkspaces(t *testing.T) {
	k := declaredKind(t, "critic", "name: critic\nshape: project-hook\nprompt: critic\n")
	p := Plan{Kind: k, ProjectPath: "/orch/s/project.yaml"}
	got := sandboxWorkspaces(p, "/orch/s", "/ws/feat")
	if want := []string{"/orch/s", "/ws/feat:ro"}; !slices.Equal(got, want) {
		t.Errorf("hook workspaces = %v, want %v", got, want)
	}
	p.Kind = agent.PlanningAgent
	if got, want := sandboxWorkspaces(p, "/orch/s", "/ws/feat"), []string{"/orch/s", "/ws/feat"}; !slices.Equal(got, want) {
		t.Errorf("planning workspaces = %v, want %v", got, want)
	}
	if got := SandboxNameFor(k, "/orch/s/project.yaml", ""); got != "s-hook-critic" {
		t.Errorf("hook sandbox = %q", got)
	}
}

// A hook's template sees its result path and its kind file's extra; the
// planner sees the critique a hook sent its plan back with.
func TestHookPromptData(t *testing.T) {
	k := declaredKind(t, "critic", "name: critic\nshape: project-hook\nprompt: critic\nextra:\n  depth: deep\n")
	r := &Runner{}
	d := r.PromptData(Plan{Kind: k, HookResultPath: "/orch/s/hooks/after_plan/critic.yaml"}, "/orch/s", "/ws/feat")
	if d.HookResultPath != "/orch/s/hooks/after_plan/critic.yaml" || d.Extra["depth"] != "deep" || d.Worktree != "/ws/feat" {
		t.Errorf("PromptData = result %q extra %v worktree %q", d.HookResultPath, d.Extra, d.Worktree)
	}
	c := &prompts.PlanCritique{Kind: "critic", Summary: "too large"}
	if d := r.PromptData(Plan{Kind: agent.PlanningAgent, Critique: c}, "/orch/s", ""); d.Critique != c {
		t.Errorf("planning Critique = %+v", d.Critique)
	}
}
