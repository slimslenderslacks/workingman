package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/taskgraph"
)

// Project hooks at before_idle (docs/proposals/agent-extensibility.md M.2).
// When a scheduling pass finds every task committed and would complete the
// project (transitionProjectComplete), a project with pipeline.before_idle
// runs its hooks first (idleHooksDecision). They run in order, one at a
// time, in the control dir like after_plan hooks (launchHook). The status
// stays where it is throughout; progress is <orch dir>/hooks/before_idle.yaml,
// written only by the daemon: an entry per hook kind (pending, running, pass
// or fail) and the fingerprint of the committed graph they judge, so a graph
// that has changed since is judged afresh.
//
// Outcomes: pass runs the next hook and, after the last, completes the
// project (idle, or idle and watching its PR); the state keeps the passes on
// that graph. fail
// lists new tasks in the result file: the daemon writes them as ready tasks
// and the project stays (or goes back to) working, the same as the review
// agent turning PR feedback into tasks; when they are committed the hooks
// judge the project again. The rounds of tasks are bounded by maxIdleRounds
// since the hooks last passed. A fail that lists no usable task, a hook
// that ends without a readable result, whose sandbox broke or that timed
// out, and a hook the pipeline names that cannot run block the project, the
// entry left unjudged so the hook runs again once the project is unblocked.

// maxIdleRounds is how many times in a row before_idle hooks may fail the
// project with new tasks before the next fail blocks it instead: a hook that
// keeps finding work the task agents do not settle needs a human.
const maxIdleRounds = 3

// hookSourceKind is the task Source.Kind of a task a before_idle hook asked
// for; its Ref is the hook's kind.
const hookSourceKind = "hook"

// beforeIdleHooks are the project's before_idle hooks in run order
// (pipelineHooks).
func beforeIdleHooks(p *project.Project) []string {
	if p == nil || p.Pipeline == nil {
		return nil
	}
	return pipelineHooks(p.Pipeline.BeforeIdle)
}

// idleGraphFingerprint identifies a fully committed task graph: its task
// names, each with when it was committed. A task added, removed or committed
// again changes it.
func idleGraphFingerprint(g *taskgraph.Graph) string {
	var lines []string
	for _, t := range g.Tasks() {
		at := ""
		if t.CompletedAt != nil {
			at = t.CompletedAt.UTC().Format(time.RFC3339Nano)
		}
		lines = append(lines, t.Name+"\x00"+at)
	}
	slices.Sort(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:8])
}

// idleHooksDecision is decidePass's before_idle step for a fully committed
// graph it would complete; it runs under the scheduling lock and launches
// nothing itself. hold reports that completion must wait for the project's
// before_idle hooks, and run, when not nil, starts them (outside the lock):
// nil while a run is in flight already. hold is false when the project has
// no before_idle hooks, or they have all passed on this very graph, and the
// project completes. The passed state is kept: it is what lets a pass that
// raced the completion complete too (a no-op) rather than run the hooks
// again, and a graph that changes (new tasks, a re-plan, a task committed
// again) changes the fingerprint.
func (d *Daemon) idleHooksDecision(projectPath string, p *project.Project, g *taskgraph.Graph) (run func(), hold bool) {
	kinds := beforeIdleHooks(p)
	if d.runner == nil || len(kinds) == 0 {
		return nil, false
	}
	if d.hooksInFlight(projectPath, hookBeforeIdle) {
		return nil, true
	}
	fp := idleGraphFingerprint(g)
	if s := d.pointState(projectPath, hookBeforeIdle); s.Graph == fp && s.next(kinds) == "" {
		return nil, false
	}
	return func() { d.startIdleHooks(projectPath, p, fp) }, true
}

// startIdleHooks takes the project's before_idle run and runs its hooks on
// the committed graph fp. A state on another graph starts afresh, every
// entry pending; one on the same graph (the run was interrupted: a restart,
// a stop, a block a human lifted) keeps the hooks that passed. Every hook
// kind is checked first, so a missing or invalid one blocks the project
// before any hook runs.
func (d *Daemon) startIdleHooks(projectPath string, p *project.Project, fp string) {
	if !d.beginHooks(projectPath, hookBeforeIdle) {
		return
	}
	kinds := beforeIdleHooks(p)
	if s := d.pointState(projectPath, hookBeforeIdle); s.Graph == fp && s.next(kinds) == "" {
		// A pass that raced this one ran them already.
		d.endHooks(projectPath, hookBeforeIdle)
		return
	}
	if err := d.updateHookState(projectPath, hookBeforeIdle, func(s *hookState) bool {
		if s.Graph != fp {
			s.Graph, s.Hooks = fp, nil
		}
		hooks := make([]hookEntry, len(kinds))
		for i, k := range kinds {
			hooks[i] = hookEntry{Kind: k, Result: hookPending}
			if e := s.entry(k); e != nil && e.Result == runner.HookPass {
				hooks[i] = *e
			}
		}
		s.Hooks = hooks
		return true
	}); err != nil {
		d.audit.Log("hook_state_error", "path", projectPath, "point", hookBeforeIdle, "err", err.Error())
		d.transitionProjectBlocked(projectPath, p, "before_idle hook state save error: "+err.Error())
		d.endHooks(projectPath, hookBeforeIdle)
		return
	}
	d.audit.Log("idle_hooks_started", "path", projectPath, "hooks", strings.Join(kinds, ","), "graph", fp)
	for _, kind := range kinds {
		if _, err := d.projectHookKind(kind); err != nil {
			d.idleHookUnusable(projectPath, p, kind, err)
			return
		}
	}
	d.runNextIdleHook(projectPath, p)
}

// runNextIdleHook launches the first of the project's before_idle hooks not
// at pass, or, when they all are, ends the run and runs a completing pass,
// which completes the project if its graph is still the one they judged. The
// caller holds the run's reservation; every path that ends the run releases
// it. A project that is pre-empted (stopped, cleanup) or moved off working
// and idle ends the run with the state left as it is.
func (d *Daemon) runNextIdleHook(projectPath string, fallback *project.Project) {
	if d.gatePreempted(projectPath) != "" {
		d.endHooks(projectPath, hookBeforeIdle)
		return
	}
	p := fallback
	if cur, err := project.Load(projectPath); err == nil {
		p = cur
	}
	if p.Status != project.StatusWorking && p.Status != project.StatusIdle {
		d.endHooks(projectPath, hookBeforeIdle)
		d.audit.Log("idle_hooks_paused", "path", projectPath, "status", string(p.Status))
		return
	}
	kinds := beforeIdleHooks(p)
	kind := d.pointState(projectPath, hookBeforeIdle).next(kinds)
	if kind == "" {
		// The project has passed: the next fail starts its rounds afresh.
		if err := d.updateHookState(projectPath, hookBeforeIdle, func(s *hookState) bool {
			changed := s.Rounds != 0
			s.Rounds = 0
			return changed
		}); err != nil {
			d.audit.Log("hook_state_error", "path", projectPath, "point", hookBeforeIdle, "err", err.Error())
		}
		d.endHooks(projectPath, hookBeforeIdle)
		d.audit.Log("idle_hooks_passed", "path", projectPath, "hooks", strings.Join(kinds, ","))
		d.schedulePass(projectPath, p, passOpts{complete: true})
		return
	}
	k, err := d.projectHookKind(kind)
	if err != nil {
		d.idleHookUnusable(projectPath, p, kind, err)
		return
	}
	d.launchHook(projectPath, p, k, hookBeforeIdle, "",
		func(why string) { d.idleHookFailed(projectPath, p, kind, why) },
		func(err error) {
			d.transitionProjectBlocked(projectPath, p, "before_idle hook state save error: "+err.Error())
			d.endHooks(projectPath, hookBeforeIdle)
		},
		func(plan runner.Plan, version string, timedOut bool, waitErr error) {
			d.afterIdleHookSession(projectPath, plan, version, timedOut, waitErr)
		})
}

// afterIdleHookSession is a before_idle hook session's end callback: it reads
// the hook's result file and acts on it. A hook that ended without a usable
// verdict blocks the project, its entry back to pending.
func (d *Daemon) afterIdleHookSession(projectPath string, plan runner.Plan, version string, timedOut bool, waitErr error) {
	kind := plan.Kind.String()
	if why := d.gatePreempted(projectPath); why != "" {
		d.preemptHook(projectPath, hookBeforeIdle, kind, why)
		return
	}
	p, err := project.Load(projectPath)
	if err != nil {
		d.endHooks(projectPath, hookBeforeIdle)
		d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
		return
	}
	res, why := d.readHookVerdict(plan, runner.BeforeIdleResults, timedOut, waitErr)
	if why != "" {
		d.idleHookFailed(projectPath, p, kind, why)
		return
	}
	now := d.clock()
	if res.Result == runner.HookPass {
		if err := d.updateHookState(projectPath, hookBeforeIdle, func(s *hookState) bool {
			s.set(kind, runner.HookPass, version, &now, "")
			return true
		}); err != nil {
			d.audit.Log("hook_state_error", "path", projectPath, "point", hookBeforeIdle, "err", err.Error())
			d.transitionProjectBlocked(projectPath, p, "before_idle hook state save error: "+err.Error())
			d.endHooks(projectPath, hookBeforeIdle)
			return
		}
		d.audit.Log("hook_passed", "path", projectPath, "point", hookBeforeIdle, "kind", kind, "prompt", version)
		d.runNextIdleHook(projectPath, p)
		return
	}
	d.failIdle(projectPath, p, kind, version, now, res)
}

// failIdle acts on a before_idle hook's fail: the tasks it lists are written
// as ready tasks and the project is dispatched, staying (or going back to)
// working. The state goes back to empty but for the round count, so the
// hooks judge the project afresh once those tasks are committed. A fail
// with no usable task, or one past maxIdleRounds, blocks the project
// instead.
func (d *Daemon) failIdle(projectPath string, p *project.Project, kind, version string, now time.Time, res runner.HookResult) {
	tasks := d.hookTasks(projectPath, kind, res.Tasks)
	if len(tasks) == 0 {
		d.recordIdleFail(projectPath, kind, version, now, res.Summary)
		d.audit.Log("hook_blocked", "path", projectPath, "point", hookBeforeIdle, "kind", kind, "summary", res.Summary)
		d.transitionProjectBlocked(projectPath, p,
			fmt.Sprintf("before_idle hook %s failed the project and listed no task to fix it: %s", kind, res.Summary))
		d.endHooks(projectPath, hookBeforeIdle)
		return
	}
	n := 0
	if err := d.updateHookState(projectPath, hookBeforeIdle, func(s *hookState) bool {
		n = s.Rounds + 1
		if n > maxIdleRounds {
			// The block resets the count, as an after_plan revise's does.
			s.Rounds = 0
			s.set(kind, runner.HookFail, version, &now, res.Summary)
			return true
		}
		*s = hookState{Rounds: n}
		return true
	}); err != nil {
		d.audit.Log("hook_state_error", "path", projectPath, "point", hookBeforeIdle, "err", err.Error())
		d.transitionProjectBlocked(projectPath, p, "before_idle hook state save error: "+err.Error())
		d.endHooks(projectPath, hookBeforeIdle)
		return
	}
	if n > maxIdleRounds {
		d.audit.Log("hook_fail_exhausted", "path", projectPath, "point", hookBeforeIdle, "kind", kind,
			"rounds", strconv.Itoa(n-1), "summary", res.Summary)
		d.transitionProjectBlocked(projectPath, p,
			fmt.Sprintf("before_idle hook %s still fails the project after %d rounds of tasks: %s", kind, n-1, res.Summary))
		d.endHooks(projectPath, hookBeforeIdle)
		return
	}
	written := d.writeHookTasks(projectPath, tasks)
	if len(written) == 0 {
		d.transitionProjectBlocked(projectPath, p,
			fmt.Sprintf("before_idle hook %s failed the project, and none of its tasks could be written: %s", kind, res.Summary))
		d.endHooks(projectPath, hookBeforeIdle)
		return
	}
	d.audit.Log("hook_tasks_added", "path", projectPath, "point", hookBeforeIdle, "kind", kind,
		"round", strconv.Itoa(n), "tasks", strings.Join(written, ","), "summary", res.Summary)
	cur := p
	if loaded, err := project.Load(projectPath); err == nil {
		cur = loaded
	}
	if cur.Status == project.StatusIdle {
		// The review agent's "turn feedback into tasks" leaves the project
		// at working for the daemon to dispatch them; so does this.
		if updated, err := d.setStatus(projectPath, cur, project.StatusWorking, nil); err != nil {
			d.audit.Log("project_save_error", "path", projectPath, "err", err.Error())
		} else if updated != nil {
			cur = updated
		}
	}
	d.endHooks(projectPath, hookBeforeIdle)
	d.schedulePass(projectPath, cur, passOpts{})
}

// hookTasks turns the tasks a before_idle hook's fail lists into task files
// to write: status ready, attempts 0, model default, source {kind: hook,
// ref: <kind>}. A task with no description is dropped. Names are slugified
// to fit the work stream's budget and made unique against the tasks dir and
// each other (a missing name becomes <kind>-fix). depends_on may name the
// project's tasks, or the hook's other tasks by the names the hook gave
// them, the project's winning where both match; any other name is dropped.
func (d *Daemon) hookTasks(projectPath, kind string, in []runner.HookTask) []*task.Task {
	tasksDir := filepath.Join(filepath.Dir(projectPath), "tasks")
	stream := workStreamName(projectPath)
	existing := map[string]bool{}
	if entries, err := os.ReadDir(tasksDir); err == nil {
		for _, e := range entries {
			if e.IsDir() || filepath.Ext(e.Name()) != ".yaml" {
				continue
			}
			existing[strings.TrimSuffix(e.Name(), ".yaml")] = true
			if t, err := task.Load(filepath.Join(tasksDir, e.Name())); err == nil && t.Name != "" {
				existing[t.Name] = true
			}
		}
	}
	taken := maps.Clone(existing)
	renamed := map[string]string{}
	var out []*task.Task
	var deps [][]string
	for _, ht := range in {
		desc := strings.TrimSpace(ht.Description)
		if desc == "" {
			d.audit.Log("hook_task_dropped", "path", projectPath, "point", hookBeforeIdle, "kind", kind,
				"name", ht.Name, "reason", "no description")
			continue
		}
		base := strings.TrimSpace(ht.Name)
		if task.Slugify(base) == "" {
			base = kind + "-fix"
		}
		name := task.SlugifyFor(base, stream)
		for i := 2; taken[name] && i < 1000; i++ {
			name = task.SlugifyFor(base+"-"+strconv.Itoa(i), stream)
		}
		if taken[name] {
			d.audit.Log("hook_task_dropped", "path", projectPath, "point", hookBeforeIdle, "kind", kind,
				"name", ht.Name, "reason", "no free name")
			continue
		}
		taken[name] = true
		if ht.Name != "" {
			renamed[ht.Name] = name
		}
		out = append(out, &task.Task{
			Path:        filepath.Join(tasksDir, name+".yaml"),
			Name:        name,
			Description: desc,
			Status:      task.StatusReady,
			Model:       task.ModelDefault,
			Touches:     ht.Touches,
			Areas:       ht.Areas,
			Source:      &task.Source{Kind: hookSourceKind, Ref: kind},
		})
		deps = append(deps, ht.DependsOn)
	}
	for i, t := range out {
		for _, dep := range deps[i] {
			dep = strings.TrimSpace(dep)
			target, ok := dep, existing[dep]
			if !ok {
				target, ok = renamed[dep]
			}
			if !ok || target == t.Name || slices.Contains(t.DependsOn, target) {
				if !ok {
					d.audit.Log("hook_task_dep_dropped", "path", projectPath, "point", hookBeforeIdle, "kind", kind,
						"task", t.Name, "depends_on", dep)
				}
				continue
			}
			t.DependsOn = append(t.DependsOn, target)
		}
	}
	return out
}

// writeHookTasks writes the tasks hookTasks built and returns the names
// written. A file that has appeared at a task's path since is left alone and
// the task dropped; a save error is logged and the task dropped.
func (d *Daemon) writeHookTasks(projectPath string, tasks []*task.Task) []string {
	var written []string
	for _, t := range tasks {
		if _, err := os.Stat(t.Path); err == nil {
			d.audit.Log("hook_task_dropped", "path", projectPath, "point", hookBeforeIdle, "name", t.Name, "reason", "file exists")
			continue
		}
		if err := task.Save(t.Path, t); err != nil {
			d.audit.Log("task_save_error", "task", t.Path, "err", err.Error())
			continue
		}
		written = append(written, t.Name)
	}
	return written
}

// idleHookFailed blocks the project over a before_idle hook that gave no
// verdict: it could not launch, or ended without a readable result. The
// entry goes back to pending, so the hook runs again once the project is
// unblocked.
func (d *Daemon) idleHookFailed(projectPath string, p *project.Project, kind, why string) {
	if err := d.updateHookState(projectPath, hookBeforeIdle, func(s *hookState) bool {
		s.set(kind, hookPending, "", nil, "")
		return true
	}); err != nil {
		d.audit.Log("hook_state_error", "path", projectPath, "point", hookBeforeIdle, "err", err.Error())
	}
	d.audit.Log("hook_failed", "path", projectPath, "point", hookBeforeIdle, "kind", kind, "err", why)
	d.transitionProjectBlocked(projectPath, p, fmt.Sprintf("before_idle hook %s failed: %s", kind, why))
	// After the block, so no pass starts the hooks again first.
	d.endHooks(projectPath, hookBeforeIdle)
}

// idleHookUnusable blocks the project over a before_idle hook the pipeline
// names but that cannot run (projectHookKind's error); it is never skipped.
// Its entry stays unjudged, so the hook is looked up again once the project
// is unblocked.
func (d *Daemon) idleHookUnusable(projectPath string, p *project.Project, kind string, err error) {
	d.audit.Log("hook_kind_unusable", "path", projectPath, "point", hookBeforeIdle, "kind", kind, "err", err.Error())
	d.transitionProjectBlocked(projectPath, p,
		fmt.Sprintf("before_idle hook %s cannot run: %v", kind, err))
	d.endHooks(projectPath, hookBeforeIdle)
}

// recordIdleFail sets kind's before_idle entry to fail with summary.
func (d *Daemon) recordIdleFail(projectPath, kind, version string, now time.Time, summary string) {
	if err := d.updateHookState(projectPath, hookBeforeIdle, func(s *hookState) bool {
		s.set(kind, runner.HookFail, version, &now, summary)
		return true
	}); err != nil {
		d.audit.Log("hook_state_error", "path", projectPath, "point", hookBeforeIdle, "err", err.Error())
	}
}
