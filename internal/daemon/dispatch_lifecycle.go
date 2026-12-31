package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/control"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/taskgraph"
)

// maxTaskAttempts is the retry budget enforced against task.Attempts. A task
// that fails when Attempts has already reached this value will not be
// restarted — instead the project transitions to blocked and the wolf agent
// is launched. The bound is intentionally a const: tests seed task files
// with a near-limit Attempts value to exercise the boundary.
const maxTaskAttempts = task.MaxAttempts

// afterTaskSession runs after a task agent's session has ended. It gives back
// the task's global token, re-reads the task file and decides the next action.
//
//   - status:success   → stamp succeeded_at; the task joins the commit queue,
//     and a scheduling pass starts its integration if the queue is free. In a
//     project with task gates (pipeline.task_gates) the gates run first, one
//     at a time, holding the task's token (startTaskGates); the task is
//     queued once they all pass
//   - status:failed    → restart (if attempts < maxTaskAttempts) or block
//   - status:running   → agent exited without writing a terminal status;
//     treated the same as failed (the agent crashed). The daemon wrote
//     running itself at dispatch (markTaskRunning), so this is the normal
//     shape of a crash.
//   - status:ready     → same as running — the dispatch-time running write
//     failed and the agent never moved the task on
//   - status:blocked   → the agent decided to block; project blocked
//     immediately (no retry)
//   - status:committed → task agent should not commit; treat as invariant
//     violation and block
func (d *Daemon) afterTaskSession(projectPath, taskPath string, p *project.Project) {
	// Released first, whatever the outcome, so no early return below can leak
	// it (X4), and so the task's own retry can take it again. The one
	// exception is a success its project's task gates must judge: the gate
	// runs hold the token, and the last one to end releases it (M.3).
	gates := d.gatesToRun(projectPath, taskPath, p)
	handedOver := false
	if len(gates) == 0 {
		d.releaseToken(taskPath)
	} else {
		// Any path below that does not hand the token to the gates gives it
		// back (releaseToken is idempotent).
		defer func() {
			if !handedOver {
				d.releaseToken(taskPath)
			}
		}()
	}
	if d.isStopped(projectPath) {
		// enforceStopped killed this session. Put the task back to ready (the
		// status dispatch moved it off), so a plain `:start` naturally
		// re-dispatches it without spending a retry. Retrying or blocking now
		// would fight the stop and could clobber it.
		d.releaseRunningTask(taskPath, "stopped")
		d.audit.Log("session_end_skipped_stopped", "path", projectPath)
		return
	}
	t, err := task.Load(taskPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			d.audit.Log("task_missing_after_session", "task", taskPath)
			d.transitionProjectBlocked(projectPath, p, "task file missing after session: "+taskPath)
			return
		}
		d.audit.Log("task_load_error", "task", taskPath, "err", err.Error())
		d.transitionProjectBlocked(projectPath, p, "task load error: "+err.Error())
		return
	}
	d.audit.Log("task_observed",
		"task", t.Name,
		"status", string(t.Status),
		"attempts", fmt.Sprintf("%d", t.Attempts),
		"after", "task-session",
	)
	switch t.Status {
	case task.StatusSuccess:
		d.restampBase(p, t)
		d.captureToolchain(projectPath, p, t)
		d.stampSucceeded(t)
		if len(gates) > 0 {
			handedOver = true // the gate runs own the token now
			d.startTaskGates(projectPath, p, t, gates)
			return
		}
		d.schedulePass(projectPath, p, passOpts{})
	case task.StatusFailed, task.StatusRunning, task.StatusReady:
		d.releaseToken(taskPath) // gatesToRun saw success; no gate runs now
		d.handleTaskFailure(projectPath, taskPath, p, t)
	case task.StatusBlocked:
		// The agent chose to block; the wolf will investigate. Keep the
		// sandbox for it to inspect (durably, across a manual relaunch).
		d.retainSandbox(taskPath, t)
		d.transitionProjectBlocked(projectPath, p,
			fmt.Sprintf("task %q reported blocked: %s", t.Name, t.BlockedReason))
	case task.StatusCommitted:
		// Task agents must not commit on their own.
		d.transitionProjectBlocked(projectPath, p,
			fmt.Sprintf("task %q ended with status=committed without commit agent", t.Name))
	}
}

// handleTaskFailure bumps Attempts and either resets the task to ready for
// another run, which a scheduling pass starts straight away (the task gets the
// slot its failed run just freed), or — if the retry budget is exhausted —
// leaves the task as failed and blocks the project. Either way a worktree task keeps its worktree
// and branch exactly as the failed attempt left them, dirty or not
// (docs/explanation/parallel-task-worktrees.md W6): the retry runs in the same worktree,
// and a blocked task's worktree is there for the wolf to inspect. The task file is written by the daemon, but
// task-file events are observation-only (handleTask), so no fsnotify loop is
// created. The relaunch moves the task straight on to running again.
func (d *Daemon) handleTaskFailure(projectPath, taskPath string, p *project.Project, t *task.Task) {
	if d.resetForRetry(projectPath, taskPath, p, t) {
		d.schedulePass(projectPath, p, passOpts{prefer: t.Name})
	}
}

// resetForRetry is handleTaskFailure without the scheduling pass: it resets
// the task to ready with one more attempt and reports true, or blocks the
// project (budget spent, or the save failed) and reports false.
func (d *Daemon) resetForRetry(projectPath, taskPath string, p *project.Project, t *task.Task) bool {
	if t.Attempts >= maxTaskAttempts {
		d.audit.Log("task_retry_exhausted",
			"path", projectPath,
			"task", t.Name,
			"attempts", fmt.Sprintf("%d", t.Attempts),
			"cause", "failure",
		)
		// Retries are done and the project is about to block for the wolf.
		// Keep this task's sandbox so it can be inspected — the failed run's
		// wrapper already preserved it; persist the flag so it survives a
		// manual relaunch and shows up in the task file.
		d.retainSandbox(taskPath, t)
		reason := fmt.Sprintf("task %q failed after %d attempts", t.Name, t.Attempts)
		if t.FailureReason != "" {
			reason += ": " + t.FailureReason
		}
		d.transitionProjectBlocked(projectPath, p, reason)
		return false
	}
	updated := *t
	updated.Attempts++
	updated.Status = task.StatusReady
	updated.FailureReason = ""
	if err := task.Save(taskPath, &updated); err != nil {
		d.audit.Log("task_save_error", "task", taskPath, "err", err.Error())
		d.transitionProjectBlocked(projectPath, p, "task save error: "+err.Error())
		return false
	}
	d.audit.Log("task_retry",
		"path", projectPath,
		"task", updated.Name,
		"attempts", fmt.Sprintf("%d", updated.Attempts),
		"cause", "failure",
	)
	t.Attempts, t.Status, t.FailureReason = updated.Attempts, updated.Status, updated.FailureReason
	return true
}

// stampSucceeded records when the daemon first saw t at success: its place in
// the commit queue, which is FIFO by succeeded_at (S5). A task that already
// has one keeps it (a transient integration retry puts it back to success).
func (d *Daemon) stampSucceeded(t *task.Task) {
	if t.SucceededAt != nil {
		return
	}
	now := d.clock()
	var stamped bool
	if err := task.Update(t.Path, func(cur *task.Task) bool {
		if cur.Status != task.StatusSuccess || cur.SucceededAt != nil {
			return false
		}
		cur.SucceededAt = &now
		stamped = true
		return true
	}); err != nil {
		d.audit.Log("task_save_error", "task", t.Path, "err", err.Error())
		return
	}
	if stamped {
		t.SucceededAt = &now
	}
}

// retainSandbox persists save_sandbox: true on a task whose sandbox should be
// kept for post-mortem inspection — a terminal failure (retries exhausted) or
// an agent-reported block, both of which route to the wolf agent. The wrapper
// of the run that just ended already preserved the live sandbox by reading the
// task's non-success status; this write makes that retention visible in the
// task file and durable across a manual relaunch. It is only called on terminal
// paths with no further automatic retry, so a later successful run can't inherit
// the flag and leak its sandbox. Best-effort: a save failure is logged, not
// fatal — the project is being blocked regardless. No-op if already set.
func (d *Daemon) retainSandbox(taskPath string, t *task.Task) {
	if t.SaveSandbox {
		return
	}
	t.SaveSandbox = true
	if err := task.Save(taskPath, t); err != nil {
		d.audit.Log("task_save_error", "task", taskPath, "err", err.Error())
		return
	}
	d.audit.Log("sandbox_retained", "task", t.Name)
}

// afterCommitSession runs after a commit agent's session has ended. The
// commit agent should have moved the task to status:committed. We reload the
// graph and either dispatch the next ready task or transition the project to
// done if every task is committed. A committed task is then queued for the
// project's after_integrate hooks (queueIntegrateHooks), which cannot change
// any of that.
//
// For a worktree task (il set) any other outcome is routed on the commit
// agent's integration report (docs/explanation/parallel-task-worktrees.md I4,
// routeIntegrationFailure): a conflict or failed build check re-runs the task,
// a transient failure relaunches the commit agent, a partial publish or a
// broken invariant blocks. For a legacy or push task any other terminal state
// is treated as a hard failure — the project is blocked for the wolf agent to
// investigate.
//
// done releases the session's commit reservation. It is called right before
// the scheduling pass that starts the next integration, so that pass sees the
// queue free; the caller also releases it after this returns (endCommit runs
// once), which covers every early return.
func (d *Daemon) afterCommitSession(projectPath, taskPath string, p *project.Project, startFailure string, il *integrationLaunch, done func()) {
	if done == nil {
		done = func() {}
	}
	if d.isStopped(projectPath) {
		// Same guard as afterTaskSession: a commit agent enforceStopped killed
		// mid-commit leaves the task at whatever non-committed status it had
		// (typically success), which `:start` resumes via the normal
		// resume-pending-commit path — not by blocking the project here.
		d.audit.Log("session_end_skipped_stopped", "path", projectPath)
		return
	}
	t, err := task.Load(taskPath)
	if err != nil {
		d.audit.Log("task_load_error", "task", taskPath, "err", err.Error())
		d.transitionProjectBlocked(projectPath, p, "task load error after commit: "+err.Error())
		return
	}
	d.audit.Log("task_observed",
		"task", t.Name,
		"status", string(t.Status),
		"after", "commit-session",
	)
	if t.Status != task.StatusCommitted {
		if il != nil {
			d.routeIntegrationFailure(projectPath, p, t, startFailure, il, done)
			return
		}
		reason := fmt.Sprintf("commit agent ended with task %q in status %q", t.Name, t.Status)
		if startFailure != "" {
			// The agent never ran: say why, rather than leave the wolf (and the
			// TUI) to guess from a task that is still at success.
			reason = fmt.Sprintf("commit agent for %q could not start: %s", t.Name, startFailure)
		}
		d.transitionProjectBlocked(projectPath, p, reason)
		return
	}
	if !d.finishCommittedTask(projectPath, p, t) {
		return
	}
	if il != nil {
		d.auditVerifyCheck(projectPath, t, il)
		d.audit.Log("integration_succeeded", "path", projectPath, "task", t.Name,
			"commits", formatCommits(t.Commits), "fast_forward", strconv.FormatBool(il.fastPath(t)))
		d.auditTouches(projectPath, p, t, il)
	}

	// Stamp the completion time the first time we observe the task committed,
	// then re-save. This runs after the commit agent's session has ended, so
	// the daemon write can't race or be clobbered by the agent. A save failure
	// is non-fatal — it's only display metadata, not worth blocking the project
	// over. The TUI sorts the Tasks pane by this so tasks show in run order.
	if t.CompletedAt == nil {
		now := time.Now()
		t.CompletedAt = &now
		if err := task.Save(taskPath, t); err != nil {
			d.audit.Log("task_save_error", "task", taskPath, "err", err.Error())
		} else {
			d.audit.Log("task_completed_stamped", "task", t.Name, "at", now.UTC().Format(time.RFC3339))
		}
	}

	// One pass both starts the next integration and fills the task slots the
	// newly committed task freed; its dependents are Ready now (S5). A fully
	// committed graph completes the project, whatever its status, as it
	// always has (after its before_idle hooks, when it has any).
	done()
	d.schedulePass(projectPath, p, passOpts{complete: true})
	// The project's after_integrate hooks, informational only, run after the
	// pass, so they never delay the next integration (M.2).
	d.queueIntegrateHooks(projectPath, p, t.Name)
}

// finishCommittedTask is the one place that tells a worktree task from a
// legacy one at `committed` (docs/explanation/parallel-task-worktrees.md D7), keyed on
// "does this task have a task_branch?". A legacy task — every task today, and
// any task an older daemon started — was committed straight onto the shared
// tree by the commit agent, so there is nothing to verify or clean up. It
// reports whether afterCommitSession should carry on dispatching.
//
// A worktree task is finished by finishWorktreeTask: the ancestor check that
// its branch landed on the shared branch, then the W6 cleanup. A daemon with
// no git-backed workspaces can't run those, so it finishes such a task the
// legacy way.
func (d *Daemon) finishCommittedTask(projectPath string, p *project.Project, t *task.Task) bool {
	if !t.HasTaskBranch() || !d.worktreesEnabled() {
		return true // legacy: committed in the shared tree
	}
	return d.finishWorktreeTask(projectPath, p, t)
}

// markTaskRunning persists the ready → running transition for a task the
// daemon is about to hand to an agent, so the task file (and with it the TUI
// and the state snapshot, which render it verbatim) says running for as long as
// an agent owns the task. It used to be left to the task agent, which might do
// it late or never, so a working task could sit at ready for its whole run.
//
// Only a task still at ready on disk is moved — the caller's copy may be stale,
// and a status anything other than ready belongs to someone else. Every other
// field is preserved (task.Update). It reports whether it wrote running, so a
// launch that then fails can undo exactly its own write (releaseRunningTask). A
// save failure is logged, not fatal: the launch proceeds and the task simply
// shows ready, as it always used to.
//
// prompt, when not empty, is the short version of the prompt the task's agent
// is about to be launched with; it is written as resolved_prompt in the same
// update (docs/proposals/agent-extensibility.md X.4). A push task, which runs
// no agent, passes "".
func (d *Daemon) markTaskRunning(t *task.Task, prompt string) bool {
	marked := false
	err := task.Update(t.Path, func(cur *task.Task) bool {
		if cur.Status != task.StatusReady {
			return false
		}
		cur.Status = task.StatusRunning
		if prompt != "" {
			cur.ResolvedPrompt = prompt
		}
		marked = true
		return true
	})
	if err != nil {
		d.audit.Log("task_save_error", "task", t.Path, "err", err.Error())
		return false
	}
	if marked {
		t.Status = task.StatusRunning
		if prompt != "" {
			t.ResolvedPrompt = prompt
		}
		d.audit.Log("task_running", "task", t.Name)
	}
	return marked
}

// releaseRunningTask moves a task the daemon marked running back to ready
// because no agent is (any longer) working it and no session-end callback will
// judge the run: the launch failed, the project was stopped, or the session
// that owned it was lost across a daemon restart. This is exactly the state the
// task was in before markTaskRunning existed, so those paths re-dispatch it as
// they always did — without spending a retry attempt. A task at any other
// status is left alone. Best-effort: errors are logged.
func (d *Daemon) releaseRunningTask(taskPath, why string) {
	released, name := false, ""
	err := task.Update(taskPath, func(t *task.Task) bool {
		if t.Status != task.StatusRunning {
			return false
		}
		t.Status = task.StatusReady
		released, name = true, t.Name
		return true
	})
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			d.audit.Log("task_save_error", "task", taskPath, "err", err.Error())
		}
		return
	}
	if released {
		// path and task identify the task as every task event does (D3);
		// task_path is the file, which is what this event used to carry.
		projectPath := filepath.Join(filepath.Dir(filepath.Dir(taskPath)), project.FileName)
		d.audit.Log("task_released", "path", projectPath, "task", name, "task_path", taskPath, "why", why)
	}
}

// taskSessionLive reports whether a task agent (in the task's #task:<name>
// slot) or the commit agent (in #commit) is working the named task.
func (d *Daemon) taskSessionLive(projectPath, taskName string) bool {
	d.sessionsMu.Lock()
	defer d.sessionsMu.Unlock()
	if _, ok := d.sessions[taskSessionKey(projectPath, taskName)]; ok {
		return true
	}
	e, ok := d.sessions[commitSessionKey(projectPath)]
	return ok && e.taskName == taskName
}

// releaseOrphanedTasks runs once per project at startup, after
// reconcileSessions has adopted whatever sessions survived the restart: a
// task still at running with no adopted session working it lost its agent
// while no daemon was watching (the wrapper died, or a non-detachable session
// was closed at shutdown), so nothing will ever call afterTaskSession for it.
// It goes back to ready so the startup dispatch picks it up again — without
// this, Ready() would skip it forever and the project would strand.
//
// A push task at running has no session at all: the daemon itself was pushing
// it (startPushTask) when it died. Released to ready, it is re-run by the
// first scheduling pass; the push is idempotent (a remote already at the
// local tip is "nothing to push", which succeeds).
func (d *Daemon) releaseOrphanedTasks(projectPath string) {
	tasksDir := filepath.Join(filepath.Dir(projectPath), "tasks")
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".yaml" {
			continue
		}
		path := filepath.Join(tasksDir, e.Name())
		t, err := task.Load(path)
		if err != nil || t.Status != task.StatusRunning {
			continue
		}
		if d.taskSessionLive(projectPath, t.Name) {
			continue
		}
		why := "orphaned"
		if t.IsPushTask() {
			why = "push_interrupted"
		}
		d.releaseRunningTask(path, why)
	}
}

// launchCommitAgent takes the project's commit reservation and starts the
// commit agent for t: the relaunch of a transient integration retry, which
// keeps the same task at the head of the queue (S5). Everything else starts
// integrations through schedule, which reserves under its lock.
func (d *Daemon) launchCommitAgent(projectPath string, p *project.Project, t *task.Task) {
	if d.runner == nil {
		return
	}
	d.beginCommit(projectPath, t.Name)
	d.startCommitAgent(projectPath, p, t)
}

// startCommitAgent starts the commit agent for the head of the commit queue,
// in the #commit slot, with the commit reservation already taken (beginCommit);
// it is released once afterCommitSession has routed the outcome, or here when
// no session starts. The agent runs in the project's shared workspace — it
// needs the repos checked out so it can `git commit` inside each one, and for
// a worktree task the shared branch it fast-forwards is checked out there too.
// On session end the daemon re-reads the task and routes the outcome. A push
// task gets no agent: under the same reservation the daemon pushes it itself
// (startPushTask).
func (d *Daemon) startCommitAgent(projectPath string, p *project.Project, t *task.Task) {
	key := commitSessionKey(projectPath)
	var once sync.Once
	release := func() { once.Do(func() { d.endCommit(projectPath) }) }
	if d.hasSession(key) {
		release()
		d.audit.Log("session_skip_duplicate", "path", projectPath, "kind", agent.CommitAgent.String(), "task", t.Name)
		return
	}
	if t.IsPushTask() {
		// A push task has no code work and no agent: the daemon publishes the
		// project branch itself, on the host (push.go).
		d.startPushTask(projectPath, p, t, release)
		return
	}
	root := filepath.Dir(projectPath)
	plan := runner.Plan{
		Kind:        agent.CommitAgent,
		Branch:      p.Branch,
		Repos:       workspaceReposFor(p),
		ProjectPath: projectPath,
		TasksDir:    filepath.Join(root, "tasks"),
		TaskPath:    t.Path,
		TaskName:    t.Name,
		// Commit runs in a sandbox of its own (<work-stream>-<task>-commit,
		// see runner.SandboxNameFor), mounting the shared workspace rather
		// than the task's worktree; it gets the task's MCPs and policies so
		// it can reach whatever the task could.
		StaticMCPs:  t.StaticMCPs,
		Policies:    t.Policies,
		SaveSandbox: t.SaveSandbox,
		// Commit runs under the task's model for now; it may get its own later.
		Model: t.Model,
		// ...and in the task's harness (the project's when the task has
		// none), so a verify: check runs on the task's tool chain.
		Harness: taskHarness(p, t),
		// The commit agent never pushes: a push task is executed by the daemon
		// (startPushTask, above).
	}
	// A worktree task's commit agent lands its branch on the shared branch
	// instead of committing the shared tree (the commit prompt's worktree
	// branch). prepareIntegration first makes an interrupted integration safe
	// to run again (X7); a dirty shared tree blocks rather than being guessed
	// at (I3).
	wtMu := d.worktreeLock(projectPath)
	wtMu.Lock()
	// Provision the shared workspace here, under the project's worktree lock,
	// rather than leave it to the runner: a task launch of the same pass may
	// be provisioning it at the same moment, and two first-time provisions of
	// one workspace collide. The runner's own Create then finds it in place.
	// An error is left for the runner to report as the launch failure.
	if d.runner.Workspaces != nil {
		_, _ = d.runner.Workspaces.Create(d.ctx, p.Branch, plan.Repos)
	}
	il, err := d.commitWorktree(projectPath, p, t, &plan)
	wtMu.Unlock()
	if err != nil {
		release()
		d.audit.Log("integration_prepare_error", "path", projectPath, "task", t.Name, "err", err.Error())
		d.transitionProjectBlocked(projectPath, p,
			fmt.Sprintf("cannot integrate task %q: %v", t.Name, err))
		return
	}
	if il != nil {
		d.audit.Log("integration_started", "path", projectPath, "task", t.Name,
			"queue_depth", strconv.Itoa(d.queueDepth(projectPath)), "base", formatCommits(t.Base), "onto", formatOnto(il.onto))
	}
	// The reservation outlives the session: it is released only once
	// afterCommitSession has routed the outcome (live.commit_reserved, X3).
	tracked, err := d.startSessionTracked(key, plan, func(waitErr error) {
		startFailure := ""
		if waitErr != nil {
			startFailure = d.runner.StartFailure(plan)
		}
		d.afterCommitSession(projectPath, plan.TaskPath, p, startFailure, il, release)
		release()
		d.resumeDrainedCleanup(projectPath)
		d.revisitIfUnread(projectPath)
	})
	if err != nil || !tracked {
		release() // no session, so no afterCommitSession either
	}
	if err != nil {
		d.transitionProjectBlocked(projectPath, p,
			fmt.Sprintf("commit agent failed to start for %q: %v", t.Name, err))
	}
}

// transitionProjectIdle writes the project file with status:idle and
// updated_by:daemon — the "genuinely at rest, nothing being watched" case
// (see transitionProjectComplete, which is what decides between this and
// arming the PR watch instead). The daemon write self-filters in
// handleProject so this will not retrigger dispatch.
//
// A project with a live cron schedule keeps it: idle is the resting state
// between cycles, not the end of the work stream, and the next firing is what
// flips it back to ready for a re-plan (see requestCronReplan). Unregistering
// here — which this function used to do unconditionally — made every cron
// project a one-shot, because the schedule died on the first completion and
// nothing re-registered it while the file sat untouched.
//
// What stops such a project waking up forever is its stop condition, not this
// transition: every schedule must declare `cron_until` or `cron_max_runs` (see
// registerCronIfAny), and once that trips the schedule unregisters itself. So a
// finished one-shot — no cron, or a cron that has expired — still gets dropped
// here.
func (d *Daemon) transitionProjectIdle(projectPath string, p *project.Project) {
	if saved, err := d.setStatus(projectPath, p, project.StatusIdle, nil); err != nil {
		d.audit.Log("project_save_error", "path", projectPath, "err", err.Error())
		return
	} else if saved == nil {
		return
	}
	if d.scheduler != nil {
		if recurring := p.Cron != "" && !p.CronExpired(); recurring {
			d.audit.Log("cron_kept_on_idle", "path", projectPath, "spec", p.Cron)
		} else {
			d.scheduler.Unregister(projectPath)
		}
		// The PR-resolution poll (if any) is done once the project settles at
		// idle-and-not-watching.
		d.scheduler.Unregister(reviewPollKey(projectPath))
	}
	d.clearReviewState(projectPath)
	d.audit.Log("project_idle", "path", projectPath)
}

// transitionProjectBlocked writes status:blocked to the project file as the
// daemon (no fsnotify loop), pings the user via the configured notifier,
// and launches the wolf agent to investigate. Idempotent: calling it again
// while the wolf agent is already running is a session-dedup no-op.
//
// A project that is already blocked on disk — a sibling task failing while the
// wolf works on the first block (X3) — keeps its block: the new reason is
// appended to blocked_reason (`…; also: <reason>`) and logged as
// project_block_additional, with no second notification. The wolf is told to
// re-read project.yaml before handing back.
//
// The block is written over the file as it is on disk when it can be read,
// not over the caller's copy: with tasks in flight that copy is often a
// session's launch-time one, and writing it back would undo whatever changed
// since (a `cleanup: true` request, a human's edit).
func (d *Daemon) transitionProjectBlocked(projectPath string, p *project.Project, reason string) {
	var updated project.Project
	already, appended := false, false
	_, err := d.updateProject(projectPath, p, func(cur *project.Project) bool {
		defer func() { updated = *cur }()
		if cur.Status == project.StatusBlocked && cur.BlockedReason != "" {
			already = true
			if cur.BlockedReason == reason || strings.Contains(cur.BlockedReason, "; also: "+reason) {
				return false
			}
			cur.BlockedReason += "; also: " + reason
			appended = true
			return true
		}
		cur.Status = project.StatusBlocked
		cur.BlockedReason = reason
		return true
	})
	if err != nil {
		d.audit.Log("project_save_error", "path", projectPath, "err", err.Error())
		// Even if we couldn't persist the block status, still launch wolf —
		// the in-memory state is enough to drive the agent.
	}
	if already {
		if appended {
			d.audit.Log("project_block_additional", "path", projectPath, "reason", reason)
		}
		// A wolf already running keeps its session (launchWolfAgent
		// dedups); one is started only if none is.
		d.launchWolfAgent(projectPath, &updated, updated.BlockedReason)
		return
	}
	d.audit.Log("project_blocked", "path", projectPath, "reason", reason)
	d.notifyProblem(projectPath, "blocked: "+reason,
		"Project blocked: "+workStreamName(projectPath),
		fmt.Sprintf("%s is blocked.\n\nreason: %s\nproject: %s", workStreamName(projectPath), reason, projectPath))
	// A blocked project needs a human via the wolf, not a background PR poll —
	// stop polling until the block is resolved (the resolving agent's status
	// write re-arms it if the project returns to reviewing).
	if d.scheduler != nil {
		d.scheduler.Unregister(reviewPollKey(projectPath))
	}
	d.clearReviewState(projectPath)
	if err := d.notifier.Send("Project blocked", reason); err != nil {
		d.audit.Log("notify_error", "err", err.Error())
	}
	d.launchWolfAgent(projectPath, &updated, reason)
}

// launchWolfAgent starts the wolf agent in the project's control directory.
// It populates the FailedTasks slice in the Plan so the rendered prompt and
// .orch/context.yaml both surface which tasks need attention. It also reads
// back the project's durable blocked-session record (see
// project.BlockedSessionPath), if a prior wolf invocation left one, and folds
// its summary/attempted fields into the Plan alongside BlockedReason so the
// wolf starts up with that context instead of re-deriving it from scratch.
//
// As with the other project-root agents, the session-end callback re-runs
// handleProject so that if wolf flipped the project back to ready/working,
// the daemon picks up where things left off.
//
// When the runner has an AcpLauncher the wolf is a persistent ACP session (see
// runner.Runner.UsesACP) that ends when the wolf is done — concretely, once the
// project has stayed out of `blocked` for the wrapper's unblock grace — and not
// merely when its first turn finishes. The session-end callback below therefore
// fires then, and revisitProject routes on whatever status the wolf left. If the
// project is blocked AGAIN while an old wolf is still inside that grace window,
// the dedup above keeps the old session (and its conversation) rather than
// racing a second wolf for the same sandbox; its wrapper sees the re-block and
// does not end, so the user simply keeps talking to the same wolf.
func (d *Daemon) launchWolfAgent(projectPath string, p *project.Project, reason string) {
	if d.runner == nil {
		return
	}
	// The wolf is tracked under a key distinct from the project path so it can
	// run in tandem with the project's other agents: summoning the wolf while a
	// task/commit/planning session is live must bring it up immediately rather
	// than waiting for the project's single main slot to free up. Dedup is
	// against that wolf key, so a second summon while a wolf is already running
	// is still a no-op.
	key := wolfSessionKey(projectPath)
	if d.hasSession(key) {
		d.audit.Log("session_skip_duplicate", "path", projectPath, "kind", agent.WolfAgent.String())
		return
	}
	root := filepath.Dir(projectPath)
	tasksDir := filepath.Join(root, "tasks")

	blockedSessionPath := project.BlockedSessionPath(projectPath)
	var priorSummary string
	var priorAttempted []string
	if bs, err := project.LoadBlockedSession(blockedSessionPath); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			d.audit.Log("blocked_session_load_error", "path", blockedSessionPath, "err", err.Error())
		}
	} else {
		priorSummary = bs.Summary
		priorAttempted = bs.Attempted
	}

	plan := runner.Plan{
		Kind:                    agent.WolfAgent,
		WorkingDir:              root,
		ProjectPath:             projectPath,
		TasksDir:                tasksDir,
		Branch:                  p.Branch,
		Repos:                   workspaceReposFor(p),
		FailedTasks:             failedOrBlockedTaskPaths(tasksDir),
		GatedTasks:              gatedTasks(tasksDir),
		InFlightTasks:           d.inFlightTasks(projectPath),
		BlockedReason:           reason,
		BlockedSessionPath:      blockedSessionPath,
		BlockedSessionSummary:   priorSummary,
		BlockedSessionAttempted: priorAttempted,
		// The wolf is conversational: when it runs under ACP its wrapper must
		// outlive client disconnects (TUI restarts, a channel tuning in) rather
		// than exit after the first turn like the one-shot agents. It ends when
		// the project leaves `blocked` (the wolf resolved it), on the idle
		// timeout, or when the wolf itself exits — see acpwrapper.Config.Persistent.
		// Ignored on the host terminal-tab path, where the claude process is already
		// long-lived.
		Persistent: true,
		// In the project's harness, so it can run the project's tool chain
		// while it diagnoses; the host-path wolf has no image.
		Harness: d.wolfHarness(projectPath, p),
	}
	if d.snapshot.path != "" {
		// The live answer to "is an integration in flight?" is the snapshot's
		// live.integrating / live.commit_reserved (X3). The snapshot is
		// replaced by rename, so its whole directory is mounted, read-only.
		plan.Observe.SnapshotFile = d.snapshot.path
		plan.ReadOnlyMounts = []string{filepath.Dir(d.snapshot.path)}
	}
	d.audit.Log("wolf_dispatch", "path", projectPath, "reason", reason)
	// Ignore start error here: the project is already blocked, recursing
	// into transitionProjectBlocked would loop. The session_start_error
	// audit entry plus the notification we already sent are enough to
	// surface the failure. onEnd revisits under the real project path (not the
	// wolf key) so post-wolf re-evaluation reloads the actual project.yaml.
	//
	// The wolf's start message goes out only once the session is really up —
	// not on a failed launch, and not on the dedup no-op above — and is sent
	// asynchronously so a slow or broken channel can never stall dispatch.
	ann := newWolfAnnouncement()
	started, _ := d.startSessionTracked(key, plan, func(error) {
		d.announceWolfEnd(ann, projectPath)
		d.revisitProject(projectPath)
	})
	if started {
		d.announceWolfStart(ann, key, projectPath, d.sessionName(key), reason, plan.FailedTasks)
	}
}

// launchArchiveAgent starts the archive (cleanup) agent for a project whose
// `cleanup: true` request flag the daemon has just observed (see
// project.Project.Cleanup for the full contract). Unlike the other project-root
// agents it gets no WorkingDir: its job — `git status` and a final commit —
// happens in the repos, so the runner provisions/resolves the project's wsp
// workspace from Branch + Repos exactly as it does for task and commit agents.
//
// Like the wolf, it is tracked under a key of its own so it can run in tandem
// with whatever the project's main slot is doing and dedup independently of it.
// Dedup is against the in-flight guard rather than that key, because the guard
// also covers the window between the session ending and the request flag being
// cleared — see beginCleanup.
//
// It never pushes, so its sandbox gets no egress to the git host: on session
// end afterArchiveSession publishes what it committed, clears the flag, and
// archives the project or resumes normal routing.
func (d *Daemon) launchArchiveAgent(projectPath string, p *project.Project) {
	if d.runner == nil {
		return
	}
	if !d.beginCleanup(projectPath) {
		d.audit.Log("session_skip_duplicate", "path", projectPath, "kind", agent.ArchiveAgent.String())
		return
	}
	// p may be stale: the event that carried it can have been read before a
	// previous archive run finished, and handled only after that run cleared the
	// request flag and released the reservation above. Re-read now that we hold
	// the slot — a clear always lands on disk before endCleanup, so a request
	// that has already been served can't be mistaken for a fresh one.
	cur, err := project.Load(projectPath)
	if err == nil && !cur.Cleanup {
		d.audit.Log("archive_skip_stale", "path", projectPath)
		d.endCleanup(projectPath)
		return
	}
	// A `cleaned: true` already on disk is a previous run's, left by a daemon
	// that died before its session-end clear: it says nothing about this run.
	if err == nil && cur.Cleaned {
		if _, err := d.updateProject(projectPath, cur, func(c *project.Project) bool {
			if !c.Cleaned {
				return false
			}
			c.Cleaned = false
			return true
		}); err != nil {
			d.audit.Log("project_save_error", "path", projectPath, "err", err.Error())
			d.endCleanup(projectPath)
			return
		}
	}
	// Drain, then archive (X6): the archive agent waits for every task agent
	// and integration still in flight. schedule admits no new task while
	// cleanup is set, and the last session end to find nothing in flight
	// revisits the project (resumeDrainedCleanup), which lands back here.
	if d.projectBusy(projectPath) {
		d.audit.Log("archive_waiting_in_flight", "path", projectPath,
			"tasks", strconv.Itoa(d.liveTaskSessions(projectPath)+len(d.admittingNames(projectPath))),
			"commit_reserved", strconv.FormatBool(d.commitReserved(projectPath)))
		d.endCleanup(projectPath)
		return
	}
	// Before launch (W6, X6 step 4): drop the committed tasks' worktrees and
	// collect what still holds unintegrated work, which the agent reports.
	unintegrated := d.prepareArchive(projectPath, p)
	root := filepath.Dir(projectPath)
	plan := runner.Plan{
		Kind: agent.ArchiveAgent,
		// No WorkingDir on purpose: the runner resolves the wsp workspace.
		Branch:      p.Branch,
		Repos:       workspaceReposFor(p),
		ProjectPath: projectPath,
		TasksDir:    filepath.Join(root, "tasks"),
		// No Policies: the daemon pushes, so the sandbox needs no egress.
		UnintegratedTasks: unintegrated,
	}
	// The agent also gets a writable backup mount, the project's dispatch
	// backup dir (<orch-root>/<name>.backup). A sandbox mount needs an existing
	// path, so create it first; without it the agent just runs with no backup
	// mount. The archive itself lands in <orch-root>.backup/, so a successful
	// one removes this dir again (removeDispatchBackupDir); a failed one keeps
	// it for the retry.
	if backup := control.DispatchBackupDir(root); backup != "" {
		if err := os.MkdirAll(backup, 0o755); err != nil {
			d.audit.Log("archive_backup_dir_error", "path", projectPath, "dir", backup, "error", err.Error())
		} else {
			plan.WritableMounts = []string{backup}
		}
	}
	d.audit.Log("archive_dispatch", "path", projectPath, "branch", p.Branch)
	if err := d.startSession(archiveSessionKey(projectPath), plan, func(waitErr error) {
		d.afterArchiveSession(projectPath, waitErr)
	}); err != nil {
		// Nothing started, so afterArchiveSession will never run to release the
		// guard — release it here. `cleanup: true` deliberately stays on disk:
		// the request is still outstanding, so the next project event (or a
		// daemon restart) retries it. We don't block the project either; a
		// cleanup that couldn't start shouldn't derail the work itself. The
		// session_start_error entry startSession logged carries the reason.
		d.endCleanup(projectPath)
		d.notifyProblem(projectPath, "cleanup_launch_failed",
			"Cleanup agent failed to start: "+workStreamName(projectPath),
			fmt.Sprintf("The cleanup agent for %s could not be launched: %v\nproject: %s\n\nThe cleanup request is still pending.", workStreamName(projectPath), err, projectPath))
	}
}

// afterArchiveSession is the archive agent's session-end callback. It re-reads
// the project file and does three things, in this order:
//
//  1. If the agent set `cleaned: true` and its session ended cleanly, publishes
//     every repo that is ahead of its remote (publishArchive). The agent never
//     pushes; this is the daemon's push, verified and audit-logged.
//  2. Clears the `cleanup: true` request flag (and the agent's `cleaned`),
//     written as the daemon, setting `archive: true` in the same write only
//     when the push succeeded. The clear is the crash guard for the whole
//     feature: while the flag is set every dispatch of this project launches
//     the archive agent, so leaving it set would relaunch in a loop. It is
//     cleared whether the cleanup succeeded or not — an agent that gave up, or
//     a rejected push, should not be restarted on the next unrelated file
//     event; the user re-issues `:cleanup`. A daemon that dies before the
//     clear leaves the request on disk, and the retry re-runs the (idempotent)
//     push.
//  3. Archives the project on success, else revisits it so normal status
//     routing resumes.
//
// The order matters. `archive: true` is never on disk before the push it
// stands for has landed, and the archive moves the directory only after the
// flag is cleared. revisitProject deliberately bypasses handleProject's
// daemon-write filter and re-reads from disk, so it must not run until the
// cleared flag has landed — otherwise it would read the request back and
// dispatch a second archive agent. If the clear fails to persist we skip the
// revisit entirely for the same reason.
//
// A cleanup that did not finish — the agent never set `cleaned: true`, or the
// push failed — is recorded and notified, not punished: the project is left
// exactly as it was (nothing is archived without the flag), so there is
// nothing here worth blocking over.
func (d *Daemon) afterArchiveSession(projectPath string, waitErr error) {
	// Held until every step below is done, so a late project.yaml event — the
	// agent's own `cleaned: true` write, typically — can't slip in and launch a
	// second agent while we are still pushing or clearing the request.
	defer d.endCleanup(projectPath)

	p, err := project.Load(projectPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
		}
		return
	}
	// The cleanup succeeded only if the agent set `cleaned: true`, its
	// session ended cleanly AND the daemon's push succeeded. Anything else is
	// recorded, not archived.
	var reason string
	switch {
	case waitErr != nil:
		reason = fmt.Sprintf("archive session exited with error: %v", waitErr)
	case !p.Cleaned:
		reason = "session ended without the agent setting cleaned: true"
	default:
		if err := archivePublish(d, projectPath, p); err != nil {
			d.audit.Log("archive_push_failed", append([]string{"path", projectPath, "err", err.Error()}, pushErrorAttrs(err)...)...)
			reason = fmt.Sprintf("the daemon's push failed, so the project was not archived: %v", err)
		}
	}
	succeeded := reason == ""
	if !succeeded {
		d.audit.Log("archive_incomplete", "path", projectPath, "reason", reason)
		d.notifyProblem(projectPath, "cleanup_incomplete",
			"Cleanup incomplete: "+workStreamName(projectPath),
			fmt.Sprintf("The cleanup of %s did not complete.\n\n%s\nproject: %s", workStreamName(projectPath), reason, projectPath))
	}
	if p.Cleanup || p.Cleaned || succeeded {
		if _, err := d.updateProject(projectPath, p, func(cur *project.Project) bool {
			if !cur.Cleanup && !cur.Cleaned && (!succeeded || cur.Archive) {
				return false
			}
			cur.Cleanup = false
			cur.Cleaned = false
			if succeeded {
				cur.Archive = true
			}
			return true
		}); err != nil {
			d.audit.Log("project_save_error", "path", projectPath, "err", err.Error())
			return
		}
		d.audit.Log("cleanup_flag_cleared",
			"path", projectPath,
			"archive", fmt.Sprintf("%t", succeeded || p.Archive),
		)
	}
	// Archive only after the request flag is cleared: the flag is the crash
	// guard, and once the directory has moved there is nothing left to write.
	// The cleanup reservation (endCleanup, deferred above) is still held, so
	// the watcher events the move produces can't launch another agent.
	if succeeded {
		if dest, err := d.archiveProject(projectPath); err != nil {
			d.audit.Log("archive_failed", "path", projectPath, "error", err.Error())
			d.notifyArchiveFailure(projectPath, err)
			// The project stays in place; fall through and resume routing.
		} else {
			d.audit.Log("archived", "path", projectPath, "dest", dest)
			d.removeDispatchBackupDir(projectPath, control.DispatchBackupDir(filepath.Dir(projectPath)))
			// The project directory is gone: nothing to revisit.
			return
		}
	}
	d.revisitProject(projectPath)
}

// archiveProject moves the cleaned-up project out of its orch root into
// <root>.backup/ and removes its wsp workspace (control.Archive). The root is
// the project directory's parent, matching how control.Archive validates it.
func (d *Daemon) archiveProject(projectPath string) (string, error) {
	var wsp control.WorkspaceRemover
	if d.runner != nil && d.runner.Workspaces != nil {
		wsp = d.runner.Workspaces
	}
	// The project must be a direct child of a watched root; never infer the
	// root from the path alone, or a project sitting at a root's top level
	// would have the root itself moved.
	root := filepath.Dir(filepath.Dir(projectPath))
	watched := false
	for _, r := range d.roots {
		if filepath.Clean(r) == filepath.Clean(root) {
			watched = true
			break
		}
	}
	if !watched {
		return "", fmt.Errorf("%s is not a project directly under a watched root", projectPath)
	}
	return control.Archive(root, projectPath, wsp)
}

// notifyArchiveFailure is the single seam called when archiving a cleaned-up
// project fails. It logs and sends the operator a post-office notification.
func (d *Daemon) notifyArchiveFailure(projectPath string, err error) {
	d.audit.Log("archive_failure_notify", "path", projectPath, "error", err.Error())
	d.notifyProblem(projectPath, "archive_failed",
		"Archive failed: "+workStreamName(projectPath),
		fmt.Sprintf("Cleanup finished but archiving %s failed: %v\nproject: %s\n\nThe project was left in place.", workStreamName(projectPath), err, projectPath))
}

// beginCleanup reserves the archive slot for projectPath, returning false if a
// cleanup run is already in flight (the caller should treat its launch as a
// duplicate). endCleanup releases it.
//
// The reservation spans from the launch until the request flag has been cleared
// — strictly wider than the session's lifetime, which is why it, and not
// hasSession(archiveSessionKey(...)), is the dedup check. The session entry is
// removed the moment the agent exits, leaving a window in which a project.yaml
// event still carrying `cleanup: true` (the agent's own write of `archive:
// true`, delivered late) would dispatch a second archive agent. Guarding the
// whole span is what makes one `:cleanup` produce exactly one archive session.
func (d *Daemon) beginCleanup(projectPath string) bool {
	d.cleanupMu.Lock()
	defer d.cleanupMu.Unlock()
	if d.cleanupInFlight[projectPath] {
		return false
	}
	d.cleanupInFlight[projectPath] = true
	return true
}

// cleanupReserved reports whether an archive agent is dispatched for the
// project (beginCleanup).
func (d *Daemon) cleanupReserved(projectPath string) bool {
	d.cleanupMu.Lock()
	defer d.cleanupMu.Unlock()
	return d.cleanupInFlight[projectPath]
}

func (d *Daemon) endCleanup(projectPath string) {
	d.cleanupMu.Lock()
	defer d.cleanupMu.Unlock()
	delete(d.cleanupInFlight, projectPath)
}

// archiveSessionKey is the session-map key for a project's archive (cleanup)
// agent — the same trick as wolfSessionKey, with an "#archive" marker. It keeps
// the archive agent out of the single slot the project's other agents share, so
// a cleanup requested mid-flight starts immediately instead of queueing behind
// them. As with the wolf marker it is appended to the final path element, not
// added as a path segment, so filepath.Dir(key) still yields the project dir
// ListSessions labels the sessions pane from.
func archiveSessionKey(projectPath string) string {
	return projectPath + archiveKeyMarker
}

// archiveKeyMarker is the suffix archiveSessionKey appends. Named so the
// reaper can strip it back off and recover the project path (see
// stageComplete).
const archiveKeyMarker = "#archive"

// wolfSessionKey is the session-map key for a project's wolf agent. It appends
// a "#wolf" marker to the project path so the wolf occupies a slot separate
// from the one every other agent (project/planning/task/commit) shares under
// the bare project path — that separation is what lets the wolf run alongside
// them. The marker is appended to the final path element rather than as a new
// path segment, so filepath.Dir(key) still yields the project directory that
// ListSessions relies on to label the sessions pane.
func wolfSessionKey(projectPath string) string {
	return projectPath + "#wolf"
}

// failedOrBlockedTaskPaths returns absolute paths to every task in tasksDir
// whose current status is failed or blocked. Returns nil if the dir is
// unreadable — the wolf agent can still operate from the project file and
// audit log alone.
func failedOrBlockedTaskPaths(tasksDir string) []string {
	g, err := taskgraph.Load(tasksDir)
	if err != nil || g.Empty() {
		return nil
	}
	var out []string
	for _, t := range g.Tasks() {
		if t.Status == task.StatusFailed || t.Status == task.StatusBlocked {
			out = append(out, filepath.Join(tasksDir, t.Name+".yaml"))
		}
	}
	return out
}

// gatedTasks lists, for the wolf's prompt, the gate results of the tasks a
// gate held up: every failed or blocked task with a gates: block, and any task
// a gate blocked (it stays at success; docs/proposals/agent-extensibility.md
// M.3).
func gatedTasks(tasksDir string) []prompts.GatedTask {
	g, err := taskgraph.Load(tasksDir)
	if err != nil || g.Empty() {
		return nil
	}
	var out []prompts.GatedTask
	for _, t := range g.Tasks() {
		if len(t.Gates) == 0 {
			continue
		}
		if t.Status != task.StatusFailed && t.Status != task.StatusBlocked && !slices.ContainsFunc(t.Gates, func(g task.Gate) bool {
			return g.Result == task.GateBlock
		}) {
			continue
		}
		out = append(out, prompts.GatedTask{
			Name:   t.Name,
			Path:   t.Path,
			Status: string(t.Status),
			Gates:  runner.PromptGates(t.Gates),
		})
	}
	return out
}

// failedGates returns t's gates: entries at fail or block: the findings the
// task gates sent its last attempt back with, which its next attempt's prompt
// renders (M.3). The entries stay on the task file until the retry reports
// success and the gates reset.
func failedGates(t *task.Task) []task.Gate {
	var out []task.Gate
	for _, g := range t.Gates {
		if g.Result == task.GateFail || g.Result == task.GateBlock {
			out = append(out, g)
		}
	}
	return out
}
