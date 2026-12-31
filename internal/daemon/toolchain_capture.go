package daemon

import (
	"context"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
)

// captureToolchain runs when a task agent has ended at success, before its
// gates or the commit agent: it records the packages the task installed in its
// sandbox into the toolchain file of the repo it worked in
// (runner.CaptureToolchain), left uncommitted in the task worktree for the
// commit agent. It does nothing without dynamic toolchains. A failure is
// logged by the runner and never fails the task. The sandbox the launch kept
// for this (launchTaskAgent) is removed afterwards unless the task asked to
// save it.
func (d *Daemon) captureToolchain(projectPath string, p *project.Project, t *task.Task) {
	if d.runner == nil {
		return
	}
	plan := runner.Plan{
		Kind:         agent.TaskAgent,
		ProjectPath:  projectPath,
		TaskName:     t.Name,
		TaskPath:     t.Path,
		Repos:        workspaceReposFor(p),
		TaskWorktree: t.Worktree,
		TaskBase:     t.Base,
		Harness:      taskHarness(p, t),
		Toolchain:    t.Toolchain,
	}
	if !d.runner.CapturesToolchain(plan) {
		return
	}
	ctx, cancel := context.WithTimeout(d.ctx, 5*time.Minute)
	defer cancel()
	added, dir := d.runner.CaptureToolchain(ctx, plan)
	if len(added) > 0 {
		d.audit.Log("toolchain_captured", "task", t.Name, "repo", dir, "packages", strings.Join(added, ","))
	}
	if !t.SaveSandbox {
		d.runner.EndToolchainCapture(ctx, plan)
	}
}
