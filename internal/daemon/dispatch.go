package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/lifecycle"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/taskgraph"
	"github.com/slimslenderslacks/work/internal/workspace"
)

// handle is the single entry-point for fsnotify events. It routes by filename:
// new directories are added to the watch set, project.yaml events are sent to
// handleProject, and project.md events are sent to handleProjectSeed. Task
// files are deliberately *not* watched — task-lifecycle reactions are driven
// off session-end callbacks (see dispatch_lifecycle.go) to avoid the race
// where an agent writes status:success and exits before the daemon's session
// tracker sees the session end.
func (d *Daemon) handle(ev fsnotify.Event) {
	if ev.Op.Has(fsnotify.Create) && d.maybeWatchNewDir(ev.Name) {
		return
	}
	h := d.handlerFor(ev.Name)
	if h == nil {
		return
	}
	if !ev.Op.Has(fsnotify.Write) && !ev.Op.Has(fsnotify.Create) {
		return
	}
	h(ev.Name)
	// A project/task/intake file changed: refresh the state snapshot (a no-op
	// when publishing is off).
	d.markSnapshotDirty()
}

// handleProject reads the project.yaml file, drops the event if the daemon
// wrote it (to break the fsnotify-loop), and routes based on observed state.
//
// Wired:
//   - empty file       → project agent
//   - cleanup: true    → archive agent (checked ahead of the status routing)
//   - status: ready    → planning agent
//   - status: working  → a scheduling pass (schedule): integrate the commit
//     queue's head, fill the free task slots
//   - status: blocked  → wolf agent
//   - status: idle     → pending tasks if any, else (re-)arm the PR watch if
//     the project is still watching one (Project.WatchingPR)
func (d *Daemon) handleProject(path string) {
	p, err := d.loadProject(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		d.audit.Log("project_load_error", "path", path, "err", err.Error())
		return
	}
	if p.UpdatedBy == project.WriterDaemon {
		return
	}
	d.dispatchProject(path, p)
}

// revisitProject re-evaluates a project from disk, bypassing
// handleProject's daemon-write filter. Used by callers (session-end
// callbacks, cron firings, startup scan) that must re-dispatch even when
// the file's last writer was the daemon — typically the case right after
// our own created_at stamp save lands on disk.
func (d *Daemon) revisitProject(path string) {
	p, err := d.loadProject(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		d.audit.Log("project_load_error", "path", path, "err", err.Error())
		return
	}
	d.dispatchProject(path, p)
}

// handleProjectSeed is how a new work stream gets created: a human (or a
// script) drops `<root>/<project-name>/project.md` — a free-form description
// of the work — and this turns it into the seed `<root>/<project-name>/project.yaml`
// that drives the rest of the project's lifecycle (see dispatchProject's
// Unpopulated handling). The project's name is always the containing
// directory's name, never read from the file itself.
//
// This is a one-time bootstrap trigger, not a live sync: if project.yaml
// already exists next to project.md, the project has already been
// bootstrapped (or is mid-flight), so the file is left alone — including on a
// later edit of project.md, which fires its own fsnotify event but is a no-op
// here.
func (d *Daemon) handleProjectSeed(path string) {
	dir := filepath.Dir(path)
	yamlPath := filepath.Join(dir, project.FileName)
	if _, err := os.Stat(yamlPath); err == nil {
		return
	} else if !errors.Is(err, fs.ErrNotExist) {
		d.audit.Log("project_seed_stat_error", "path", yamlPath, "err", err.Error())
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		d.audit.Log("project_seed_read_error", "path", path, "err", err.Error())
		return
	}
	description := strings.TrimSpace(string(data))
	if description == "" {
		d.audit.Log("project_seed_empty", "path", path)
		return
	}
	seed := &project.Project{Description: description}
	if err := project.SaveAs(yamlPath, seed, project.WriterAgent); err != nil {
		d.audit.Log("project_save_error", "path", yamlPath, "err", err.Error())
		return
	}
	d.audit.Log("project_seed_created", "path", yamlPath, "name", filepath.Base(dir))
	// The daemon's own watch on dir already covers yamlPath (it was added
	// when this project's directory was first walked), so the write above
	// fires its own fsnotify Create event and dispatchProject's Unpopulated
	// routing picks it up from there — no need to dispatch it directly here.
}

// dispatchProject runs the empty-check, created_at stamp, and routing
// logic. Factored out of handleProject so the cron callback can invoke it
// directly: cron-driven re-evaluations must skip handleProject's
// daemon-write filter (otherwise our own created_at stamp save, also
// written as `daemon`, would silence every subsequent cron firing).
func (d *Daemon) dispatchProject(path string, p *project.Project) {
	d.ensureIntakeDir(path)
	// On battery nothing new starts; the project is re-dispatched on AC.
	if d.deferForPower(path) {
		d.audit.Log("power_deferred", "path", path)
		return
	}
	// `:stop` outranks everything else — cleanup, cron, the status switch. A
	// stopped project gets no further routing until `:start` restores its prior
	// status; this call is what actually kills whatever agents were running for
	// it and drops its schedules. It must be safe to call on every observation
	// (a second `:stop`-triggered event, a daemon restart onto an
	// already-stopped project) since there may be nothing left to stop.
	if p.Status == project.StatusStopped {
		d.enforceStopped(path)
		return
	}
	if p.Unpopulated() {
		// Covers both the legacy zero-byte file and the project.md-derived
		// seed handleProjectSeed writes (a file with only `description:`
		// set). Either way the project agent runs next to fill in the rest;
		// we return before the created_at stamp, which lands when the agent
		// later saves status:ready.
		d.audit.Log("project_unpopulated", "path", path)
		d.launchProjectRootAgent(path, agent.ProjectAgent, p)
		return
	}
	for _, w := range p.Warnings() {
		d.audit.Log("project_config_warning", "path", path, "warning", w)
	}
	// Stamp created_at the first time we see a populated project on disk.
	// The save uses `updated_by: daemon`, which prevents the resulting
	// fsnotify event from re-entering dispatch via handleProject — but
	// cron callbacks reach this function directly and re-read the file,
	// so they still re-evaluate as expected.
	// Who wrote the version being dispatched, for project_updated: the stamp
	// below is the daemon's own write on top of it.
	writer := p.UpdatedBy
	if p.CreatedAt == nil {
		now := time.Now()
		stamped, err := d.updateProject(path, p, func(cur *project.Project) bool {
			if cur.CreatedAt != nil {
				return false
			}
			cur.CreatedAt = &now
			return true
		})
		switch {
		case err != nil:
			d.audit.Log("project_save_error", "path", path, "err", err.Error())
		case stamped != nil:
			d.audit.Log("project_created_stamped", "path", path, "at", now.UTC().Format(time.RFC3339))
			p = stamped
		}
	}
	d.audit.Log("project_updated",
		"path", path,
		"status", string(p.Status),
		"writer", string(writer),
	)
	// A cron schedule with no stop condition blocks the project (and launches
	// the wolf) from in here; there is nothing left for the status routing below
	// to do in that case.
	if !d.registerCronIfAny(path, p) {
		return
	}
	// A `:merge` request is served whatever the status: the merge poll's own
	// guards decide, and record why a request they turn away did not run.
	if p.MergeNow {
		d.forceMergeNow(path, p)
	}
	// A cleanup request outranks status routing, so `:cleanup` works on a
	// project sitting in any status (see project.Project.Cleanup). We return
	// instead of also running the status's normal agent: that agent would be
	// working — and committing — in the very workspace the archive agent is
	// trying to leave clean and pushed. Normal routing resumes from
	// afterArchiveSession, which revisits the project once the request flag has
	// been cleared.
	if p.Cleanup {
		// Drain, then archive (docs/explanation/parallel-task-worktrees.md X6): the pass
		// admits no task while the flag is set but still starts the commit
		// queue's head, and the archive agent waits until nothing is in flight.
		// Task gates and project hooks are pre-empted rather than drained:
		// a gate holds its task at success, out of the commit queue (M.4
		// invariant 5), and a hook works in the control dir the archive
		// agent leaves clean.
		d.killGateSessions(path)
		d.killHookSessions(path)
		d.schedule(path, p)
		d.launchArchiveAgent(path, p)
		return
	}
	// A pending seed or intake file on a resting (idle) project is orphaned
	// work: handleIntakeFile (or, for a hand-written seed, a human editing
	// tasks/ directly) flips the project to `ready` so planning can pick it
	// up, but that flip can be clobbered (a review agent's own status write
	// landed after it, resetting back to idle), or a planning run may have
	// ended without processing a file it was handed.
	// Either way the request strands — unplanned work that never runs. Re-arm
	// the normal path by flipping back to `ready` here; the switch below then
	// routes to the planning agent, which carries its own crash-loop circuit
	// breaker. Guarded to idle so a seed/intake file observed mid-flight
	// (working/ready/blocked) is left to that status's own handling, and to no
	// planner in flight — its afterPlanningSession re-dispatches and re-arms
	// then, rather than this write racing the planner's own project.yaml write.
	if (p.Status == project.StatusIdle || p.Status == project.StatusMerged) && !d.planningInFlight(path) && (d.hasPendingSeed(path) || hasPendingIntake(path)) {
		d.audit.Log("seed_replan", "path", path, "from", string(p.Status))
		if updated, err := d.setStatus(path, p, project.StatusReady, nil); err != nil {
			// Couldn't persist the flip: leave the project as-is and fall through to
			// its normal routing. The seed remains on disk, so the next observation
			// (or a daemon restart) retries this re-arm rather than losing the work.
			d.audit.Log("project_save_error", "path", path, "err", err.Error())
		} else if updated != nil {
			p = updated
		}
	}
	// Arm (or disarm) the upstream-merge poll to match the project's status.
	d.syncMergePoll(path, p)
	// A task held at success with gates left to run and nothing running
	// them (a restart, `:start`, a finished cleanup) has its gates resumed.
	d.resumeHeldGates(path, p)
	// Likewise an integrated task still owed its after_integrate hooks.
	d.resumeIntegrateHooks(path)
	switch p.Status {
	case project.StatusReady:
		d.launchPlanningAgent(path, p)
	case project.StatusWorking:
		// Intake that landed while tasks are in flight is planned right away,
		// in tandem with them: the planner has a session slot of its own (see
		// planningSessionKey) and the status stays `working`, so task dispatch
		// below carries on undisturbed. This is also the recovery for intake
		// that strands on a working project (a daemon restart, or a request
		// that arrived while a planner was already running — afterPlanningSession
		// dispatches here, which is the follow-up run); the launch dedups
		// against a planner already in flight. Only intake no planning run has
		// been handed yet counts (see unofferedIntake): a file a run was given
		// and left unprocessed must not relaunch planning on every observation.
		// It is re-armed once the project comes to rest (seed_replan above).
		if files := d.unofferedIntake(path); len(files) > 0 {
			d.audit.Log("intake_plan_while_working", "path", path, "files", fmt.Sprintf("%d", len(files)))
			d.launchPlanningAgent(path, p)
		}
		// A plan still owed its after_plan hooks with nothing working on it
		// (a restart, `:start`, an unblock) gets them run, or the planner the
		// revision a hook asked for; the pass below admits no task until
		// they pass (planHooksHold).
		d.resumePlanHooks(path, p)
		d.dispatchNextTask(path, p)
	case project.StatusBlocked:
		// Could be set by the user, the project agent, or some other agent.
		// Daemon-driven blocks go through transitionProjectBlocked, which
		// launches wolf inline rather than relying on this fsnotify path.
		// Prefer the persisted reason — it covers daemon restarts when the
		// original transition's in-memory reason is gone.
		reason := p.BlockedReason
		if reason == "" {
			reason = "project marked blocked by " + string(p.UpdatedBy)
		}
		d.launchWolfAgent(path, p, reason)
	case project.StatusMerged:
		// Resting: nothing to launch and nothing to watch. New intake/seed
		// work was already re-armed to ready above; a human edit back to
		// ready/working routes through those cases on the next observation.
		if d.scheduler != nil {
			d.scheduler.Unregister(reviewPollKey(path))
		}
	case project.StatusIdle:
		// Idle is terminal for the automatic cycle, but a human can still
		// append manual tasks — those still need to run. Dispatch any that
		// are pending first; a fully-committed graph is a no-op and the
		// project stays idle (dispatchPendingTasks does not re-run the
		// completion transition, so an idle project is never spuriously
		// moved). If work is dispatched it takes the project's agent slot; on
		// commit it returns here and re-evaluates from scratch.
		if d.dispatchPendingTasks(path, p) {
			return
		}
		// p.WatchingPR() answers "is this idle project also watching a pull
		// request" — the same question status:reviewing used to answer by
		// itself. The PR-resolution loop is driven by the project's #review
		// poll, not by this fsnotify path; just (re)register it — idempotent,
		// so it is safe on every observation and is how a daemon restart or
		// an agent's own idle write re-arms polling. The poll dispatches the
		// review agent (see onReviewPoll).
		// Every PR landed (e.g. merged between polls, or a human stamped
		// them): settle into the explicit merged state instead of watching.
		if d.maybeTransitionMerged(path, p) {
			return
		}
		if p.WatchingPR() {
			d.ensureReviewPoll(path)
			// A `:review` kick on an already-watched project sets ReviewNow to
			// demand an immediate reconcile instead of waiting out the poll's
			// backoff.
			if p.ReviewNow {
				d.forceReviewNow(path, p)
			}
		}
	}
}

// launchProjectRootAgent starts the project agent in the project's control
// directory (i.e. the dir holding the project.yaml) — it does not need a wsp
// workspace. It occupies the project's main session slot (the bare project
// path). The planning agent also runs in the control dir but has a slot of its
// own — see launchPlanningAgent.
//
// After the agent's session ends the daemon re-runs dispatch on the same
// file. This is the *only* reliable trigger for the project→planning
// handoff: the agent's file write almost always arrives while its own
// session is still in the session map, so the dispatch call it would have
// caused gets dedup-skipped. Re-handling on session end re-reads whatever the
// agent left behind and advances state.
func (d *Daemon) launchProjectRootAgent(projectPath string, kind agent.Kind, p *project.Project) {
	if d.runner == nil {
		return
	}
	if d.projectBusy(projectPath) {
		d.audit.Log("session_skip_duplicate", "path", projectPath, "kind", kind.String())
		return
	}
	root := filepath.Dir(projectPath)
	plan := runner.Plan{
		Kind:        kind,
		WorkingDir:  root,
		ProjectPath: projectPath,
		TasksDir:    filepath.Join(root, "tasks"),
		Branch:      p.Branch,
		Repos:       workspaceReposFor(p),
	}
	err := d.startSession(projectPath, plan, func(waitErr error) {
		// The project agent gets a circuit breaker: it runs under
		// `claude --print` and exits every turn, so a session that ends with
		// the file still unpopulated would be relaunched unbounded — a crash
		// loop when the sandbox is broken. afterProjectSession bounds the
		// retries and blocks the project instead.
		if kind == agent.ProjectAgent {
			d.afterProjectSession(projectPath, waitErr)
			return
		}
		d.revisitProject(projectPath)
	})
	// A failure here should block so the project doesn't strand in an
	// unpopulated seed the daemon would otherwise keep relaunching.
	if err != nil && kind == agent.ProjectAgent {
		d.transitionProjectBlocked(projectPath, p,
			fmt.Sprintf("%s agent failed to start: %v", kind.String(), err))
	}
}

// launchPlanningAgent starts the planning agent in the project's control
// directory, under a session slot of its own (planningSessionKey) rather than
// the project's main slot.
//
// The separate slot is what lets an intake request be planned promptly while
// the project is `working`: the main slot is held by whichever task or commit
// agent is running, and sharing it used to dedup-skip the planning launch,
// stranding the request until the project went idle and something touched the
// file again. Task and commit agents run in the wsp workspace, not the control
// dir, and the planner only adds task files (it is told to preserve tasks in
// flight and write new ones atomically — see planning.tmpl), so the two can
// work side by side.
//
// What must never happen is two planners for one project: they would race on
// the same task files and project.yaml. beginPlanning reserves the planning
// slot before runner.Start (which can block for seconds provisioning the
// worktree) and the reservation is only released by afterPlanningSession, so a
// second dispatch — another intake file, the planner's own project.yaml write,
// a cron poke — is a dedup no-op while one is in flight. Intake that arrives in
// that window is not lost: afterPlanningSession re-checks intake/ and the
// follow-up run picks it up.
//
// Planning only shares the project with task and commit agents (their
// #task:* and #commit slots, runsAlongsidePlanning). It still waits for a
// project agent (still populating the file planning reads; its session end
// dispatches planning) or a review agent (it writes project.yaml status and
// task files in the same control dir; afterReviewSession re-dispatches if
// intake is pending), both in the bare slot. A cron re-plan waits for every
// task and commit slot and for an integration still holding the commit
// reservation (X2), since it may rewrite or delete existing tasks — which
// must not happen under a live task agent or an integration.
func (d *Daemon) launchPlanningAgent(projectPath string, p *project.Project) {
	if d.runner == nil {
		return
	}
	if holder, busy := d.planningBlocker(projectPath, p.Replan); busy {
		d.audit.Log("planning_wait_main_slot", "path", projectPath, "holder", holder, "replan", fmt.Sprintf("%t", p.Replan))
		return
	}
	if d.planHooksInFlight(projectPath) {
		// An after_plan hook is judging the plan; the run's end dispatches
		// the project, which brings the planner back for what is pending.
		d.audit.Log("planning_wait_plan_hooks", "path", projectPath)
		return
	}
	if why := d.projectHarnessProblem(p); why != "" {
		d.audit.Log("planning_harness_error", "path", projectPath, "err", why)
		d.transitionProjectBlocked(projectPath, p, why)
		return
	}
	root := filepath.Dir(projectPath)
	// A fresh scan at launch time rather than anything tracked in memory, so it
	// survives a daemon restart between an intake file landing and the launch —
	// the file itself, not yet renamed to *.processed, is the record.
	intake := pendingIntakeFiles(root)
	if !d.beginPlanning(projectPath, intake) {
		d.audit.Log("session_skip_duplicate", "path", projectPath, "kind", agent.PlanningAgent.String())
		return
	}
	// The planning agent's workspace is the one whose repo set could have
	// drifted from what it was last provisioned with — sync it (cloning any
	// newly-added repo into the existing wsp workspace) and collect the
	// human-readable diff before building its prompt.
	projectChanges := d.syncPlannedRepos(projectPath, p)
	plan := runner.Plan{
		Kind:        agent.PlanningAgent,
		WorkingDir:  root,
		ProjectPath: projectPath,
		TasksDir:    filepath.Join(root, "tasks"),
		Branch:      p.Branch,
		Repos:       workspaceReposFor(p),
		// Forwarded from disk so a re-plan survives a daemon restart between
		// the cron firing that requested it and the launch.
		Replan:           p.Replan,
		IntakeFiles:      intake,
		ProjectChanges:   projectChanges,
		MaxParallelTasks: d.plannerParallelism(p),
		Harness:          planningHarness(p),
		TaskGates:        p.TaskGates(),
		// A revision an after_plan hook asked for (M.2), read from the hook
		// state so it survives a restart before this launch.
		Critique: d.planCritique(projectPath, p),
	}
	if len(intake) > 0 {
		d.audit.Log("planning_intake", "path", projectPath, "status", string(p.Status), "files", fmt.Sprintf("%d", len(intake)))
	}
	// Planning gets a circuit breaker: it runs under `claude --print` and exits
	// every turn, so a session that ends without advancing the project would be
	// relaunched unbounded — a crash loop when the sandbox is broken.
	// afterPlanningSession bounds the retries and blocks the project instead;
	// it is also what releases the reservation taken above.
	started, err := d.startSessionTracked(planningSessionKey(projectPath), plan, func(waitErr error) {
		d.afterPlanningSession(projectPath, waitErr)
	})
	if !started {
		// No session, so no session-end callback to release the slot.
		d.endPlanning(projectPath)
	}
	// A planning failure should block so the project doesn't strand in
	// status:ready (or with its intake never planned).
	if err != nil {
		d.transitionProjectBlocked(projectPath, p,
			fmt.Sprintf("%s agent failed to start: %v", agent.PlanningAgent.String(), err))
	}
}

// afterPlanningSession is the planning agent's session-end callback and its
// crash-loop circuit breaker.
//
// A planning agent's job is to move the project off status:ready — by writing
// tasks and flipping it to working. The daemon relaunches planning whenever it
// observes status:ready, so a planning session that ends with the project
// still in status:ready is a non-productive cycle. Relaunching it unbounded is
// exactly what lets a broken environment (e.g. an acp-kit path that doesn't
// exist, so the sandbox can't be created) spin the daemon many times a second.
//
// It also releases the planning slot (endPlanning) taken by
// launchPlanningAgent, so at most one planner runs per project.
//
// Decision table for a finished planning session:
//   - project advanced off status:ready (or was never on it — a planner run
//     alongside tasks on a working project) → productive; reset the counter and
//     dispatch whatever the agent left behind. That dispatch is also the
//     follow-up: intake that landed while this run was in flight was not in its
//     prompt, so a working project with such intake relaunches planning. A
//     project left at working with pipeline.after_plan hooks has them run
//     first (startPlanHooks); they dispatch it once they pass.
//   - still status:ready, non-nil waitErr → the agent process itself failed to
//     run (the acp-wrapper exited non-zero, e.g. `sbx create` failed). That is
//     an environment/config error that relaunching cannot fix, so block
//     immediately without consuming the retry budget.
//   - still status:ready, clean exit → the agent ran but produced nothing.
//     Could be transient, so retry up to maxPlanningRetries with backoff, then
//     block.
func (d *Daemon) afterPlanningSession(projectPath string, waitErr error) {
	// Release the planning slot first: everything below may dispatch, and both
	// a follow-up planning run and the deferred completion/taskgraph checks
	// (see planningInFlight) need to see the slot free. The after_plan
	// hooks' reservation is taken before it is released, so no scheduling
	// pass admits the plan's tasks in between (planHooksHold).
	hooksHeld := d.holdPlanHooks(projectPath)
	leftover := d.endPlanning(projectPath)
	p, err := d.loadProject(projectPath)
	if hooksHeld && (err != nil || p.Status == project.StatusReady) {
		d.endPlanHooks(projectPath)
	}
	if err != nil {
		// File gone or unreadable: nothing to relaunch or block. Clear any
		// failure record so a future recreation starts fresh.
		d.resetPlanningFailures(projectPath)
		if !errors.Is(err, fs.ErrNotExist) {
			d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
		}
		return
	}
	if p.Status != project.StatusReady {
		// Planning advanced the project. Clear the counter and dispatch the
		// new state (revisitProject would just reload what we already have).
		// Any re-plan request is satisfied at this point: the run that consumed
		// it produced the new task graph we're about to dispatch. Leaving it set
		// would make the *next* planning run — an incremental one, triggered by a
		// human adding a task — re-plan the whole project instead.
		d.resetPlanningFailures(projectPath)
		if len(leftover) > 0 {
			// The run was handed these and neither planned nor renamed them.
			// Not relaunched from here (that is the loop the circuit breaker
			// exists to prevent, and on a working project there is no
			// status:ready to count it against); the files stay on disk and are
			// re-armed when the project comes to rest (seed_replan).
			fields := []string{"path", projectPath, "files", strings.Join(leftover, ",")}
			if waitErr != nil {
				fields = append(fields, "err", waitErr.Error())
			}
			d.audit.Log("planning_intake_unprocessed", fields...)
		}
		p = d.clearReplan(projectPath, p)
		// A plan left at working in a project with after_plan hooks is
		// judged by them before any of its tasks is dispatched (M.2); their
		// run dispatches the project when they pass.
		if d.startPlanHooks(projectPath, p, hooksHeld) {
			return
		}
		// Dispatching the new state is also what gives intake that arrived
		// mid-run its follow-up planning run: a working project with unoffered
		// intake routes straight back to launchPlanningAgent.
		d.dispatchProject(projectPath, p)
		return
	}
	if waitErr != nil {
		// Hard launch failure — relaunching won't help. Block now.
		d.resetPlanningFailures(projectPath)
		d.transitionProjectBlocked(projectPath, p,
			fmt.Sprintf("planning agent could not run (session exited with error: %v); not retrying", waitErr))
		return
	}
	n := d.bumpPlanningFailures(projectPath)
	if n >= maxPlanningRetries {
		d.resetPlanningFailures(projectPath)
		d.transitionProjectBlocked(projectPath, p,
			fmt.Sprintf("planning agent made no progress after %d attempts; project still in status:ready", n))
		return
	}
	d.audit.Log("planning_retry", "path", projectPath, "attempt", fmt.Sprintf("%d", n))
	if !d.backoffPlanning(n) {
		// ctx cancelled during backoff (daemon shutting down).
		return
	}
	d.revisitProject(projectPath)
}

// afterProjectSession is the project agent's session-end callback and its
// crash-loop circuit breaker — the project-bootstrap analogue of
// afterPlanningSession.
//
// The project agent's job is to turn the project.md-derived description seed
// into a populated `project.yaml` (status:ready), or, when the description isn't
// enough, to escalate by setting status:blocked with a specific question.
// Either outcome moves the project off the unpopulated (status:"") state the
// daemon routes to the project agent. A session that ends with the file still
// unpopulated made no progress, and relaunching it unbounded is what would let
// a broken environment spin the daemon.
//
// Decision table mirrors afterPlanningSession:
//   - populated (status set) → productive; reset the counter and dispatch
//     whatever the agent left behind (ready→planning, blocked→wolf).
//   - still unpopulated, non-nil waitErr → the agent process failed to run;
//     an environment error a relaunch can't fix, so block (→wolf) immediately.
//   - still unpopulated, clean exit → ran but produced nothing; retry up to
//     maxProjectRetries with backoff, then block (→wolf).
func (d *Daemon) afterProjectSession(projectPath string, waitErr error) {
	p, err := d.loadProject(projectPath)
	if err != nil {
		d.resetProjectFailures(projectPath)
		if !errors.Is(err, fs.ErrNotExist) {
			d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
		}
		return
	}
	if !p.Unpopulated() {
		// The project agent populated the file (status:ready) or escalated
		// (status:blocked). Clear the counter and dispatch the new state.
		d.resetProjectFailures(projectPath)
		d.dispatchProject(projectPath, p)
		return
	}
	if waitErr != nil {
		d.resetProjectFailures(projectPath)
		d.transitionProjectBlocked(projectPath, p,
			fmt.Sprintf("project agent could not run (session exited with error: %v); not retrying", waitErr))
		return
	}
	n := d.bumpProjectFailures(projectPath)
	if n >= maxProjectRetries {
		d.resetProjectFailures(projectPath)
		d.transitionProjectBlocked(projectPath, p,
			fmt.Sprintf("project agent made no progress after %d attempts; project.yaml still unpopulated", n))
		return
	}
	d.audit.Log("project_retry", "path", projectPath, "attempt", fmt.Sprintf("%d", n))
	if !d.backoffPlanning(n) {
		// ctx cancelled during backoff (daemon shutting down).
		return
	}
	d.revisitProject(projectPath)
}

// bumpProjectFailures / resetProjectFailures track the project agent's
// consecutive non-productive cycles, mirroring the planning counters. They key
// on the same project file path but a separate map so a project-bootstrap loop
// and a later planning loop don't share a budget.
func (d *Daemon) bumpProjectFailures(projectPath string) int {
	d.planningMu.Lock()
	defer d.planningMu.Unlock()
	d.projectFailures[projectPath]++
	return d.projectFailures[projectPath]
}

func (d *Daemon) resetProjectFailures(projectPath string) {
	d.planningMu.Lock()
	defer d.planningMu.Unlock()
	delete(d.projectFailures, projectPath)
}

// bumpPlanningFailures increments and returns the consecutive non-productive
// planning-cycle count for projectPath.
func (d *Daemon) bumpPlanningFailures(projectPath string) int {
	d.planningMu.Lock()
	defer d.planningMu.Unlock()
	d.planningFailures[projectPath]++
	return d.planningFailures[projectPath]
}

// resetPlanningFailures clears the planning-cycle failure count for
// projectPath, called whenever planning makes progress or the project goes
// away.
func (d *Daemon) resetPlanningFailures(projectPath string) {
	d.planningMu.Lock()
	defer d.planningMu.Unlock()
	delete(d.planningFailures, projectPath)
}

// planningKeyMarker is the suffix planningSessionKey appends — the same trick as
// wolfSessionKey/archiveSessionKey, appended to the final path element so
// filepath.Dir(key) still yields the project directory.
const planningKeyMarker = "#planning"

// planningSessionKey is the session-map key for a project's planning agent. It
// keeps the planner out of the main slot task and commit agents hold, so an
// intake request can be planned while they run (see launchPlanningAgent).
func planningSessionKey(projectPath string) string {
	return projectPath + planningKeyMarker
}

// planningBlocker reports what keeps a planner from starting beside the
// project's other agents, if anything: the agent kind in the bare slot (a
// project or review agent), or, for a re-plan, any task or commit session or
// an integration still reserved.
func (d *Daemon) planningBlocker(projectPath string, replan bool) (string, bool) {
	d.sessionsMu.Lock()
	for key, e := range d.sessions {
		path, marker := splitSessionKey(key)
		if path != projectPath {
			continue
		}
		if marker == "" || (replan && runsAlongsidePlanning(marker)) {
			d.sessionsMu.Unlock()
			return e.kind.String(), true
		}
	}
	d.sessionsMu.Unlock()
	if replan && d.projectBusy(projectPath) {
		return agent.CommitAgent.String(), true
	}
	return "", false
}

// beginPlanning reserves projectPath's planning slot, recording offered as the
// intake files the run will be handed. It returns false — reserve nothing — if a
// planner is already dispatched for the project. The reservation spans from
// before runner.Start to afterPlanningSession, wider than the session's tracked
// lifetime, so a dispatch landing while the worktree is still being provisioned
// is deduped too.
func (d *Daemon) beginPlanning(projectPath string, offered []string) bool {
	before := planningTaskNames(projectPath)
	d.planningMu.Lock()
	defer d.planningMu.Unlock()
	if d.planningBusy[projectPath] {
		return false
	}
	d.planningBusy[projectPath] = true
	d.planningOffered[projectPath] = offered
	d.planningBefore[projectPath] = before
	return true
}

// planningTaskNames is the names of the tasks in projectPath's tasks/ dir, for
// the intake inference (planningBefore).
func planningTaskNames(projectPath string) []string {
	var names []string
	for _, t := range loadTasksLenient(filepath.Join(filepath.Dir(projectPath), "tasks")) {
		names = append(names, t.Name)
	}
	return names
}

// endPlanning releases projectPath's planning slot and returns the intake files
// the run was handed that are still pending (not renamed to *.processed). Those
// stay recorded as offered so unofferedIntake keeps ignoring them; everything
// the run did process is dropped, so a later file reusing the name counts as
// new.
//
// It also records, for the API, which tasks the run left behind for each
// request it processed (planningPlanned): the fallback intake -> tasks mapping
// for tasks the planner did not tag (see inferredIntake).
func (d *Daemon) endPlanning(projectPath string) []string {
	pending := pendingIntakeFiles(filepath.Dir(projectPath))
	after := planningTaskNames(projectPath)
	d.planningMu.Lock()
	defer d.planningMu.Unlock()
	delete(d.planningBusy, projectPath)
	before := d.planningBefore[projectPath]
	delete(d.planningBefore, projectPath)
	var leftover []string
	for _, f := range d.planningOffered[projectPath] {
		if slices.Contains(pending, f) {
			leftover = append(leftover, f)
			continue
		}
		// Processed means renamed to .processed: a withdrawn request (or
		// one a human deleted) produced nothing.
		if _, err := os.Stat(strings.TrimSuffix(f, filepath.Ext(f)) + ".processed"); err != nil {
			continue
		}
		var added []string
		for _, n := range after {
			if !slices.Contains(before, n) {
				added = append(added, n)
			}
		}
		if d.planningPlanned[projectPath] == nil {
			d.planningPlanned[projectPath] = map[string][]string{}
		}
		d.planningPlanned[projectPath][task.IntakeRefFor(f)] = added
	}
	if len(leftover) == 0 {
		delete(d.planningOffered, projectPath)
	} else {
		d.planningOffered[projectPath] = leftover
	}
	return leftover
}

// inferredIntake is the intake -> tasks mapping the planning runs that
// processed projectPath's requests left behind (planningPlanned): request
// name -> the tasks that appeared during that run. A run that processed
// several requests gives each of them all its new tasks. It is a copy.
func (d *Daemon) inferredIntake(projectPath string) map[string][]string {
	d.planningMu.Lock()
	defer d.planningMu.Unlock()
	out := map[string][]string{}
	for ref, names := range d.planningPlanned[projectPath] {
		out[ref] = slices.Clone(names)
	}
	return out
}

// planningInFlight reports whether a planner is dispatched for projectPath.
// Task dispatch consults it to defer the decisions a half-written plan could
// get wrong — completing the project, or blocking it on a task graph that
// doesn't load yet — to afterPlanningSession, which re-dispatches.
func (d *Daemon) planningInFlight(projectPath string) bool {
	d.planningMu.Lock()
	defer d.planningMu.Unlock()
	return d.planningBusy[projectPath]
}

// unofferedIntake returns projectPath's pending intake files that no planning
// run has been handed yet (or whose run is still in flight without them). On a
// working project these are what start a planning run.
func (d *Daemon) unofferedIntake(projectPath string) []string {
	pending := pendingIntakeFiles(filepath.Dir(projectPath))
	if len(pending) == 0 {
		return nil
	}
	d.planningMu.Lock()
	defer d.planningMu.Unlock()
	offered := d.planningOffered[projectPath]
	var out []string
	for _, f := range pending {
		if !slices.Contains(offered, f) {
			out = append(out, f)
		}
	}
	return out
}

// plannerOwesIntake reports whether the planning run in flight for projectPath
// still has intake files it was handed and hasn't processed. The reaper uses it
// so a planner working alongside tasks — on a project already `working`, which
// is otherwise its "done" signal — isn't mistaken for a finished one.
func (d *Daemon) plannerOwesIntake(projectPath string) bool {
	pending := pendingIntakeFiles(filepath.Dir(projectPath))
	d.planningMu.Lock()
	defer d.planningMu.Unlock()
	for _, f := range d.planningOffered[projectPath] {
		if slices.Contains(pending, f) {
			return true
		}
	}
	return false
}

// backoffPlanning sleeps for a bounded, attempt-scaled delay before the next
// planning relaunch. Returns false if the daemon's context was cancelled
// during the wait (caller should abandon the relaunch).
func (d *Daemon) backoffPlanning(attempt int) bool {
	delay := time.Duration(attempt) * planningBackoffStep
	if delay > planningBackoffMax {
		delay = planningBackoffMax
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-d.ctx.Done():
		return false
	}
}

// startSession is the single launching point: build a Spec via Runner, track
// it, and arrange for onEnd to fire after it exits.
//
// Returns the Runner error (and logs session_start_error) when the launch
// itself fails. Callers decide how to recover: task and commit launches
// transition the project to blocked so it doesn't strand; the wolf launch
// only logs (we are already blocked, recursing won't help); the project
// agent launch only logs (the file is empty, there is no project state to
// block).
func (d *Daemon) startSession(key string, plan runner.Plan, onEnd func(error)) error {
	_, err := d.startSessionTracked(key, plan, onEnd)
	return err
}

// startSessionTracked is startSession that also reports whether the new
// session was actually tracked. It is false (with a nil error) when another
// session claimed key first and the freshly started one was closed again.
func (d *Daemon) startSessionTracked(key string, plan runner.Plan, onEnd func(error)) (bool, error) {
	return d.startSessionTrace(nil, key, plan, onEnd)
}

// startSessionTrace is startSessionTracked timed on tr, the launch's
// lifecycle trace (internal/lifecycle); nil begins one now, at dispatch. The
// runner and the acp-wrapper add their phases to it; session_tracked marks
// the daemon registering the session.
func (d *Daemon) startSessionTrace(tr *lifecycle.Trace, key string, plan runner.Plan, onEnd func(error)) (bool, error) {
	if tr == nil {
		tr = d.newLifecycleTrace(plan.Kind.String(), "", nil)
	}
	sess, cfg, err := d.runner.StartConfigured(lifecycle.With(d.ctx, tr), plan)
	if err != nil {
		d.audit.Log("session_start_error",
			"kind", plan.Kind.String(),
			"key", key,
			"err", err.Error(),
		)
		return false, err
	}
	d.logPromptRendered(sess.Name(), plan, cfg.Prompt)
	if !d.trackConfiguredSession(key, sess, plan.Kind, plan.TaskName, cfg, onEnd) {
		_ = sess.Close()
		return false, nil
	}
	tr.Mark("session_tracked")
	return true, nil
}

// logPromptRendered logs the prompt_rendered audit event of one launch: the
// versions and sources of the instructions.md the runner rendered for it
// (docs/proposals/agent-extensibility.md X.4).
func (d *Daemon) logPromptRendered(sessionID string, plan runner.Plan, p runner.SessionPrompt) {
	if p.TemplateVersion == "" {
		return
	}
	d.audit.Log("prompt_rendered",
		"kind", plan.Kind.String(),
		"session", sessionID,
		"project", plan.ProjectPath,
		"task", plan.TaskName,
		"template_version", p.TemplateVersion,
		"rendered_sha", p.RenderedSHA,
		"sources", strings.Join(p.Sources, ","),
	)
}

// handleTask logs every task-file change as a `task_file_updated` audit
// entry. It is observation-only: dispatch decisions are driven off
// session-end callbacks (see dispatch_lifecycle.go), not file events,
// because the daemon's per-project session lock would otherwise race
// against an agent writing status:success immediately before exiting.
//
// Logging captures both agent-driven writes (an agent updating its task
// mid-flight or at completion) and daemon-driven writes (the running mark at
// dispatch, retry resets in handleTaskFailure). Both are useful audit trail.
func (d *Daemon) handleTask(path string) {
	t, err := task.Load(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		d.audit.Log("task_load_error", "path", path, "err", err.Error())
		return
	}
	d.audit.Log("task_file_updated",
		"path", path,
		"name", t.Name,
		"status", string(t.Status),
		"attempts", fmt.Sprintf("%d", t.Attempts),
	)
}

// registerCronIfAny registers the project's cron schedule with the
// scheduler. On each firing onCronFired re-evaluates the project as if a
// fresh fsnotify event had arrived — that path already encodes every
// dispatch decision the daemon makes, so cron firings get correct behaviour
// for free (planning relaunch if status=ready, next-task dispatch if
// status=working, wolf if blocked, no-op if done).
//
// Every schedule must carry a stop condition (`cron_until` or
// `cron_max_runs`), and this is where both halves of that rule are enforced:
//
//   - Stop condition already met → do not register, and Unregister anything
//     left over, so a daemon restart cannot revive an expired schedule.
//   - No stop condition at all → refuse to register and block the project so
//     the wolf agent can get a human to fix the file. We deliberately do not
//     invent a default deadline.
//
// Returns false when the caller must abandon the rest of dispatch: the block
// above already wrote status:blocked and launched the wolf, so running the
// project's normal status routing on top of it would dispatch work the file no
// longer asks for.
func (d *Daemon) registerCronIfAny(projectPath string, p *project.Project) bool {
	if d.scheduler == nil || p.Cron == "" {
		return true
	}
	if p.CronUnbounded() {
		// Nothing should be registered, but a schedule may predate the
		// requirement — clear it before blocking.
		d.scheduler.Unregister(projectPath)
		d.audit.Log("cron_missing_stop_condition",
			"path", projectPath,
			"spec", p.Cron,
			"missing", "cron_until|cron_max_runs",
		)
		if p.Status == project.StatusBlocked {
			// Already blocked (typically by this very check on an earlier
			// observation). Re-blocking would rewrite the file and re-launch
			// the wolf on every event; the status routing below sends it to the
			// wolf anyway.
			return true
		}
		d.transitionProjectBlocked(projectPath, p, fmt.Sprintf(
			"cron %q has no stop condition: add `cron_until: <RFC3339 timestamp>` "+
				"or `cron_max_runs: <int>` to project.yaml so the schedule can "+
				"unschedule itself", p.Cron))
		return false
	}
	if reason := p.CronStopReason(); reason != "" {
		d.scheduler.Unregister(projectPath)
		d.untrackCron(projectPath)
		d.audit.Log("cron_unscheduled", "path", projectPath, "spec", p.Cron, "reason", reason)
		return true
	}
	d.trackCron(projectPath)
	err := d.scheduler.Register(projectPath, p.Cron, func() { d.onCronFired(projectPath) })
	if err != nil {
		d.audit.Log("cron_register_error", "path", projectPath, "spec", p.Cron, "err", err.Error())
	}
	return true
}

// onCronFired is the scheduler callback for a project's cron schedule. It
// re-reads the project file rather than closing over the *project.Project the
// registration was made from: the file changes under a long-lived schedule
// (agents write it, the daemon stamps it), and the run counter below is a
// read-modify-write that must not be based on stale fields.
//
// `cron_max_runs: N` means N cycles that actually started, not N wake-ups, so
// the order here is entry-check → work → count → exit-check:
//
//  1. The stop condition is checked on ENTRY, against the count already on
//     disk. Already met → unregister and return without doing work, which is
//     what keeps a daemon restart from reviving an expired schedule.
//  2. requestCronReplan gets its chance to start a cycle and reports back
//     whether it did.
//  3. Only a firing that started a cycle is charged: countCronRun increments
//     and persists cron_runs (as the daemon, which self-filters in
//     handleProject so this bookkeeping write cannot itself retrigger
//     dispatch), and the stop condition is re-evaluated against the new count.
//     Unscheduling happens *after* the Nth working run, not instead of it.
//  4. A skipped firing is not counted; it logs cron_run_not_counted so a
//     schedule that is burning wake-ups without doing work is visible in the
//     audit log rather than showing up later as a mysterious shortfall.
//
// The deliberate tradeoff: because skipped firings no longer decrement the
// budget, a project wedged in a non-idle status (`working` that never
// finishes, `blocked` awaiting a human) can keep waking up past N. That is the
// intended reading — `cron_max_runs` counts work — and `cron_until` remains the
// absolute wall-clock bound for a project that never goes idle. There is
// deliberately no second, hidden cap on firings.
func (d *Daemon) onCronFired(projectPath string) {
	p, err := project.Load(projectPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
		}
		return
	}
	if d.PowerPaused() {
		// Not fired: counted as missed so sleepy-head reports it.
		d.recordMissedTick(projectPath, d.clock())
		d.audit.Log("cron_skipped_battery", "path", projectPath, "spec", p.Cron)
		return
	}
	// Check-and-stamp is atomic under catchupMu so a timer fire racing a
	// catch-up (which stamps under the same lock) cannot run the slot twice.
	catchupMu.Lock()
	// An exhausted schedule skips the dedupe so runCron's entry check can
	// unschedule it.
	if p.CronStopReason() == "" && d.cronSlotHandled(projectPath, p, d.clock()) {
		catchupMu.Unlock()
		d.audit.Log("cron_fire_deduped", "path", projectPath, "spec", p.Cron)
		return
	}
	d.recordCronFire(projectPath, d.clock())
	catchupMu.Unlock()
	d.runCron(projectPath, p)
}

// runCron is the body of a cron firing, after the firing has been stamped (by
// onCronFired, or by catchUpProject's claim).
func (d *Daemon) runCron(projectPath string, p *project.Project) {
	d.audit.Log("cron_fired", "path", projectPath, "spec", p.Cron)

	// Entry check: the budget on disk may already be spent (a restart that
	// re-registered from a stale read, or a schedule left over from before the
	// counter reached the limit). Nothing left to do for this project.
	if reason := p.CronStopReason(); reason != "" {
		d.scheduler.Unregister(projectPath)
		d.audit.Log("cron_unscheduled", "path", projectPath, "spec", p.Cron, "reason", reason)
		return
	}
	// A firing on an idle project starts a fresh cycle: back to ready with a
	// re-plan requested. This is what makes a cron project recurring rather than
	// a one-shot that merely gets poked. The write lands before revisitProject so
	// the re-read below picks it up and routes to the planning agent.
	if skip := d.requestCronReplan(projectPath, p); skip != "" {
		// No cycle started, so no run is spent. The wake-up still pokes the
		// project — that recovery poll is the whole point of a firing landing on
		// a project with work in flight.
		d.audit.Log("cron_run_not_counted", "path", projectPath, "reason", skip)
		d.revisitProject(projectPath)
		return
	}
	if reason := d.countCronRun(projectPath).CronStopReason(); reason != "" {
		d.scheduler.Unregister(projectPath)
		d.audit.Log("cron_unscheduled", "path", projectPath, "spec", p.Cron, "reason", reason)
	}
	d.revisitProject(projectPath)
}

// countCronRun charges one run against the schedule's budget and returns the
// project the caller should evaluate the stop condition against.
//
// It re-reads the file immediately before the write rather than reusing the
// copy onCronFired loaded: requestCronReplan has just saved status+replan, and
// writing a pre-replan copy back would undo it. That re-read also narrows —
// but does not close — the read-modify-write race described on
// project.Project.CronRuns; an agent write landing between this Load and the
// Save is still lost, and an agent's own whole-file write can still roll the
// counter backwards.
//
// A failed save (or a file that vanished mid-firing) leaves the count where it
// was: the run isn't charged, the schedule stays registered, and the deadline
// or the next successful save stops it. Dropping the wake-up entirely would be
// the worse failure.
func (d *Daemon) countCronRun(projectPath string) *project.Project {
	p, err := project.Load(projectPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
		}
		return &project.Project{}
	}
	counted, err := d.updateProject(projectPath, nil, func(cur *project.Project) bool {
		cur.CronRuns++
		return true
	})
	if err != nil {
		d.audit.Log("project_save_error", "path", projectPath, "err", err.Error())
		return p
	}
	d.audit.Log("cron_run_counted", "path", projectPath, "runs", fmt.Sprintf("%d", counted.CronRuns))
	return counted
}

// requestCronReplan flips an idle cron project back to `status: ready` with
// Replan set, so the firing produces a new planning cycle instead of a poke
// that a finished project has nothing to do with.
//
// "Idle" is the whole subtlety. A firing must not disturb a project that is
// mid-flight, so only a genuinely resting `idle` project (the recurring case:
// last cycle finished, this one begins) and `ready` (planning hasn't run or
// is being retried — mark it as a re-plan and let it run) are rewritten. The
// others are deliberately left to their existing routing:
//
//   - working — tasks are running or waiting to run. Rewriting the status would
//     re-plan the graph out from under live task agents, and the tasks the
//     planner deleted would still be mid-commit. The firing falls through to
//     dispatchNextTask's recovery poll, which is the pre-existing behaviour, and
//     the cycle re-plans on the firing after the project reaches idle.
//   - blocked — something needs a human or the wolf. Re-planning would paper
//     over the failure and lose the blocked_reason that explains it.
//   - idle-but-watching (p.WatchingPR()) — a PR is still open, or one is
//     expected. Re-planning out from under an active review loop would strand
//     it, so this is treated the same as "not idle" here even though the
//     status value is the same as the truly-resting case.
//
// A project being wound down is skipped for the same reason `:cleanup` outranks
// status routing in dispatchProject: the archive agent is trying to leave the
// workspace clean and pushed, and a planning run mid-cleanup would dirty it
// again. Archive means that already happened, so there is nothing to re-plan.
//
// Returns "" when a cycle actually started, and otherwise the reason it did
// not. onCronFired charges a run against `cron_max_runs` only on the "" case,
// so this outcome cannot be swallowed here: a firing that produced no cycle
// must not spend part of the budget the user asked for in cycles.
func (d *Daemon) requestCronReplan(projectPath string, p *project.Project) string {
	skip := ""
	switch {
	case p.Cleanup:
		skip = "cleanup requested"
	case p.Archive:
		skip = "project is archived"
	case p.Status == project.StatusIdle && p.WatchingPR():
		skip = "watching a pull request"
	case p.Status != project.StatusIdle && p.Status != project.StatusReady:
		skip = "status " + string(p.Status) + " is not idle"
	}
	if skip != "" {
		d.audit.Log("cron_replan_skipped", "path", projectPath, "reason", skip)
		return skip
	}
	updated, err := d.setStatus(projectPath, p, project.StatusReady, func(cur *project.Project) {
		cur.Replan = true
	})
	if err != nil {
		// The request didn't persist, so this firing degrades to the plain
		// re-evaluation it used to be rather than being lost outright — and,
		// having started no cycle, it isn't charged either.
		d.audit.Log("project_save_error", "path", projectPath, "err", err.Error())
		return "re-plan request could not be saved"
	}
	if updated == nil {
		return "status changed under the firing"
	}
	d.audit.Log("cron_replan_requested", "path", projectPath, "from", string(p.Status))
	return ""
}

// clearReplan drops a satisfied re-plan request. Written as the daemon so the
// clear cannot retrigger dispatch, and returns the project the caller should go
// on to use — the updated copy on success, the original if the write failed (the
// flag stays set on disk, so the next planning run re-plans again; a duplicate
// re-plan is a far cheaper failure than a lost project state).
func (d *Daemon) clearReplan(projectPath string, p *project.Project) *project.Project {
	if !p.Replan {
		return p
	}
	updated, err := d.updateProject(projectPath, p, func(cur *project.Project) bool {
		if !cur.Replan {
			return false
		}
		cur.Replan = false
		return true
	})
	if err != nil {
		d.audit.Log("project_save_error", "path", projectPath, "err", err.Error())
		return p
	}
	if updated == nil {
		// Already cleared on disk.
		cleared := *p
		cleared.Replan = false
		return &cleared
	}
	d.audit.Log("replan_cleared", "path", projectPath)
	return updated
}

// toWorkspaceRepos converts the project's repo schema into workspace.Repo
// values for downstream wsp use. We map {Org,Name} → identity
// "github.com/<org>/<name>" since wsp's registry is GitHub-keyed.
// BaseBranch is forwarded as-is so WspManager.Create can reset the feature
// branch's HEAD on first creation.
func toWorkspaceRepos(in []project.Repo) []workspace.Repo {
	out := make([]workspace.Repo, len(in))
	for i, r := range in {
		out[i] = workspace.Repo{
			Identity:   "github.com/" + r.Org + "/" + r.Name,
			BaseBranch: r.BaseBranch,
		}
	}
	return out
}

// workspaceReposFor is the full repo set for a project's workspace: its
// existing repos (cloned as-is) followed by its new_repos, flagged Create so
// the workspace manager creates them empty on the remote before cloning. Both
// land in the same wsp workspace, so agents can work in either. Every launch
// that provisions or references the branch workspace uses this so the new
// repos are present from the first provision (the planning dispatch) onward.
func workspaceReposFor(p *project.Project) []workspace.Repo {
	out := toWorkspaceRepos(p.Repos)
	for _, r := range p.NewRepos {
		out = append(out, workspace.Repo{
			Identity:   "github.com/" + r.Org + "/" + r.Name,
			BaseBranch: r.BaseBranch,
			Create:     true,
			Visibility: r.Visibility,
		})
	}
	return out
}

// dispatchNextTask is the status:working routing's scheduling pass. It is
// the recovery point called from every angle — the working observation, the
// startup scan, cron firings — so it infers everything from disk: a fully
// committed graph completes the project, the commit queue's head integrates,
// and free task slots are filled (see schedule).
func (d *Daemon) dispatchNextTask(projectPath string, p *project.Project) {
	d.schedule(projectPath, p)
}

// dispatchPendingTasks runs whatever uncommitted task work a resting project
// holds WITHOUT touching its status — the counterpart to dispatchNextTask for
// an `idle` project, which can still carry manual tasks a human queued
// alongside the PR watch, or work appended after the fact. It returns true
// when the pass handled the project (started an agent, or blocked it on a
// broken graph) and false when there was nothing to start, so the caller goes
// on with its PR-watch routing.
//
// Unlike dispatchNextTask it never completes a fully-committed graph:
// re-running the completion transition on an idle project would churn it and
// could wrongly re-open the PR watch. It never blocks a stuck graph either.
func (d *Daemon) dispatchPendingTasks(projectPath string, p *project.Project) bool {
	return d.schedule(projectPath, p)
}

// hasPendingSeed reports whether projectPath's tasks dir holds a pending
// intake seed (a blank-name task with a description) awaiting the planning
// agent. A
// graph that can't be loaded returns false: the structural error is surfaced and
// blocked on the normal dispatch path (loadTaskGraph), not here, so this stays a
// pure predicate with no side effects.
func (d *Daemon) hasPendingSeed(projectPath string) bool {
	tasksDir := filepath.Join(filepath.Dir(projectPath), "tasks")
	g, err := taskgraph.Load(tasksDir)
	if err != nil {
		return false
	}
	return g.HasPendingSeed()
}

// loadTaskGraph loads projectPath's task graph, logging any repair warnings. On
// a structural error (unknown dependency, cycle, genuine duplicate) — which
// can't be repaired per-file — it blocks the project for the wolf and returns
// ok=false; the caller must stop. Blocking rather than returning silently
// matters because an unblocked project with no ready tasks and no active session
// never gets revisited, which would strand it forever. Extracted so the
// `working` dispatch and the `reviewing`/`done` manual-task dispatch share one
// load-and-repair path.
func (d *Daemon) loadTaskGraph(projectPath string, p *project.Project) (*taskgraph.Graph, bool) {
	root := filepath.Dir(projectPath)
	tasksDir := filepath.Join(root, "tasks")

	g, err := taskgraph.Load(tasksDir, taskgraph.WithHarnesses(d.knownHarness))
	if err != nil {
		d.audit.Log("taskgraph_error", "path", projectPath, "err", err.Error())
		if d.deferToPlanner(projectPath, "taskgraph_error") {
			return nil, false
		}
		d.transitionProjectBlocked(projectPath, p, "taskgraph error: "+err.Error())
		return nil, false
	}
	for _, w := range g.Warnings() {
		d.audit.Log("taskgraph_repair", "path", projectPath, "warning", w)
	}
	// An unknown harness would fail the launch after the task's worktree is
	// cut; block now, with the reason, instead (agent-extensibility.md I.2).
	if why := d.harnessBlockReason(p, g); why != "" {
		d.audit.Log("taskgraph_harness_error", "path", projectPath, "err", why)
		if d.deferToPlanner(projectPath, "taskgraph_harness_error") {
			return nil, false
		}
		d.transitionProjectBlocked(projectPath, p, why)
		return nil, false
	}
	return g, true
}

// deferToPlanner reports whether a graph-wide decision — completing the
// project, or blocking it on a graph that is incomplete or won't load — must
// wait because a planner is running alongside the project's tasks. Mid-run the
// planner may have written only some of its new task files (one whose
// depends_on names a task not written yet fails the load), and a project
// "completed" under it would go idle while it is still adding work. Nothing
// strands: afterPlanningSession re-dispatches the project once the planner is
// done, and the decision is made then against the finished graph.
func (d *Daemon) deferToPlanner(projectPath, decision string) bool {
	if !d.planningInFlight(projectPath) {
		return false
	}
	d.audit.Log("dispatch_deferred_planning", "path", projectPath, "decision", decision)
	return true
}

// launchTaskAgent starts the task agent for a task schedule admitted: the
// pass has already marked it running on disk and taken its global token, and
// listed it as admitting until this launch is done. When worktrees are
// enabled the agent runs in the task's own worktree (prepareTaskWorktree),
// otherwise in the shared workspace. It is tracked in its own #task:<name>
// slot; on session end afterTaskSession re-reads the task file and routes the
// outcome.
func (d *Daemon) launchTaskAgent(projectPath string, p *project.Project, t *task.Task) {
	defer d.endAdmitting(projectPath, t.Name)
	root := filepath.Dir(projectPath)
	plan := runner.Plan{
		Kind: agent.TaskAgent,
		// No WorkingDir: workspace.Manager creates one keyed on Branch, and
		// prepareTaskWorktree may point the agent at its task worktree in it.
		Branch:      p.Branch,
		Repos:       workspaceReposFor(p),
		ProjectPath: projectPath,
		TasksDir:    filepath.Join(root, "tasks"),
		// Use the path the task was loaded from — filenames may carry
		// sort prefixes ("00-register-repo.yaml") that don't match Name.
		TaskPath:    t.Path,
		TaskName:    t.Name,
		StaticMCPs:  t.StaticMCPs,
		Policies:    t.Policies,
		SaveSandbox: t.SaveSandbox,
		Model:       t.Model,
		Harness:     taskHarness(p, t),
		Touches:     t.Touches,
		Areas:       t.Areas,
		Toolchain:   t.Toolchain,
		// A retry a task gate sent back is told the gate's findings
		// (docs/proposals/agent-extensibility.md M.3).
		GateFindings: failedGates(t),
	}
	// A toolchain sandbox outlives its agent until afterTaskSession has
	// captured its nix profile (captureToolchain removes it then).
	if d.runner != nil && d.runner.CapturesToolchain(plan) {
		plan.SaveSandbox = true
	}
	key := taskSessionKey(projectPath, t.Name)
	tr := d.newLifecycleTrace(agent.TaskAgent.String(), "", nil)
	release := func(why string) {
		d.releaseRunningTask(plan.TaskPath, why)
		d.releaseToken(plan.TaskPath)
	}
	if d.hasSession(key) {
		// Its token is the live session's (tokens are per task), which gives
		// it back when it ends.
		d.audit.Log("session_skip_duplicate", "path", projectPath, "kind", agent.TaskAgent.String(), "task", t.Name)
		tr.End(errors.New("skipped: a session for the task is already live"))
		return
	}
	// Cut (or reuse) the task's own worktree and point the plan at it
	// (docs/explanation/parallel-task-worktrees.md W4). A failure is a failed launch: the
	// task goes back to ready and the project blocks for the wolf.
	span := tr.Begin("worktree_prep")
	wtMu := d.worktreeLock(projectPath)
	wtMu.Lock()
	err := d.prepareTaskWorktree(projectPath, p, t, &plan)
	wtMu.Unlock()
	span.End(err)
	if err != nil {
		tr.End(err)
		repo := ""
		var wce *worktreeCreateError
		if errors.As(err, &wce) {
			repo = wce.repo
		}
		d.audit.Log("worktree_create_error", "path", projectPath, "task", t.Name, "repo", repo, "err", err.Error())
		release("worktree_failed")
		d.transitionProjectBlocked(projectPath, p,
			fmt.Sprintf("could not prepare the worktree for task %q: %v", t.Name, err))
		return
	}
	tracked, err := d.startSessionTrace(tr, key, plan, func(error) {
		d.afterTaskSession(projectPath, plan.TaskPath, p)
		d.resumeDrainedCleanup(projectPath)
		d.revisitIfUnread(projectPath)
	})
	// No agent of ours is working the task (the launch failed, or a racing
	// session claimed its slot): undo the running write and the token.
	if err != nil || (!tracked && !d.taskSessionLive(projectPath, t.Name)) {
		release("launch_failed")
	}
	if err != nil {
		d.transitionProjectBlocked(projectPath, p,
			fmt.Sprintf("task agent failed to start for %q: %v", t.Name, err))
	}
}
