package daemon

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/worktree"
)

// PromptResolution serves GET /prompts (api.Prompts): where each template of
// the store launches render from resolves, the layer and version that
// `orch prompts which` prints (docs/proposals/agent-extensibility.md X.6).
// It is read-only, and names host paths only: the prompt dirs and their
// files, never their content.
func (s apiSource) PromptResolution(context.Context) (any, error) {
	return s.d.PromptStore().Resolve(), nil
}

// TaskLaunchData is the template data a launch of kind (the task or the
// commit agent) for the task file at taskPath would render with, built the
// way dispatch builds the launch's plan, without launching anything or
// touching a workspace: what `orch prompts render <kind> --task <path>`
// renders. The task's project.yaml is the one beside its tasks/ dir. The
// working dir is a task agent's worktree (the one on record, else the one
// dispatch would cut under workspace), else workspace, the shared workspace, which only the daemon's workspace manager
// provisions; "" leaves it unknown.
func TaskLaunchData(kind agent.Kind, taskPath, workspace string) (prompts.Data, error) {
	if kind != agent.TaskAgent && kind != agent.CommitAgent {
		return prompts.Data{}, fmt.Errorf("a %s launch is not built from a task file (only task and commit are)", kind)
	}
	abs, err := filepath.Abs(taskPath)
	if err != nil {
		return prompts.Data{}, err
	}
	t, err := task.Load(abs)
	if err != nil {
		return prompts.Data{}, err
	}
	tasksDir := filepath.Dir(abs)
	projectPath := filepath.Join(filepath.Dir(tasksDir), "project.yaml")
	p, err := project.Load(projectPath)
	if err != nil {
		return prompts.Data{}, fmt.Errorf("the task's project: %w", err)
	}
	plan := runner.Plan{
		Kind:        kind,
		Branch:      p.Branch,
		Repos:       workspaceReposFor(p),
		ProjectPath: projectPath,
		TasksDir:    tasksDir,
		TaskPath:    t.Path,
		TaskName:    t.Name,
		Harness:     taskHarness(p, t),
		Touches:     t.Touches,
		Areas:       t.Areas,
	}
	workingDir := workspace
	switch kind {
	case agent.TaskAgent:
		// Dispatch cuts the task's worktree, or reuses the one on record
		// (prepareTaskWorktree).
		root, branch := t.Worktree, t.TaskBranch
		if root == "" && workspace != "" {
			root = worktree.Root(workspace, t.Name)
		}
		if branch == "" {
			branch = worktree.BranchName(p.Branch, t.Name)
		}
		if root != "" {
			workingDir = root
			plan.TaskWorktree, plan.TaskBranch, plan.TaskBase = root, branch, t.Base
			plan.Attempt = t.Attempts
			plan.Resumed = t.Worktree != ""
			plan.Integration = t.Integration
		}
		plan.GateFindings = failedGates(t)
	case agent.CommitAgent:
		if t.Worktree != "" {
			plan.TaskWorktree, plan.TaskBranch, plan.TaskBase = t.Worktree, t.TaskBranch, t.Base
		}
		plan.Verify = p.Verify
	}
	var r runner.Runner
	return r.PromptData(plan, workingDir, ""), nil
}
