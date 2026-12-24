package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/session"
	"github.com/slimslenderslacks/work/internal/task"
)

// Task gates across a restart, `stopped` and `cleanup`
// (docs/proposals/agent-extensibility.md K.3, M.3, M.4 invariants 3, 5, 8).
// A restart either adopts a live gate session with its end callback or
// resets the gate's entry so it re-runs:
//
//   - reconcileSessions adopts a live task-gate session under its gate slot
//     (gateSessionKey), re-takes the task's token and gives it the gate's end
//     callback. A session whose kind is no longer registered is adopted as
//     unknownGateKind: it is allowed to finish, and is then a failed gate run.
//   - releaseOrphanedGates, releaseOrphanedTasks's sibling, puts a gates:
//     entry at running that no adopted session is judging back to pending.
//   - resumeHeldGates re-runs the gates of a task held at success with an
//     unjudged gate and nothing running it: after a restart, a `:start` and
//     a cleanup, which all leave such tasks behind.
//
// `stopped` and `cleanup` pre-empt the gates: they kill the gate sessions, and
// a gate's end callback on a pre-empted project puts its entry back to
// pending, releases the token and launches nothing (gatePreempted).

// unknownGateKind is the kind an adopted gate session runs under when its
// kind is no longer registered (K.3). Its profile is the zero one, named
// "unknown"; the session's own kind name is in its gate slot key.
const unknownGateKind agent.Kind = -1

// splitGateKey splits a gate slot key (gateSessionKey) into its project path,
// task name and gate kind; ok is false for any other key, a task agent's
// #task:<name> included.
func splitGateKey(key string) (projectPath, taskName, kind string, ok bool) {
	projectPath, marker := splitSessionKey(key)
	rest, isTask := strings.CutPrefix(marker, strings.TrimPrefix(taskKeyMarker, "#"))
	if !isTask {
		return "", "", "", false
	}
	taskName, kind, ok = strings.Cut(rest, gateKeySep)
	if !ok || taskName == "" || kind == "" {
		return "", "", "", false
	}
	return projectPath, taskName, kind, true
}

// gateResultWritten reports whether the gate slot key's gate has written its
// result file: the reaper's Done condition for a gate (M.3).
func gateResultWritten(key string) bool {
	projectPath, taskName, kind, ok := splitGateKey(key)
	if !ok {
		return false
	}
	path := runner.GateResultPath(projectPath, taskName, kind)
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

// gatePreempted reports why the project's gates must not run now: "stopped"
// or "cleanup" (M.4 invariant 5), or "" when they may.
func (d *Daemon) gatePreempted(projectPath string) string {
	if d.isStopped(projectPath) {
		return "stopped"
	}
	if p, err := project.Load(projectPath); err == nil && p.Cleanup {
		return "cleanup"
	}
	return ""
}

// preemptGate is a pre-empted gate session's end: its entry goes back to
// pending, so the gate re-runs once the project may run gates again
// (resumeHeldGates), and the task's token is released.
func (d *Daemon) preemptGate(projectPath, taskPath, kind, why string) {
	if err := task.Update(taskPath, func(cur *task.Task) bool { return cur.ResetRunningGates() }); err != nil {
		d.audit.Log("task_save_error", "task", taskPath, "err", err.Error())
	}
	d.releaseToken(taskPath)
	if why == "stopped" {
		d.audit.Log("session_end_skipped_stopped", "path", projectPath)
		return
	}
	d.audit.Log("gate_preempted", "path", projectPath, "task_path", taskPath, "kind", kind, "reason", why)
}

// gateSessionLive reports whether a gate session for the named task is
// tracked, of any kind.
func (d *Daemon) gateSessionLive(projectPath, taskName string) bool {
	prefix := taskSessionKey(projectPath, taskName) + gateKeySep
	d.sessionsMu.Lock()
	defer d.sessionsMu.Unlock()
	for key := range d.sessions {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// adoptGateSession is reconcileSessions's branch for the task-gate shape: rec
// is a live session of a declared task-gate kind k, or, with k at
// unknownGateKind, of a kind no longer registered, adopted only when its task
// has a gates: entry for it (else it is not a gate session of ours). It is
// tracked under the gate's slot, holding the task's token as the gate run it
// is, and ends through the gate's end callback (afterAdoptedGateSession).
func (d *Daemon) adoptGateSession(store session.Store, rec session.Session, k agent.Kind) {
	if rec.ProjectPath == "" || rec.TaskPath == "" {
		return
	}
	t, err := task.Load(rec.TaskPath)
	if err != nil || t.Name == "" {
		d.audit.Log("session_reconcile_error", "id", rec.ID, "kind", rec.Kind, "err", "task file unreadable: "+rec.TaskPath)
		return
	}
	if k == unknownGateKind && t.Gate(rec.Kind) == nil {
		return
	}
	projectPath := project.CanonicalPath(rec.ProjectPath)
	taskPath, name, kind, version := rec.TaskPath, t.Name, rec.Kind, rec.PromptVersion
	key := gateSessionKey(projectPath, name, kind)
	cfg := runner.SessionConfig{}
	if k != unknownGateKind {
		cfg = d.reconciledConfig(rec, k)
	}
	d.takeToken(taskPath)
	sess := newReconciledSession(rec.ID, store, d.SandboxAlive)
	if !d.trackConfiguredSession(key, sess, k, name, cfg, func(waitErr error) {
		d.afterAdoptedGateSession(projectPath, taskPath, name, kind, k, version, waitErr)
		d.resumeDrainedCleanup(projectPath)
		d.revisitIfUnread(projectPath)
	}) {
		// Already tracked: give back the token taken for it.
		d.releaseToken(taskPath)
		return
	}
	d.audit.Log("session_reconciled", "key", key, "kind", rec.Kind, "id", rec.ID)
	if k == unknownGateKind {
		d.audit.Log("gate_kind_unregistered", "path", projectPath, "task", name, "kind", kind, "id", rec.ID)
	}
}

// afterAdoptedGateSession ends a gate session adopted from a previous daemon
// the way a live one ends (afterGateSession), with the launch-time state it
// would have had rebuilt from disk: the result file's path, and the prompt
// version its session.json recorded. A gate whose kind is no longer
// registered is a fail once its session ends, whatever it wrote (K.3), unless
// the project pre-empted it.
func (d *Daemon) afterAdoptedGateSession(projectPath, taskPath, taskName, kind string, k agent.Kind, version string, waitErr error) {
	p, err := project.Load(projectPath)
	if err != nil {
		d.releaseToken(taskPath)
		d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
		return
	}
	if k != unknownGateKind {
		plan := runner.Plan{
			Kind:           k,
			ProjectPath:    projectPath,
			TasksDir:       filepath.Join(filepath.Dir(projectPath), "tasks"),
			TaskPath:       taskPath,
			TaskName:       taskName,
			GateResultPath: runner.GateResultPath(projectPath, taskName, kind),
		}
		d.afterGateSession(projectPath, p, plan, version, false, false, waitErr)
		return
	}
	if why := d.gatePreempted(projectPath); why != "" {
		d.preemptGate(projectPath, taskPath, kind, why)
		return
	}
	d.failGate(projectPath, p, taskPath, kind, version, d.clock(), runner.GateResult{
		Result:  task.GateFail,
		Summary: fmt.Sprintf("gate kind %s is no longer registered; its session was adopted across a restart and ended", kind),
	})
}

// releaseOrphanedGates is releaseOrphanedTasks's sibling (M.3 "Restart"): a
// gates: entry at running that no tracked session is judging lost its gate
// while no daemon was watching, or while the project was stopped, so no end
// callback will ever write it. It goes back to pending; gates are idempotent
// reviewers, and resumeHeldGates re-runs it. It runs once per project at
// startup, after reconcileSessions, and from enforceStopped.
func (d *Daemon) releaseOrphanedGates(projectPath string) {
	for _, t := range loadTasksLenient(filepath.Join(filepath.Dir(projectPath), "tasks")) {
		if !hasRunningGate(t) {
			continue
		}
		var released []string
		if err := task.Update(t.Path, func(cur *task.Task) bool {
			released = released[:0]
			for i := range cur.Gates {
				g := &cur.Gates[i]
				if g.Result != task.GateRunning || d.hasSession(gateSessionKey(projectPath, cur.Name, g.Kind)) {
					continue
				}
				g.Result, g.At = task.GatePending, nil
				released = append(released, g.Kind)
			}
			return len(released) > 0
		}); err != nil {
			d.audit.Log("task_save_error", "task", t.Path, "err", err.Error())
			continue
		}
		if len(released) > 0 {
			d.audit.Log("gate_released", "path", projectPath, "task", t.Name,
				"gates", strings.Join(released, ","), "reason", "orphaned")
		}
	}
}

func hasRunningGate(t *task.Task) bool {
	for _, g := range t.Gates {
		if g.Result == task.GateRunning {
			return true
		}
	}
	return false
}

// resumeHeldGates re-runs the gates of every task of p held at success with
// a gate still to judge and nothing judging it: no gate session, no gate at
// running, no token (a token held for a task at success is a gate run in
// flight, or its task agent's end handing over to one). That is what a
// restart (after releaseOrphanedGates), a `:start` and a finished cleanup
// leave behind, since nothing else would run the gates again and the task
// would never reach the commit queue. A task whose gates already judged it
// fail or block is left to its retry or to the wolf. Called from
// dispatchProject on a working or idle project.
func (d *Daemon) resumeHeldGates(projectPath string, p *project.Project) {
	if d.runner == nil || p.Cleanup || (p.Status != project.StatusWorking && p.Status != project.StatusIdle) {
		return
	}
	kinds := p.TaskGates()
	if len(kinds) == 0 {
		return
	}
	for _, t := range loadTasksLenient(filepath.Join(filepath.Dir(projectPath), "tasks")) {
		if t.Status != task.StatusSuccess || t.IsPushTask() || t.NextGate(kinds) == "" || gatesSettled(t) {
			continue
		}
		if d.gateSessionLive(projectPath, t.Name) || !d.takeGateToken(projectPath, t.Path) {
			continue
		}
		// Holding the token now, re-read both files: a gate run that just
		// ended writes its outcome (a block, a reset) before it gives the
		// token back, so what is on disk now is settled.
		cur, gate := d.heldGate(projectPath, t.Path)
		if cur == nil {
			d.releaseToken(t.Path)
			continue
		}
		d.audit.Log("task_gates_resumed", "path", projectPath, "task", t.Name, "gate", gate)
		d.runNextGate(projectPath, cur, t.Path, false)
	}
}

// heldGate re-reads the project and the task at taskPath and returns the
// project and the gate to resume when the task is still held at success with
// a gate to run, and the project may run it; nil otherwise.
func (d *Daemon) heldGate(projectPath, taskPath string) (*project.Project, string) {
	p, err := project.Load(projectPath)
	if err != nil || p.Cleanup || (p.Status != project.StatusWorking && p.Status != project.StatusIdle) {
		return nil, ""
	}
	t, err := task.Load(taskPath)
	if err != nil || t.Status != task.StatusSuccess || gatesSettled(t) {
		return nil, ""
	}
	gate := t.NextGate(p.TaskGates())
	if gate == "" {
		return nil, ""
	}
	return p, gate
}

// gatesSettled reports whether t's gates need nothing run now: one is at
// running (its session, or its launch, owns the task), or one has judged the
// task fail or block.
func gatesSettled(t *task.Task) bool {
	for _, g := range t.Gates {
		switch g.Result {
		case task.GateRunning, task.GateFail, task.GateBlock:
			return true
		}
	}
	return false
}

// takeGateToken takes the task's global token for a resumed gate run. It
// fails when the task holds one already (a gate run, or its task agent's end,
// is in flight) or when the cap has none free; the project is then deferred
// for the cap like a scheduling pass's (S3), so a released token revisits it.
func (d *Daemon) takeGateToken(projectPath, taskPath string) bool {
	d.tokenMu.Lock()
	defer d.tokenMu.Unlock()
	if d.taskTokens[taskPath] {
		return false
	}
	if d.freeTokensLocked() <= 0 {
		if !slices.Contains(d.capDeferred, projectPath) {
			d.capDeferred = append(d.capDeferred, projectPath)
		}
		return false
	}
	d.taskTokens[taskPath] = true
	return true
}
