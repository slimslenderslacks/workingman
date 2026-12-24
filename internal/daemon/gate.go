package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
)

// Task gates (docs/proposals/agent-extensibility.md M.3). When a task agent
// reports success in a project with pipeline.task_gates, afterTaskSession
// hands the task to startTaskGates instead of the commit queue. The gates run
// in order, one at a time, each a declared kind of shape task-gate in a
// sandbox of its own with the task worktree mounted read-only. The status
// stays success throughout; progress is the task file's gates: block, which
// only the daemon writes, from each gate's result file. taskgraph.Queued
// admits the task once every gate is at pass.
//
// The gate runs hold the task's parallelism token, taken by the task agent's
// dispatch: whichever path ends the last gate run releases it, so
// max_parallel_tasks still bounds the sandboxes.
//
// Outcomes: pass runs the next gate, then queues the task; fail is the task's
// normal retry (one attempt spent, same worktree), with the gate's findings
// kept on the task file for the next attempt's prompt; block blocks the
// project. A gate whose sandbox broke (its session ended with an error) is no
// verdict: it spends no attempt and is run once more, then the project
// blocks. A gate the pipeline names that is not a usable declared task-gate
// kind blocks the project; it is never skipped.

// gateKeySep joins a gate's kind to its task's session slot key:
// <project>#task:<task>:<kind>. A ":" rather than a "#", so the key still
// splits on its last "#" into the project path and a "task:" marker
// (splitSessionKey), and counts as the task's work wherever a #task: slot
// does (projectBusy, liveTaskSessions, runsAlongsidePlanning). Neither task
// names nor kind names can hold a ":".
const gateKeySep = ":"

// gateSessionKey is the session-map key of gate kind judging taskName.
func gateSessionKey(projectPath, taskName, kind string) string {
	return taskSessionKey(projectPath, taskName) + gateKeySep + kind
}

// projectTaskGates are the project's task gates as its file says now, else
// as p (the caller's copy) does.
func (d *Daemon) projectTaskGates(projectPath string, p *project.Project) []string {
	if cur, err := project.Load(projectPath); err == nil {
		return cur.TaskGates()
	}
	if p == nil {
		return nil
	}
	return p.TaskGates()
}

// gatesToRun are the gates the end of a task agent's session must run before
// the task joins the commit queue: the project's task gates when the task is
// at success and the project is not stopped; nil otherwise.
func (d *Daemon) gatesToRun(projectPath, taskPath string, p *project.Project) []string {
	if d.runner == nil {
		return nil
	}
	gates := d.projectTaskGates(projectPath, p)
	if len(gates) == 0 || d.isStopped(projectPath) {
		return nil
	}
	if t, err := task.Load(taskPath); err != nil || t.Status != task.StatusSuccess {
		return nil
	}
	return gates
}

// startTaskGates starts the gates of t, which its task agent just reported at
// success, holding the task's token: every gates: entry goes back to pending,
// dropping the last run's findings, since the branch has changed under all of
// them, and the first gate is launched. Every gate kind is checked first, so
// a missing or invalid one blocks the project before any gate runs.
func (d *Daemon) startTaskGates(projectPath string, p *project.Project, t *task.Task, kinds []string) {
	for _, kind := range kinds {
		if _, err := d.gateKind(kind); err != nil {
			d.gateUnusable(projectPath, p, t, kind, err)
			return
		}
	}
	if err := task.Update(t.Path, func(cur *task.Task) bool { return cur.ResetGates(kinds) }); err != nil {
		d.releaseToken(t.Path)
		d.audit.Log("task_save_error", "task", t.Path, "err", err.Error())
		d.transitionProjectBlocked(projectPath, p, "task save error: "+err.Error())
		return
	}
	d.audit.Log("task_gates_started", "path", projectPath, "task", t.Name, "gates", strings.Join(kinds, ","))
	d.runNextGate(projectPath, p, t.Path, false)
}

// runNextGate launches the first of the project's task gates that is not at
// pass on the task, or, when they all are, releases the task's token and runs
// a scheduling pass, which queues the task. retry is true for the one rerun
// of a gate whose sandbox broke. A task no longer at success (someone moved
// it) leaves the gates: its token is released and the scheduler takes over.
func (d *Daemon) runNextGate(projectPath string, fallback *project.Project, taskPath string, retry bool) {
	if d.gatePreempted(projectPath) != "" {
		// stopped or cleanup: no gate starts; resumeHeldGates runs the rest
		// once the project may run gates again.
		d.releaseToken(taskPath)
		return
	}
	p := fallback
	if cur, err := project.Load(projectPath); err == nil {
		p = cur
	}
	t, err := task.Load(taskPath)
	if err != nil {
		d.releaseToken(taskPath)
		d.audit.Log("task_load_error", "task", taskPath, "err", err.Error())
		d.schedulePass(projectPath, p, passOpts{})
		return
	}
	if t.Status != task.StatusSuccess {
		d.releaseToken(taskPath)
		d.audit.Log("task_gates_abandoned", "path", projectPath, "task", t.Name, "status", string(t.Status))
		d.schedulePass(projectPath, p, passOpts{})
		return
	}
	kinds := p.TaskGates()
	kind := t.NextGate(kinds)
	if kind == "" {
		d.releaseToken(taskPath)
		if len(kinds) > 0 {
			d.audit.Log("task_gates_passed", "path", projectPath, "task", t.Name, "gates", strings.Join(kinds, ","))
		}
		d.schedulePass(projectPath, p, passOpts{})
		return
	}
	if g := t.Gate(kind); g != nil && (g.Result == task.GateFail || g.Result == task.GateBlock) {
		// Already judged this run: a fail went to the retry and a block to
		// the wolf. Nothing to run until the task reports success again.
		d.releaseToken(taskPath)
		return
	}
	k, err := d.gateKind(kind)
	if err != nil {
		d.gateUnusable(projectPath, p, t, kind, err)
		return
	}
	d.launchGate(projectPath, p, t, k, retry)
}

// gateKind is the declared kind a pipeline's gate name resolves to, or why it
// cannot run: no agents dir, no kind file declaring it, a file that fails its
// checks now (a stale last good profile is not run), or a kind of another
// shape.
func (d *Daemon) gateKind(name string) (agent.Kind, error) {
	if d.declared == nil {
		return 0, fmt.Errorf("%w %q: no declared kinds are loaded (orch daemon --agents-dir)", agent.ErrUnknownKind, name)
	}
	if err := d.declared.Check(name); err != nil {
		return 0, err
	}
	k, ok := d.declared.Kind(name)
	if !ok {
		return 0, fmt.Errorf("%w %q in %s", agent.ErrUnknownKind, name, d.declared.Dir)
	}
	if shape := k.Profile().Shape; shape != agent.ShapeTaskGate {
		return 0, fmt.Errorf("kind %q has shape %s, not %s", name, shape, agent.ShapeTaskGate)
	}
	return k, nil
}

// gateUnusable blocks the project over a gate the pipeline names but that
// cannot run (gateKind's error): a silently skipped gate is worse than a
// blocked project (K.2). The task stays at success, its gates unjudged.
func (d *Daemon) gateUnusable(projectPath string, p *project.Project, t *task.Task, kind string, err error) {
	d.audit.Log("gate_kind_unusable", "path", projectPath, "task", t.Name, "kind", kind, "err", err.Error())
	d.transitionProjectBlocked(projectPath, p,
		fmt.Sprintf("task gate %s of task %q cannot run: %v", kind, t.Name, err))
	// After the block, so resumeHeldGates never takes the token to a project
	// about to block.
	d.releaseToken(t.Path)
}

// launchGate starts gate kind k on task t in the task's gate slot: the
// task's worktree mounted read-only, the orch dir writable for the result
// file (removed first, so a previous run's verdict is never read), the
// gate's own MCP servers and no policies, so no route to github.com. The
// entry goes to running with the prompt version the gate launches under.
func (d *Daemon) launchGate(projectPath string, p *project.Project, t *task.Task, k agent.Kind, retry bool) {
	kind := k.String()
	prof := k.Profile()
	key := gateSessionKey(projectPath, t.Name, kind)
	if d.hasSession(key) {
		// Its end callback carries on with the gates and owns the token.
		d.audit.Log("session_skip_duplicate", "path", projectPath, "kind", kind, "task", t.Name)
		return
	}
	resultPath := runner.GateResultPath(projectPath, t.Name, kind)
	if err := os.MkdirAll(filepath.Dir(resultPath), 0o755); err != nil {
		d.gateInfraFailure(projectPath, p, t.Path, kind, retry, "result dir: "+err.Error())
		return
	}
	if err := os.Remove(resultPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.gateInfraFailure(projectPath, p, t.Path, kind, retry, "stale result file: "+err.Error())
		return
	}
	root := filepath.Dir(projectPath)
	harness := kindHarness(k, p, t)
	if harness == "" {
		harness = prof.DefaultHarness
	}
	plan := runner.Plan{
		Kind:        k,
		Branch:      p.Branch,
		Repos:       workspaceReposFor(p),
		ProjectPath: projectPath,
		TasksDir:    filepath.Join(root, "tasks"),
		TaskPath:    t.Path,
		TaskName:    t.Name,
		Touches:     t.Touches,
		Areas:       t.Areas,
		Attempt:     t.Attempts,
		// Exactly the kind's servers (the runner ignores the default set for
		// a declared kind) and no policies: a gate has no github.com route.
		StaticMCPs:     prof.MCP.Servers,
		Harness:        harness,
		GateResultPath: resultPath,
	}
	if err := d.gateWorktree(p, t, &plan); err != nil {
		d.gateInfraFailure(projectPath, p, t.Path, kind, retry, "worktree: "+err.Error())
		return
	}
	version := d.runner.PromptVersion(k)
	if err := task.Update(t.Path, func(cur *task.Task) bool {
		return cur.SetGate(kind, task.GateRunning, version, d.clock(), "", "")
	}); err != nil {
		d.releaseToken(t.Path)
		d.audit.Log("task_save_error", "task", t.Path, "err", err.Error())
		d.transitionProjectBlocked(projectPath, p, "task save error: "+err.Error())
		return
	}
	d.audit.Log("gate_dispatch", "path", projectPath, "task", t.Name, "kind", kind,
		"prompt", version, "attempt", strconv.Itoa(t.Attempts), "retry", strconv.FormatBool(retry))

	var timedOut atomic.Bool
	var timer atomic.Pointer[time.Timer]
	tracked, err := d.startSessionTracked(key, plan, func(waitErr error) {
		if tm := timer.Load(); tm != nil {
			tm.Stop()
		}
		d.afterGateSession(projectPath, p, plan, version, retry, timedOut.Load(), waitErr)
		d.resumeDrainedCleanup(projectPath)
		d.revisitIfUnread(projectPath)
	})
	if err != nil {
		d.gateInfraFailure(projectPath, p, t.Path, kind, retry, "launch: "+err.Error())
		return
	}
	if tracked && prof.Timeout > 0 {
		timer.Store(d.gateTimeout(key, prof.Timeout, &timedOut))
	}
}

// gateTimeout closes the gate session tracked under key once d has passed,
// marking it timed out first, so its end callback judges a run with no
// result file as a timed-out fail rather than a broken sandbox.
func (d *Daemon) gateTimeout(key string, after time.Duration, timedOut *atomic.Bool) *time.Timer {
	d.sessionsMu.Lock()
	e, ok := d.sessions[key]
	d.sessionsMu.Unlock()
	if !ok {
		return nil
	}
	sess := e.sess
	return time.AfterFunc(after, func() {
		d.sessionsMu.Lock()
		cur, live := d.sessions[key]
		d.sessionsMu.Unlock()
		if !live || cur.sess != sess {
			return
		}
		timedOut.Store(true)
		d.audit.Log("gate_timeout", "key", key, "after", after.String())
		_ = sess.Close()
	})
}

// afterGateSession is a gate session's end callback: it reads the gate's
// result file and writes the task's gates: entry from it. A session that
// ended with an error is a broken sandbox, not a verdict (gateInfraFailure);
// one that ended without a readable result is a fail.
func (d *Daemon) afterGateSession(projectPath string, p *project.Project, plan runner.Plan, version string, retry, timedOut bool, waitErr error) {
	kind, taskPath := plan.Kind.String(), plan.TaskPath
	if why := d.gatePreempted(projectPath); why != "" {
		// enforceStopped or a cleanup killed it: the entry goes back to
		// pending, and the gates re-run once the project may run them again
		// (resumeHeldGates).
		d.preemptGate(projectPath, taskPath, kind, why)
		return
	}
	// A session that wrote its result before it ended with an error (the
	// reaper force-closed it past sessionDoneGrace) is judged on that result.
	if waitErr != nil && !timedOut && !gateResultWritten(gateSessionKey(projectPath, plan.TaskName, kind)) {
		cause := waitErr.Error()
		if sf := d.runner.StartFailure(plan); sf != "" {
			cause = sf
		}
		d.gateInfraFailure(projectPath, p, taskPath, kind, retry, cause)
		return
	}
	res, err := runner.ReadGateResult(plan.GateResultPath)
	switch {
	case err == nil:
	case timedOut && errors.Is(err, runner.ErrNoGateResult):
		res = runner.GateResult{Result: task.GateFail,
			Summary: fmt.Sprintf("timed out after %s without writing its result", plan.Kind.Profile().Timeout)}
	case errors.Is(err, runner.ErrNoGateResult):
		res = runner.GateResult{Result: task.GateFail, Summary: "the gate ended without writing its result file"}
	default:
		res = runner.GateResult{Result: task.GateFail, Summary: "unreadable result file: " + err.Error()}
	}
	if res.Summary == "" {
		res.Summary = "no summary given"
	}
	now := d.clock()
	name := plan.TaskName
	switch res.Result {
	case task.GatePass:
		if err := task.Update(taskPath, func(cur *task.Task) bool {
			return cur.SetGate(kind, task.GatePass, version, now, "", "")
		}); err != nil {
			d.releaseToken(taskPath)
			d.audit.Log("task_save_error", "task", taskPath, "err", err.Error())
			d.transitionProjectBlocked(projectPath, p, "task save error: "+err.Error())
			return
		}
		d.audit.Log("gate_passed", "path", projectPath, "task", name, "kind", kind, "prompt", version)
		d.runNextGate(projectPath, p, taskPath, false)
	case task.GateBlock:
		if err := task.Update(taskPath, func(cur *task.Task) bool {
			return cur.SetGate(kind, task.GateBlock, version, now, res.Summary, res.Findings)
		}); err != nil {
			d.audit.Log("task_save_error", "task", taskPath, "err", err.Error())
		}
		d.releaseToken(taskPath)
		d.audit.Log("gate_blocked", "path", projectPath, "task", name, "kind", kind, "summary", res.Summary)
		d.transitionProjectBlocked(projectPath, p, fmt.Sprintf("gate %s blocked task %s: %s", kind, name, res.Summary))
	default:
		d.failGate(projectPath, p, taskPath, kind, version, now, res)
	}
}

// failGate routes a gate's fail through the task's normal retry, the way a
// conflict re-run goes through requeueConflict: the entry records the fail
// with its summary and findings (what the next attempt's prompt is told), the
// task leaves the commit queue (succeeded_at cleared) and is failed with a
// failure_reason naming the gate, so a spent budget blocks the project with
// it, and handleTaskFailure spends one attempt and re-runs it in the same
// worktree. The token is released first, so the retry can take it.
func (d *Daemon) failGate(projectPath string, p *project.Project, taskPath, kind, version string, now time.Time, res runner.GateResult) {
	failed := false
	err := task.Update(taskPath, func(cur *task.Task) bool {
		if cur.Status != task.StatusSuccess {
			return false
		}
		cur.SetGate(kind, task.GateFail, version, now, res.Summary, res.Findings)
		cur.FailureReason = fmt.Sprintf("gate %s failed: %s", kind, res.Summary)
		cur.SucceededAt = nil
		cur.Status = task.StatusFailed
		failed = true
		return true
	})
	d.releaseToken(taskPath)
	if err != nil {
		d.audit.Log("task_save_error", "task", taskPath, "err", err.Error())
		d.transitionProjectBlocked(projectPath, p, "task save error: "+err.Error())
		return
	}
	t, err := task.Load(taskPath)
	if err != nil {
		d.audit.Log("task_load_error", "task", taskPath, "err", err.Error())
		d.transitionProjectBlocked(projectPath, p, "task load error: "+err.Error())
		return
	}
	if !failed {
		// Someone moved the task off success while the gate ran; theirs wins.
		d.schedulePass(projectPath, p, passOpts{})
		return
	}
	d.audit.Log("gate_failed", "path", projectPath, "task", t.Name, "kind", kind, "summary", res.Summary,
		"attempts", strconv.Itoa(t.Attempts))
	d.handleTaskFailure(projectPath, taskPath, p, t)
}

// gateInfraFailure handles a gate that could not judge the task because its
// own launch or sandbox broke. That is no verdict on the task: no attempt is
// spent and no findings are written. The gate is run once more; a second
// failure puts the entry back to pending and blocks the project.
func (d *Daemon) gateInfraFailure(projectPath string, p *project.Project, taskPath, kind string, retry bool, cause string) {
	d.audit.Log("gate_infra_failure", "path", projectPath, "task_path", taskPath, "kind", kind,
		"retry", strconv.FormatBool(retry), "err", cause)
	if !retry {
		d.runNextGate(projectPath, p, taskPath, true)
		return
	}
	name := strings.TrimSuffix(filepath.Base(taskPath), filepath.Ext(taskPath))
	if err := task.Update(taskPath, func(cur *task.Task) bool {
		name = cur.Name
		return cur.ResetRunningGates()
	}); err != nil {
		d.audit.Log("task_save_error", "task", taskPath, "err", err.Error())
	}
	d.transitionProjectBlocked(projectPath, p,
		fmt.Sprintf("gate %s could not run on task %q (retried once): %s", kind, name, cause))
	// After the block, so resumeHeldGates never re-runs the gate first.
	d.releaseToken(taskPath)
}
