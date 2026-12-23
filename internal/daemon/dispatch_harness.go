package daemon

import (
	"fmt"
	"slices"
	"strings"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/taskgraph"
)

// How a project-scoped agent picks its harness
// (docs/proposals/agent-extensibility.md I.2), first match wins, as far as
// its kind's profile Harness policy allows (agent.HarnessFromTask: 1, 2, 4;
// agent.HarnessFromProject: 2, 4; agent.HarnessFixed: 4):
//
//  1. the task's `harness:` (task and commit agents; the commit agent
//     inherits the task's, so a verify: check runs on the same tool chain);
//  2. the project's `harness:` (task, commit, planning, and the wolf when it
//     runs in a sandbox);
//  3. the kind's harness (reserved for declared kinds, which have none yet);
//  4. the daemon default, "" here (task.HarnessDefault in the runner).
//
// Review, archive and the project agent keep the daemon default; so do the
// persistent daemon-owned agents, which have no project. Names are checked
// against the registry before launch (knownHarness), not at launch.

// knownHarness reports whether name is in the runner's harness registry. A
// blank name (the default) and a daemon without a runner accept anything. It
// checks membership only: a built-in that cannot launch here (claude-acp with
// neither --acp-image nor --acp-kit) still fails the launch as before.
func (d *Daemon) knownHarness(name string) error {
	name = strings.TrimSpace(name)
	if name == "" || d.runner == nil {
		return nil
	}
	names := d.runner.Registry().Names()
	if slices.Contains(names, name) {
		return nil
	}
	return fmt.Errorf("unknown harness %q (available: %s)", name, strings.Join(names, ", "))
}

// kindHarness is the harness a launch of kind for project p (and task t, nil
// for a kind not bound to a task) picks under its profile's Harness policy.
func kindHarness(kind agent.Kind, p *project.Project, t *task.Task) string {
	switch kind.Profile().Harness {
	case agent.HarnessFromTask:
		if t != nil {
			return t.EffectiveHarness(p.Harness)
		}
		return task.PickHarness(p.Harness)
	case agent.HarnessFromProject:
		return task.PickHarness(p.Harness)
	}
	return ""
}

// taskHarness is the harness t's task and commit agents launch under.
func taskHarness(p *project.Project, t *task.Task) string {
	return kindHarness(agent.TaskAgent, p, t)
}

// planningHarness is the planning agent's harness: the project's. Planning
// ignores task harnesses, since it is not running a task.
func planningHarness(p *project.Project) string {
	return kindHarness(agent.PlanningAgent, p, nil)
}

// wolfHarness is the wolf's harness: the project's when the wolf runs in a
// sandbox and the registry knows it, else the daemon default. The host-path
// wolf has no image, and a wolf summoned for an unknown project harness
// must still start so it can fix it.
func (d *Daemon) wolfHarness(projectPath string, p *project.Project) string {
	h := kindHarness(agent.WolfAgent, p, nil)
	if h == "" || d.runner == nil || !d.runner.UsesACP(agent.WolfAgent) {
		return ""
	}
	if err := d.knownHarness(h); err != nil {
		d.audit.Log("wolf_harness_default", "path", projectPath, "harness", h, "err", err.Error())
		return ""
	}
	return h
}

// projectHarnessProblem is the blocked_reason for a project whose `harness:`
// the registry does not know, or "" when it is fine.
func (d *Daemon) projectHarnessProblem(p *project.Project) string {
	if err := d.knownHarness(p.Harness); err != nil {
		return fmt.Sprintf("project harness: %v", err)
	}
	return ""
}

// harnessBlockReason is the blocked_reason for a task graph with a task that
// can still launch (not committed) under a harness the registry does not
// know: a task's own unknown harness, or the project's, which every task
// without one inherits. "" when nothing would fail.
func (d *Daemon) harnessBlockReason(p *project.Project, g *taskgraph.Graph) string {
	var reasons []string
	for _, he := range g.HarnessErrors() {
		if he.Task.Status == task.StatusCommitted {
			continue
		}
		reasons = append(reasons, fmt.Sprintf("task %q: %v", he.Task.Name, he.Err))
	}
	if why := d.projectHarnessProblem(p); why != "" {
		for _, t := range g.Tasks() {
			if t.Status != task.StatusCommitted && strings.TrimSpace(t.Harness) == "" {
				reasons = append(reasons, why)
				break
			}
		}
	}
	return strings.Join(reasons, "; ")
}
