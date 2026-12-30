package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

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

// embeddedSourcePrefix starts the source of a template from the embedded
// defaults (prompts.EmbeddedLayer): embedded@<orch version>.
const embeddedSourcePrefix = "embedded@"

// promptSourcesCustom reports whether any of a render's sources, each
// "<template>:<source>" (runner.SessionPrompt.Sources), is not embedded: the
// "custom prompt" of proposal R.
func promptSourcesCustom(sources []string) bool {
	for _, src := range sources {
		_, from, _ := strings.Cut(src, ":")
		if !strings.HasPrefix(from, embeddedSourcePrefix) {
			return true
		}
	}
	return false
}

// sessionPromptCustom reports whether a session's prompt is not
// embedded-only: from its sources when the daemon rendered it, else (an
// adopted session knows only its version) from the prompt history.
func (d *Daemon) sessionPromptCustom(sp runner.SessionPrompt) bool {
	if len(sp.Sources) > 0 {
		return promptSourcesCustom(sp.Sources)
	}
	if sp.Version == "" {
		return false
	}
	return d.promptVersionCustom(sp.Version)
}

// promptVersionCustom reports whether the stored version (full or short)
// in the prompt history has a template that is not embedded. A version the
// history does not hold, or a daemon that keeps none, reads as false. A
// stored version never changes, so the answer is cached.
func (d *Daemon) promptVersionCustom(version string) bool {
	if v, ok := d.prompts.custom.Load(version); ok {
		return v.(bool)
	}
	if d.prompts.cfg == nil || d.prompts.cfg.HistoryDir == "" {
		return false
	}
	entry, err := prompts.ReadHistory(d.prompts.cfg.HistoryDir, version)
	if err != nil {
		return false
	}
	custom := false
	for _, f := range entry.Files {
		if !strings.HasPrefix(f.Source, embeddedSourcePrefix) {
			custom = true
		}
	}
	d.prompts.custom.Store(version, custom)
	return custom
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
			plan.FetchBase = t.FetchBase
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
