package prompts

import (
	"errors"
	"fmt"
	"strings"

	"github.com/slimslenderslacks/work/internal/agent"
)

// CheckDeclared is the agent registry's prompt check for a declared kind
// (agent.Registry.CheckPrompt, docs/proposals/agent-extensibility.md K.2):
// the kind's template (p.Template()) must be in the store's current set,
// reach every field the shape requires (a task gate's .GateResultPath; an
// error, not a warning: a gate that cannot be told where to write its result
// always fails), and render against the shape's fixtures with the kind's
// Extra. Unlike a built-in's, a declared kind's template has no embedded
// default: it lives in a --prompts-dir layer.
func (s *Store) CheckDeclared(p agent.Profile) error {
	set := s.current()
	name := p.Template() + ".tmpl"
	if set.root.Lookup(name) == nil {
		return fmt.Errorf("prompts: no template %s in the prompt set", name)
	}
	refs := reachableFields(set.root, name)
	var missing []string
	for _, field := range p.Requires {
		if !refs[strings.TrimPrefix(field, ".")] {
			missing = append(missing, field)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("prompt_contract_error kind=%s template=%s source=%s: required field %s is unreachable",
			p.Name, name, set.sources[name], strings.Join(missing, ", "))
	}
	var errs []error
	for _, f := range DeclaredFixtures(p) {
		if _, err := set.execute(name, f.Data); err != nil {
			errs = append(errs, fmt.Errorf("fixture %s/%s: %w", p.Name, f.Name, err))
		}
	}
	return errors.Join(errs...)
}

// DeclaredFixtures are the fixture Data a declared kind's template is
// checked against: the Data of the built-in whose shape it borrows (a task
// gate's the task agent's, a project hook's planning's), plus the shape's own
// fields and the kind's Extra.
func DeclaredFixtures(p agent.Profile) []Fixture {
	switch p.Shape {
	case agent.ShapeTaskGate:
		first := GateData(p.Extra)
		retry := GateData(p.Extra)
		retry.Attempt = 1
		legacy := Data{Workspace: "/ws", Branch: "feat/x", TaskPath: "/t.yaml", TaskName: "t",
			GateResultPath: "/orch/p/gates/t/" + p.Name + ".yaml", Extra: p.Extra}
		return []Fixture{{"worktree", first}, {"retry", retry}, {"legacy", legacy}}
	case agent.ShapeProjectHook:
		bare := Data{Workspace: "/ws", ProjectPath: "/ws/project.yaml", TasksDir: "/ws/tasks",
			HookResultPath: "/ws/hooks/after_plan/" + p.Name + ".yaml", HookPoint: "after_plan", Extra: p.Extra}
		return []Fixture{
			{"after-plan", HookData(p.Name, p.Extra)},
			{"after-integrate", HookDataAt("after_integrate", p.Name, p.Extra)},
			{"before-idle", HookDataAt("before_idle", p.Name, p.Extra)},
			{"no-worktree", bare},
		}
	}
	return []Fixture{{"zero", Data{Extra: p.Extra}}}
}

// GateData is a task gate's Data: a worktree task's fields (WorktreeData)
// with the result file and the kind's extra.
func GateData(extra map[string]any) Data {
	d := WorktreeData()
	d.GateResultPath = "/orch/p/gates/api/security-review.yaml"
	d.Extra = extra
	return d
}

// HookData is a project hook's Data at after_plan (HookDataAt).
func HookData(kind string, extra map[string]any) Data {
	return HookDataAt("after_plan", kind, extra)
}

// HookDataAt is a project hook's Data at hook point: a planning run's fields
// (PlanningData) with the point, its result file, the kind's extra and, at
// after_integrate, the task just integrated.
func HookDataAt(point, kind string, extra map[string]any) Data {
	d := PlanningData(Data{})
	d.HookResultPath = "/orch/p/hooks/" + point + "/" + kind + ".yaml"
	d.HookPoint = point
	if point == "after_integrate" {
		d.HookTask = "api"
	}
	d.Extra = extra
	return d
}
