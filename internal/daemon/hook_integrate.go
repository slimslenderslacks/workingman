package daemon

import (
	"slices"
	"strings"

	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
)

// Project hooks at after_integrate (docs/proposals/agent-extensibility.md
// M.2). Once afterCommitSession has stamped a task committed and finished it,
// a project with pipeline.after_integrate queues the task for its hooks
// (queueIntegrateHooks). The hooks are informational, a release-notes or
// docs agent: the work is already on the branch, so they cannot fail the
// task, block the project or hold anything back. Their verdicts, and every
// way a hook can fail to give one, are only recorded in the state file and
// the audit log.
//
// The hooks run in order, one at a time, for one integrated task at a time,
// in the control dir like after_plan hooks (launchHook), with the task's
// name as Data.HookTask. State is <orch dir>/hooks/after_integrate.yaml:
// the task being run for (Task), the tasks integrated since (Queue), and an
// entry per hook kind (pending, running, pass or fail). The run holds the
// point's own reservation (beginHooks), so it never delays an after_plan or
// before_idle run, and it waits while a planner, the bare-slot agent or
// another point's hooks work in the control dir, whose .orch files every one
// of them is launched through (integrateHooksWait). Each of those ends
// resumes it (hookSessionEnded, dispatchProject).

// afterIntegrateHooks are the project's after_integrate hooks in run order
// (pipelineHooks).
func afterIntegrateHooks(p *project.Project) []string {
	if p == nil || p.Pipeline == nil {
		return nil
	}
	return pipelineHooks(p.Pipeline.AfterIntegrate)
}

// nextUnjudged is the first of kinds with no pass or fail entry yet ("" when
// every one has had its say): an after_integrate hook's next to run.
func (s *hookState) nextUnjudged(kinds []string) string {
	for _, k := range kinds {
		if e := s.entry(k); e == nil || (e.Result != runner.HookPass && e.Result != runner.HookFail) {
			return k
		}
	}
	return ""
}

// queueIntegrateHooks queues the task just integrated for the project's
// after_integrate hooks, and runs them unless they are running already.
// Called by afterCommitSession once the task is committed and finished. A
// task already queued is not queued twice.
func (d *Daemon) queueIntegrateHooks(projectPath string, p *project.Project, taskName string) {
	if d.runner == nil || len(afterIntegrateHooks(p)) == 0 {
		return
	}
	queued := false
	if err := d.updateHookState(projectPath, hookAfterIntegrate, func(s *hookState) bool {
		if s.Task == taskName || slices.Contains(s.Queue, taskName) {
			return false
		}
		s.Queue = append(s.Queue, taskName)
		queued = true
		return true
	}); err != nil {
		d.audit.Log("hook_state_error", "path", projectPath, "point", hookAfterIntegrate, "err", err.Error())
		return
	}
	if queued {
		d.audit.Log("integrate_hooks_queued", "path", projectPath, "task", taskName)
	}
	d.resumeIntegrateHooks(projectPath)
}

// resumeIntegrateHooks runs the project's after_integrate hooks when a task
// is owed them and nothing is running them: what a commit, a restart (after
// releaseOrphanedHooks), a `:start`, a finished cleanup and the end of
// whatever they waited for leave behind. It does nothing on a pre-empted
// project or while the control dir is busy (integrateHooksWait).
func (d *Daemon) resumeIntegrateHooks(projectPath string) {
	if d.runner == nil || d.hooksInFlight(projectPath, hookAfterIntegrate) {
		return
	}
	p, err := project.Load(projectPath)
	if err != nil || len(afterIntegrateHooks(p)) == 0 {
		return
	}
	s := d.pointState(projectPath, hookAfterIntegrate)
	if s.Task == "" && len(s.Queue) == 0 {
		return
	}
	if p.Cleanup || d.isStopped(projectPath) || d.integrateHooksWait(projectPath) != "" {
		return
	}
	if !d.beginHooks(projectPath, hookAfterIntegrate) {
		return
	}
	d.audit.Log("integrate_hooks_resumed", "path", projectPath, "task", s.Task, "queued", strings.Join(s.Queue, ","))
	d.runNextIntegrateHook(projectPath)
}

// integrateHooksWait names what an after_integrate hook must wait for before
// it launches: another agent working in the project's control dir (a
// planner, the bare slot's project or review agent, the after_plan or
// before_idle hooks). "" when it may launch.
func (d *Daemon) integrateHooksWait(projectPath string) string {
	switch {
	case d.planningInFlight(projectPath):
		return "planning"
	case d.hooksInFlight(projectPath, hookAfterPlan):
		return hookAfterPlan
	case d.hooksInFlight(projectPath, hookBeforeIdle):
		return hookBeforeIdle
	case d.hasSession(projectPath):
		return "main slot"
	}
	return ""
}

// runNextIntegrateHook launches the next after_integrate hook owed: the
// current task's first hook without a verdict, else the queue head's first.
// A task whose hooks have all had their say leaves the state; a drained
// queue ends the run. A hook that cannot run, or cannot launch, is recorded
// as a fail and the next one is tried. The caller holds the run's
// reservation; every path that ends the run releases it, and a pre-empted
// project or a busy control dir ends it with the state left as it is, for
// resumeIntegrateHooks.
func (d *Daemon) runNextIntegrateHook(projectPath string) {
	for {
		if d.gatePreempted(projectPath) != "" {
			d.endHooks(projectPath, hookAfterIntegrate)
			return
		}
		if wait := d.integrateHooksWait(projectPath); wait != "" {
			d.endHooks(projectPath, hookAfterIntegrate)
			d.audit.Log("integrate_hooks_waiting", "path", projectPath, "for", wait)
			return
		}
		p, err := project.Load(projectPath)
		if err != nil {
			d.endHooks(projectPath, hookAfterIntegrate)
			d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
			return
		}
		kinds := afterIntegrateHooks(p)
		var taskName, kind string
		var done []string
		if err := d.updateHookState(projectPath, hookAfterIntegrate, func(s *hookState) bool {
			changed := false
			for {
				if s.Task != "" {
					if kind = s.nextUnjudged(kinds); kind != "" {
						taskName = s.Task
						return changed
					}
					done = append(done, s.Task)
					s.Task, s.Hooks = "", nil
					changed = true
				}
				if len(s.Queue) == 0 {
					return changed
				}
				s.Task, s.Queue = s.Queue[0], s.Queue[1:]
				s.Hooks = make([]hookEntry, len(kinds))
				for i, k := range kinds {
					s.Hooks[i] = hookEntry{Kind: k, Result: hookPending}
				}
				changed = true
			}
		}); err != nil {
			d.audit.Log("hook_state_error", "path", projectPath, "point", hookAfterIntegrate, "err", err.Error())
			d.endHooks(projectPath, hookAfterIntegrate)
			return
		}
		for _, t := range done {
			d.audit.Log("integrate_hooks_done", "path", projectPath, "task", t)
		}
		if kind == "" {
			d.endHooks(projectPath, hookAfterIntegrate)
			return
		}
		k, err := d.projectHookKind(kind)
		if err != nil {
			d.integrateHookUnusable(projectPath, kind, err)
			continue
		}
		next := false
		d.launchHook(projectPath, p, k, hookAfterIntegrate, taskName,
			func(why string) {
				d.integrateHookFailed(projectPath, kind, why)
				next = true
			},
			func(error) { d.endHooks(projectPath, hookAfterIntegrate) },
			func(plan runner.Plan, version string, timedOut bool, waitErr error) {
				d.afterIntegrateHookSession(projectPath, plan, version, timedOut, waitErr)
			})
		if !next {
			return
		}
	}
}

// afterIntegrateHookSession is an after_integrate hook session's end
// callback: it records the hook's verdict, or why it gave none, and runs the
// next hook. Nothing it reads can fail the task or block the project.
func (d *Daemon) afterIntegrateHookSession(projectPath string, plan runner.Plan, version string, timedOut bool, waitErr error) {
	kind := plan.Kind.String()
	if why := d.gatePreempted(projectPath); why != "" {
		d.preemptHook(projectPath, hookAfterIntegrate, kind, why)
		return
	}
	res, why := d.readHookVerdict(plan, runner.AfterIntegrateResults, timedOut, waitErr)
	if why != "" {
		d.integrateHookFailed(projectPath, kind, why)
		d.runNextIntegrateHook(projectPath)
		return
	}
	now := d.clock()
	if err := d.updateHookState(projectPath, hookAfterIntegrate, func(s *hookState) bool {
		s.set(kind, res.Result, version, &now, res.Summary)
		return true
	}); err != nil {
		d.audit.Log("hook_state_error", "path", projectPath, "point", hookAfterIntegrate, "err", err.Error())
	}
	event := "hook_passed"
	if res.Result == runner.HookFail {
		event = "hook_fail_reported"
	}
	d.audit.Log(event, "path", projectPath, "point", hookAfterIntegrate, "kind", kind,
		"task", plan.HookTask, "prompt", version, "summary", res.Summary)
	d.runNextIntegrateHook(projectPath)
}

// integrateHookFailed records an after_integrate hook that gave no verdict
// (it could not launch, or ended without a readable result) as a fail with
// why. Informational only: the hook does not run again for this task.
func (d *Daemon) integrateHookFailed(projectPath, kind, why string) {
	d.recordIntegrateFail(projectPath, kind, why)
	d.audit.Log("hook_failed", "path", projectPath, "point", hookAfterIntegrate, "kind", kind,
		"task", d.pointState(projectPath, hookAfterIntegrate).Task, "err", why)
}

// integrateHookUnusable records an after_integrate hook the pipeline names
// but that cannot run (projectHookKind's error) as a fail. Unlike at the
// other hook points it does not block the project: an after_integrate hook
// cannot hold anything back.
func (d *Daemon) integrateHookUnusable(projectPath, kind string, err error) {
	d.recordIntegrateFail(projectPath, kind, "cannot run: "+err.Error())
	d.audit.Log("hook_kind_unusable", "path", projectPath, "point", hookAfterIntegrate, "kind", kind,
		"task", d.pointState(projectPath, hookAfterIntegrate).Task, "err", err.Error())
}

// recordIntegrateFail sets kind's after_integrate entry to fail with summary.
func (d *Daemon) recordIntegrateFail(projectPath, kind, summary string) {
	now := d.clock()
	if err := d.updateHookState(projectPath, hookAfterIntegrate, func(s *hookState) bool {
		s.set(kind, runner.HookFail, "", &now, summary)
		return true
	}); err != nil {
		d.audit.Log("hook_state_error", "path", projectPath, "point", hookAfterIntegrate, "err", err.Error())
	}
}
