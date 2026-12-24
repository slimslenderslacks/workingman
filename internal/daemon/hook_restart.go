package daemon

import (
	"fmt"
	"os"
	"strings"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/session"
)

// Project hooks across a restart, `stopped` and `cleanup`
// (docs/proposals/agent-extensibility.md K.3, M.4 invariants 5 and 8). A
// restart either adopts a live hook session with its end callback or resets
// the hook's entry so it re-runs:
//
//   - reconcileSessions adopts a live project-hook session under its hook
//     slot (hookSessionKey), re-takes the run's reservation and gives it the
//     hook's end callback. A session whose kind is no longer registered is
//     adopted as unknownGateKind: it is allowed to finish, and then blocks
//     the project as a hook that cannot run.
//   - releaseOrphanedHooks puts an entry at running, at any hook point, that
//     no adopted session is judging back to pending; resumePlanHooks,
//     resumeIntegrateHooks and the before_idle routing (idleHooksDecision)
//     re-run it.
//
// `stopped` and `cleanup` pre-empt the hooks: they kill the hook sessions, and
// a hook's end callback on a pre-empted project puts its entry back to
// pending, releases the run and launches nothing (gatePreempted).

// hookPoints are the hook points a session's kind may be adopted at, each
// with its state file.
var hookPoints = []string{hookAfterPlan, hookAfterIntegrate, hookBeforeIdle}

// adoptedHookPoint is the hook point a live session of hook kind on the
// project ran at: the one whose state file has an entry for the kind at
// running. "" when none has.
func (d *Daemon) adoptedHookPoint(projectPath, kind string) string {
	for _, point := range hookPoints {
		d.hookMu.Lock()
		s, err := loadHookState(projectPath, point)
		d.hookMu.Unlock()
		if err != nil {
			continue
		}
		if e := s.entry(kind); e != nil && e.Result == hookRunning {
			return point
		}
	}
	return ""
}

// adoptHookSession is reconcileSessions's branch for the project-hook shape:
// rec is a live session of a declared project-hook kind k, or, with k at
// unknownGateKind, of a kind no longer registered, adopted only when its
// project's hook state has it running (else it is not a hook session of
// ours). It is tracked under the hook's slot, holding the run's reservation,
// and ends through the hook's end callback.
func (d *Daemon) adoptHookSession(store session.Store, rec session.Session, k agent.Kind) {
	if rec.ProjectPath == "" || rec.TaskPath != "" {
		return
	}
	projectPath := project.CanonicalPath(rec.ProjectPath)
	kind, version := rec.Kind, rec.PromptVersion
	point := d.adoptedHookPoint(projectPath, kind)
	if point == "" {
		if k != unknownGateKind {
			d.audit.Log("session_reconcile_error", "id", rec.ID, "kind", rec.Kind, "path", projectPath,
				"err", "no hook of the project is running this kind")
		}
		return
	}
	key := hookSessionKey(projectPath, point, kind)
	cfg := runner.SessionConfig{}
	if k != unknownGateKind {
		cfg = d.reconciledConfig(rec, k)
	}
	if !d.beginHooks(projectPath, point) {
		return
	}
	sess := newReconciledSession(rec.ID, store, d.SandboxAlive)
	if !d.trackConfiguredSession(key, sess, k, "", cfg, func(waitErr error) {
		d.afterAdoptedHookSession(projectPath, point, kind, k, version, waitErr)
		d.hookSessionEnded(projectPath, point)
		d.resumeDrainedCleanup(projectPath)
		d.revisitIfUnread(projectPath)
	}) {
		// Already tracked: give back the reservation taken for it.
		d.endHooks(projectPath, point)
		return
	}
	d.audit.Log("session_reconciled", "key", key, "kind", rec.Kind, "id", rec.ID)
	if k == unknownGateKind {
		d.audit.Log("hook_kind_unregistered", "path", projectPath, "point", point, "kind", kind, "id", rec.ID)
	}
}

// afterAdoptedHookSession ends a hook session adopted from a previous daemon
// the way a live one at its point ends (afterPlanHookSession,
// afterIntegrateHookSession, afterIdleHookSession), with the launch-time
// state it would have had rebuilt from disk: the result file's path, the
// prompt version its session.json recorded and, at after_integrate, the task
// from the point's state. A hook whose kind is no longer registered is
// treated as a hook that cannot run once its session ends, whatever it
// wrote, unless the project pre-empted it: at after_plan and before_idle it
// blocks the project, at after_integrate it is logged.
func (d *Daemon) afterAdoptedHookSession(projectPath, point, kind string, k agent.Kind, version string, waitErr error) {
	if why := d.gatePreempted(projectPath); why != "" {
		d.preemptHook(projectPath, point, kind, why)
		return
	}
	if k != unknownGateKind {
		plan := runner.Plan{
			Kind:           k,
			ProjectPath:    projectPath,
			HookResultPath: runner.HookResultPath(projectPath, point, kind),
			HookPoint:      point,
		}
		switch point {
		case hookAfterIntegrate:
			plan.HookTask = d.pointState(projectPath, point).Task
			d.afterIntegrateHookSession(projectPath, plan, version, false, waitErr)
		case hookBeforeIdle:
			d.afterIdleHookSession(projectPath, plan, version, false, waitErr)
		default:
			d.afterPlanHookSession(projectPath, plan, version, false, waitErr)
		}
		return
	}
	gone := fmt.Errorf("%w %q: it is no longer registered; its session was adopted across a restart and ended", agent.ErrUnknownKind, kind)
	if point == hookAfterIntegrate {
		d.integrateHookUnusable(projectPath, kind, gone)
		d.runNextIntegrateHook(projectPath)
		return
	}
	p, err := project.Load(projectPath)
	if err != nil {
		d.endHooks(projectPath, point)
		d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
		return
	}
	if point == hookBeforeIdle {
		d.idleHookUnusable(projectPath, p, kind, gone)
		return
	}
	d.planHookUnusable(projectPath, p, kind, gone)
}

// preemptHook is a pre-empted hook session's end: its entry at point goes
// back to pending, so the hook re-runs once the project may run hooks again
// (resumePlanHooks, resumeIntegrateHooks, idleHooksDecision), and the run's
// reservation is released.
func (d *Daemon) preemptHook(projectPath, point, kind, why string) {
	if err := d.updateHookState(projectPath, point, func(s *hookState) bool {
		e := s.entry(kind)
		if e == nil || e.Result != hookRunning {
			return false
		}
		e.Result, e.At = hookPending, nil
		return true
	}); err != nil {
		d.audit.Log("hook_state_error", "path", projectPath, "point", point, "err", err.Error())
	}
	d.endHooks(projectPath, point)
	if why == "stopped" {
		d.audit.Log("session_end_skipped_stopped", "path", projectPath)
		return
	}
	d.audit.Log("hook_preempted", "path", projectPath, "point", point, "kind", kind, "reason", why)
}

// releaseOrphanedHooks puts a hook entry at running, at any hook point, that
// no tracked session is judging back to pending: its hook was lost while no
// daemon was watching, or while the project was stopped, so no end callback
// will ever write it. Hooks are idempotent, and the point's resume re-runs
// it. It runs once per project at startup, after reconcileSessions, and from
// enforceStopped. A point whose state file does not exist is left alone.
func (d *Daemon) releaseOrphanedHooks(projectPath string) {
	for _, point := range hookPoints {
		if _, err := os.Stat(hookStatePath(projectPath, point)); err != nil {
			continue
		}
		var released []string
		if err := d.updateHookState(projectPath, point, func(s *hookState) bool {
			released = released[:0]
			for i := range s.Hooks {
				e := &s.Hooks[i]
				if e.Result != hookRunning || d.hasSession(hookSessionKey(projectPath, point, e.Kind)) {
					continue
				}
				e.Result, e.At = hookPending, nil
				released = append(released, e.Kind)
			}
			return len(released) > 0
		}); err != nil {
			d.audit.Log("hook_state_error", "path", projectPath, "point", point, "err", err.Error())
			continue
		}
		if len(released) > 0 {
			d.audit.Log("hook_released", "path", projectPath, "point", point,
				"hooks", strings.Join(released, ","), "reason", "orphaned")
		}
	}
}

// killHookSessions closes every project hook session of the project at path:
// what `cleanup` does before the archive agent drains the project (M.4
// invariant 5). Each hook's end callback sees the cleanup, puts its entry
// back to pending and releases the run (gatePreempted); the hooks re-run once
// the cleanup is over (resumePlanHooks and the other points' resumes).
func (d *Daemon) killHookSessions(path string) {
	d.sessionsMu.Lock()
	entries := map[string]sessionEntry{}
	for key, e := range d.sessions {
		if p, _, _, ok := splitHookKey(key); ok && p == path {
			entries[key] = e
		}
	}
	d.sessionsMu.Unlock()

	for key, entry := range entries {
		if err := entry.sess.Close(); err != nil {
			d.audit.Log("session_close_error", "key", key, "err", err.Error())
			continue
		}
		d.audit.Log("session_stopped", "path", path, "key", key, "kind", entry.kind.String(), "reason", "cleanup")
	}
}
