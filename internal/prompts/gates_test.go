package prompts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
)

// gateGoldenCases are the fixtures pinned by testdata/<kind>_<name>.golden
// (go test -update rewrites them): the prompts a task gate's results reach
// (docs/proposals/agent-extensibility.md M.3).
var gateGoldenCases = []struct {
	kind agent.Kind
	name string
}{
	{agent.TaskAgent, "gate-findings"},
	{agent.WolfAgent, "gated-tasks"},
	{agent.PlanningAgent, "task-gates"},
}

func TestRenderGateGolden(t *testing.T) {
	for _, c := range gateGoldenCases {
		out, err := Render(c.kind, fixture(t, c.kind, c.name))
		if err != nil {
			t.Fatalf("%s %s: Render: %v", c.kind, c.name, err)
		}
		golden := filepath.Join("testdata", c.kind.String()+"_"+c.name+".golden")
		if *updateGolden {
			if err := os.WriteFile(golden, []byte(out), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(golden)
		if err != nil {
			t.Fatalf("%v (run go test ./internal/prompts -run GateGolden -update)", err)
		}
		if out != string(want) {
			t.Errorf("%s %s differs from %s:\n%s", c.kind, c.name, golden, out)
		}
	}
}

// A retry a gate caused names the gate and carries its summary and findings,
// with the instruction to address them and report success again.
func TestRenderTaskGateFindings(t *testing.T) {
	out, err := Render(agent.TaskAgent, GateFindingsData())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"This run is a re-run: gate `security-review` failed your last attempt.",
		"Gate `security-review`: the new handler logs the bearer token",
		"Its findings:\n\ngateway/api/handler.go:42 logs r.Header[\"Authorization\"]",
		"Address them, commit, and report success again.",
		"every gate runs\nagain",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// Several failed gates are all named; one without findings shows its summary
// only.
func TestRenderTaskGateFindingsSeveral(t *testing.T) {
	d := GateFindingsData()
	d.GateFindings = append(d.GateFindings, GateReport{Kind: "test-coverage", Result: "fail", Summary: "no tests"})
	out, err := Render(agent.TaskAgent, d)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"gate `security-review` and gate `test-coverage` failed your last attempt",
		"task gates reviewed",
		"Gate `test-coverage`: no tests\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Count(out, "Its findings:") != 1 {
		t.Errorf("want one findings section:\n%s", out)
	}
}

// The legacy (shared workspace) task gets the findings too, without being told
// to commit.
func TestRenderTaskGateFindingsLegacy(t *testing.T) {
	out, err := Render(agent.TaskAgent, fixture(t, agent.TaskAgent, "gate-findings-legacy"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "gate `test-coverage` failed your last attempt") ||
		!strings.Contains(out, "Address them and report success again.") {
		t.Errorf("legacy prompt lacks the gate findings:\n%s", out)
	}
	if strings.Contains(out, "commit, and report") || strings.Contains(out, "worktree") {
		t.Errorf("legacy prompt tells the agent to commit or mentions worktrees:\n%s", out)
	}
}

// Without gate findings the task prompt says nothing about gates.
func TestRenderTaskNoGateFindings(t *testing.T) {
	for _, f := range Fixtures(agent.TaskAgent) {
		if len(f.Data.GateFindings) > 0 {
			continue
		}
		out, err := Render(agent.TaskAgent, f.Data)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, "gate `") || strings.Contains(out, "task gate") {
			t.Errorf("%s: prompt mentions gates:\n%s", f.Name, out)
		}
	}
}

// The wolf sees each gated task's results, with summaries, and how a gate
// fail and a gate block reach it.
func TestRenderWolfGatedTasks(t *testing.T) {
	out, err := Render(agent.WolfAgent, GatedTasksData())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"These tasks have gate results on",
		"  - api (failed, /ws/tasks/api.yaml): `security-review` pass, `test-coverage` fail\n",
		"      `test-coverage`: no tests for the new handler\n",
		"  - ui (success, /ws/tasks/ui.yaml): `security-review` block, `test-coverage` pending\n",
		"      `security-review`: needs a human decision on the CSP change\n",
		"Never edit `gates:` yourself",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	out, err = Render(agent.WolfAgent, WolfData())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "task gates") {
		t.Errorf("wolf without gated tasks mentions gates:\n%s", out)
	}
}

// The planner is told the configured gates, in order, so it sizes tasks for
// them; without gates the prompt is unchanged (the planning golden files).
func TestRenderPlanningTaskGates(t *testing.T) {
	out, err := Render(agent.PlanningAgent, fixture(t, agent.PlanningAgent, "task-gates"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"This project runs task gates",
		"`security-review`, `test-coverage`.",
		"Size tasks for the gates",
		"never write\n`gates:` on a task",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	out, err = Render(agent.PlanningAgent, fixture(t, agent.PlanningAgent, "first-plan"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "task gates") {
		t.Errorf("planning without gates mentions them:\n%s", out)
	}
}

// The toolchain guidance appears only when the sandbox is a dynamic-toolchain
// one.
func TestRenderTaskDynamicToolchain(t *testing.T) {
	on, err := Render(agent.TaskAgent, fixture(t, agent.TaskAgent, "dynamic-toolchain"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"nix profile install nixpkgs#<attr>",
		"`.workingman-toolchain.yaml` at\nthe root of the repo it concerns",
		"orch toolchain add --repo <repo-dir> <attr>...",
		"Commit that file",
		"exempt from any\ninstruction in the task that restricts what you may change",
		"nix profile list",
		"must still leave that change in the worktree",
	} {
		if !strings.Contains(on, want) {
			t.Errorf("missing %q in:\n%s", want, on)
		}
	}
	off, err := Render(agent.TaskAgent, WorktreeData())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(off, "nix profile") || strings.Contains(off, "workingman-toolchain") {
		t.Errorf("toolchain guidance without DynamicToolchain:\n%s", off)
	}
}

// The commit agent is told about the toolchain file only when dynamic
// toolchains are on; off, its prompt is the one from before the feature.
func TestRenderCommitDynamicToolchain(t *testing.T) {
	on, err := Render(agent.CommitAgent, fixture(t, agent.CommitAgent, "dynamic-toolchain"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"workingman-toolchain.yaml",
		"even when the task made no",
		"sorted `packages:`",
	} {
		if !strings.Contains(on, want) {
			t.Errorf("missing %q in:\n%s", want, on)
		}
	}
	for _, name := range []string{"worktree", "legacy"} {
		off, err := Render(agent.CommitAgent, fixture(t, agent.CommitAgent, name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(off, "toolchain") {
			t.Errorf("%s: toolchain guidance without DynamicToolchain:\n%s", name, off)
		}
	}
}
