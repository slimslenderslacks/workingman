package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/hostgit"
	"github.com/slimslenderslacks/work/internal/policy"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
)

// reviewPollSpecs is the adaptive backoff ladder for the #review poll: a project
// entering reviewing polls at the fastest cadence (checks are running, comments
// likely), and each tick that shows no change steps one rung slower — doubling
// from 2m, capped at 1h. Any detected change (or a `:review` kick) snaps it
// back to the front. This keeps a busy PR responsive while a quiet one stops
// waking the daemon every couple of minutes. See onReviewPoll for which ticks
// count as "no change".
var reviewPollSpecs = []string{"@every 2m", "@every 4m", "@every 8m", "@every 16m", "@every 32m", "@every 1h"}

// Sources of a review fingerprint baseline (reviewBaseline.source, surfaced as
// the snapshot's review_poll.baseline_source).
const (
	// reviewFingerMCP is the daemon's own host-side GitHub MCP probe.
	reviewFingerMCP = "mcp"
	// reviewFingerAgent is the fingerprint the review agent recorded under
	// project.yaml's pull_requests entries — the fallback when the MCP probe is
	// unavailable. Both are project.PRsFingerprint hashes of the same canonical
	// shape, so they compare directly.
	reviewFingerAgent = "agent"
)

// reviewBaseline is the PR fingerprint as of the last reconcile, and which
// source produced it.
type reviewBaseline struct {
	fp     string
	source string
}

// transitionProjectComplete decides what "all tasks committed" means for a
// project. A project that produced (or is expected to produce) a pull request
// isn't finished when the code lands — reviewers and GitHub Actions keep acting
// on the PR — so it goes idle *and watched* (see Project.WatchingPR) instead of
// idle and at rest.
//
// The watch is entered only on an explicit signal — never guessed from the
// presence of repos: either `review: true` (a human/agent declared the goal
// PR-shaped, even before a PR exists) or a PullRequests record already stamped
// by an earlier review cycle (a fix-cycle return through here must keep
// watching the same PR, not drop it). Absent both, the project settles at plain
// idle — there is no automatic probing for a PR that might exist. A human puts
// a repo-backed project into the loop by running `:review`, which the review
// agent then uses to look up (and record) any open PR.
func (d *Daemon) transitionProjectComplete(projectPath string, p *project.Project) {
	// The PR-resolution loop is scheduler-driven — it polls the PR on a cadence —
	// so it can only run when the daemon has a scheduler. Production always wires
	// one; a scheduler-less daemon (dev/tests) keeps the original terminal
	// behaviour instead of stranding the project in a watch nothing will service.
	if d.scheduler != nil && p.WatchingPR() {
		d.transitionProjectIdleWatching(projectPath, p)
		return
	}
	d.transitionProjectIdle(projectPath, p)
}

// transitionProjectIdleWatching writes status:idle (as the daemon, so it does
// not retrigger dispatch) for a project whose completion is gated on a pull
// request, registers the project's #review poll, and kicks an immediate
// review-agent run so the first (or post-fix) reconcile doesn't wait a full
// poll interval. Unlike transitionProjectIdle it deliberately leaves the
// #review poll armed rather than unregistering it.
func (d *Daemon) transitionProjectIdleWatching(projectPath string, p *project.Project) {
	updated, err := d.setStatus(projectPath, p, project.StatusIdle, nil)
	if err != nil {
		d.audit.Log("project_save_error", "path", projectPath, "err", err.Error())
		return
	}
	if updated == nil {
		return
	}
	d.audit.Log("project_idle_watching", "path", projectPath, "review", fmt.Sprintf("%t", updated.Review))
	// ensureReviewPoll arms the schedule and kicks the first poll immediately.
	d.ensureReviewPoll(projectPath)
}

// ensureReviewPoll arms the repeating PR poll for projectPath and, when it is
// the call that arms it, kicks the first review agent immediately rather than
// waiting a full interval. "The call that arms it" covers every way a project
// enters the loop: the automatic completion transition, a human's `:review`
// (which lands here via the fsnotify path since the project is already idle),
// and a daemon restart onto a project that's idle-and-watching.
//
// It is idempotent: an observation of a project already being polled returns
// without re-arming or re-dispatching, so it is safe to call on every
// idle-and-watching observation and — importantly — cannot re-dispatch on the
// review agent's own clean-leave write (which leaves the project idle between
// cycles).
func (d *Daemon) ensureReviewPoll(projectPath string) {
	if d.scheduler == nil {
		return
	}
	key := reviewPollKey(projectPath)
	if d.scheduler.Spec(key) != "" {
		return // already being polled (at whatever backoff rung it has reached)
	}
	if err := d.scheduler.Register(key, reviewPollSpecs[0], func() { d.onReviewPoll(projectPath) }); err != nil {
		d.audit.Log("review_poll_register_error", "path", projectPath, "spec", reviewPollSpecs[0], "err", err.Error())
		return
	}
	p, err := project.Load(projectPath)
	if err != nil {
		// No file to poll (e.g. armed before the project was written): the
		// schedule will self-heal on its first firing via onReviewPoll.
		if !errors.Is(err, fs.ErrNotExist) {
			d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
		}
		return
	}
	d.dispatchReviewAgent(projectPath, p)
}

// onReviewPoll is the #review schedule callback. It re-reads the project (the
// file changes under a long-lived poll) and self-heals: if the project has
// left the idle-and-watching state since the poll was registered — moved off
// idle entirely, or settled at idle-and-not-watching (WatchingPR now false) —
// it unregisters itself.
//
// Otherwise it applies the change-detection gate before spending the expensive
// review agent: a cheap host-side GitHub MCP fingerprint of the PR (head SHA,
// latest review/comment ids, thread counts, check states) stands in for "did
// anything happen", compared against the baseline taken at the last reconcile
// (see recordReviewBaseline; after a daemon restart the baseline is seeded from
// the agent-recorded fingerprint in project.yaml). Three outcomes:
//
//   - quiet: the MCP fingerprint matches the baseline. The poll steps one rung
//     slower and does NOT launch the agent.
//   - changed / no baseline: the MCP fingerprint differs (or there is nothing
//     to compare it with). The agent runs and the cadence snaps back to fast.
//   - unverified: the MCP fingerprint is unavailable (gateway/session down, a
//     tool call failed, or no PR recorded yet), so the daemon is blind. It
//     fails open — the agent runs, so no PR signal is ever hidden — but the
//     cadence still steps one rung slower instead of re-running the agent
//     every 2m indefinitely. That backoff is safe because every unverified
//     tick does run the agent, which sees the full PR state: it only bounds
//     how quickly new activity is noticed (at worst one top rung, ~1h, or
//     immediately on `:review`). Change detection moves to the end of the run:
//     recordReviewBaseline compares the fingerprint the agent recorded with the
//     previous baseline and snaps the cadence back to fast if it moved.
func (d *Daemon) onReviewPoll(projectPath string) {
	if d.scheduler == nil {
		return
	}
	p, err := project.Load(projectPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
		}
		d.scheduler.Unregister(reviewPollKey(projectPath))
		return
	}
	if p.Status != project.StatusIdle || !p.WatchingPR() {
		d.scheduler.Unregister(reviewPollKey(projectPath))
		return
	}
	if d.projectBusy(projectPath) || d.planningInFlight(projectPath) {
		// A review (or other project-root) agent is mid-run, or task or commit
		// work is in flight; skip this tick without disturbing the cadence.
		d.audit.Log("review_poll_skip_busy", "path", projectPath)
		return
	}
	var reason, spec string
	if fp, ok := d.reviewFingerprint(projectPath, p); ok {
		prev, seen := d.reviewBaselineFor(projectPath, p)
		if seen && prev.fp == fp {
			spec = d.growReviewBackoff(projectPath)
			d.rescheduleReviewPoll(projectPath, spec)
			d.audit.Log("review_poll_quiet", "path", projectPath, "baseline", prev.source, "next", spec)
			return
		}
		reason = "changed"
		if !seen {
			reason = "no_baseline"
		}
		// Reconcile now and return to the fast cadence.
		d.resetReviewBackoff(projectPath)
		spec = reviewPollSpecs[0]
	} else {
		// Blind: fail open (run the agent) but keep backing off; see above.
		reason = "unverified"
		spec = d.growReviewBackoff(projectPath)
	}
	d.rescheduleReviewPoll(projectPath, spec)
	d.audit.Log("review_poll_fired", "path", projectPath, "reason", reason, "next", spec)
	d.dispatchReviewAgent(projectPath, p)
}

// forceReviewNow honors a `:review` kick on an already-watched idle project: it
// clears the one-shot ReviewNow request, snaps the poll cadence back to the
// fast rung, and dispatches the review agent immediately — bypassing the poll's
// change-detection gate so the reconcile happens now rather than at the next
// (possibly 1h-away) tick.
//
// The flag is cleared as the daemon so the clearing write can't retrigger
// dispatch, and cleared before the launch rather than after: the #review poll is
// still armed (ensureReviewPoll ran just before this), so a request lost to a
// mid-run crash just falls back to the normal cadence. A run already in flight
// makes the dispatch a dedup no-op (dispatchReviewAgent checks projectBusy), which
// is the right outcome — the kick is already being served.
func (d *Daemon) forceReviewNow(projectPath string, p *project.Project) {
	cleared, err := d.updateProject(projectPath, p, func(cur *project.Project) bool {
		if !cur.ReviewNow {
			return false
		}
		cur.ReviewNow = false
		return true
	})
	if err != nil {
		d.audit.Log("project_save_error", "path", projectPath, "err", err.Error())
	} else if cleared != nil {
		p = cleared
	}
	d.resetReviewBackoff(projectPath)
	d.rescheduleReviewPoll(projectPath, reviewPollSpecs[0])
	d.audit.Log("review_poll_forced", "path", projectPath)
	d.dispatchReviewAgent(projectPath, p)
}

// dispatchReviewAgent launches a review agent unless one (or any other
// project-root agent) is already running for the project, or any task or
// commit work is in flight (projectBusy, docs/explanation/parallel-task-worktrees.md X1):
// the review agent never overlaps task or commit agents, it also stands aside
// for a planner, and a poll landing mid-run is a no-op.
//
// It is the one choke point every review launch goes through — the
// completion transition and a restart re-arm (ensureReviewPoll), poll ticks
// (onReviewPoll) and `:review` kicks (forceReviewNow) — and so where the
// daemon keeps its invariant: no review agent is launched while a watched
// project has committed work that is not on the remote. See
// publishThenReview.
func (d *Daemon) dispatchReviewAgent(projectPath string, p *project.Project) {
	if d.runner == nil {
		// A runner-less daemon (dev/tests) launches nothing, so it has
		// nothing to publish ahead of a launch either.
		return
	}
	// The busy check and the reservation are taken together under the
	// scheduling lock, so a scheduling pass cannot admit a task or start an
	// integration between them, and two dispatches cannot both publish.
	mu := d.schedLock(projectPath)
	mu.Lock()
	// A planner has a slot of its own but writes the same control dir (task
	// files, project.yaml status) the review agent does, so the two never
	// overlap; afterPlanningSession re-dispatches the project when it is done.
	if d.projectBusy(projectPath) || d.planningInFlight(projectPath) {
		mu.Unlock()
		d.audit.Log("session_skip_duplicate", "path", projectPath, "kind", agent.ReviewAgent.String())
		return
	}
	if !p.WatchingPR() {
		mu.Unlock()
		d.launchReviewAgent(projectPath, p)
		return
	}
	d.beginCommit(projectPath, publishReservation)
	mu.Unlock()
	d.publishThenReview(projectPath, p)
}

// publishReservation is the name the commit reservation is taken under while
// publishThenReview publishes; no task can be called that (task names are
// kebab-case).
const publishReservation = "#publish"

// publishThenReview publishes a watched project's branch, then launches the
// review agent, so the agent always sees every committed task on the remote.
// The caller has taken the commit reservation (publishReservation): with it
// held projectBusy stays true, so no task admission, integration or second
// review dispatch can start and the shared branch stays still. The publish
// (publishAhead: CheckAhead per repo, push what is ahead) runs off the
// calling goroutine under the project's worktree lock, as startPushTask's
// does.
//
// On success the review agent is launched before the reservation is
// released, so its session takes over keeping the project busy with no gap —
// unless the project changed while the push ran (no longer idle and
// watching, or a planner started), in which case it is left for the next
// dispatch. On failure (a rejected push, or a remote ahead of or diverged
// from the local branch) the project is blocked with the reason, the #review
// poll unregistered and the review state cleared: no review agent runs.
func (d *Daemon) publishThenReview(projectPath string, p *project.Project) {
	if !d.beginHandler() {
		d.endCommit(projectPath) // shutting down: the next daemon's re-arm publishes
		return
	}
	go func() {
		defer d.handlers.Done()
		wtMu := d.worktreeLock(projectPath)
		wtMu.Lock()
		pushes, err := d.publishForReview(projectPath, p)
		wtMu.Unlock()
		if err == nil {
			d.recordReviewPublish(projectPath, pushes)
			d.launchAfterPublish(projectPath)
		}
		d.endCommit(projectPath)
		if err != nil {
			d.audit.Log("review_publish_failed", "path", projectPath, "err", err.Error())
			if d.scheduler != nil {
				d.scheduler.Unregister(reviewPollKey(projectPath))
			}
			d.clearReviewState(projectPath)
			d.transitionProjectBlocked(projectPath, p, fmt.Sprintf("publishing %s before the PR review failed: %v", p.Branch, err))
		}
		d.resumeDrainedCleanup(projectPath)
		d.revisitIfUnread(projectPath)
	}()
}

// publishForReview is publishThenReview's publish, routed through the
// publishFn test seam when one is installed. The caller holds the worktree
// lock.
func (d *Daemon) publishForReview(projectPath string, p *project.Project) ([]repoPush, error) {
	if d.publishFn != nil {
		return d.publishFn(projectPath, p)
	}
	// Provisioned under the lock as for a push task; normally a no-op.
	if d.runner.Workspaces != nil {
		_, _ = d.runner.Workspaces.Create(d.ctx, p.Branch, workspaceReposFor(p))
	}
	return d.publishAhead(projectPath, p, publishOpts{pushOpts: pushOpts{why: "review"}})
}

// launchAfterPublish launches the review agent once publishThenReview's push
// has succeeded, from the project as it is on disk now: the push can take a
// while, and a project that left the idle-and-watching state meanwhile (a
// human's edit, `:stop`) or got a planner is not reviewed now — the next
// dispatch re-publishes (a no-op when nothing moved) and launches.
func (d *Daemon) launchAfterPublish(projectPath string) {
	p, err := project.Load(projectPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
		}
		return
	}
	if p.Status != project.StatusIdle || !p.WatchingPR() || d.planningInFlight(projectPath) {
		d.audit.Log("review_publish_skip_launch", "path", projectPath, "status", string(p.Status),
			"watching", fmt.Sprint(p.WatchingPR()), "planning", fmt.Sprint(d.planningInFlight(projectPath)))
		return
	}
	d.launchReviewAgent(projectPath, p)
}

// recordReviewPublish keeps what publishThenReview's publish did to each repo
// (pushed, or found level with its remote) for the snapshot's
// review_poll.last_publish.
func (d *Daemon) recordReviewPublish(projectPath string, pushes []repoPush) {
	now := d.clock().UTC()
	out := make([]PublishInfo, 0, len(pushes))
	for _, rp := range pushes {
		state := string(rp.result.Status)
		if rp.skipped {
			state = string(rp.ahead.State)
		}
		out = append(out, PublishInfo{Repo: rp.repo, SHA: rp.result.Local, State: state, At: now})
	}
	d.reviewMu.Lock()
	d.reviewPublish[projectPath] = out
	d.reviewMu.Unlock()
	d.markSnapshotDirty()
}

// defaultReviewAgentMCP is the catalog server the review agent's sandbox
// gateway is minted over when ReviewGatewayConfig.AgentServer names none. The
// stock "github" entry serves GitHub's default toolsets, which include
// file-write, branch and merge tools; point AgentServer at a restricted entry
// (docs/explanation/mcp-gateway.md, "Review agent GitHub access") to take
// those away from the agent.
const defaultReviewAgentMCP = "github"

// reviewAgentMCPs is the review agent's MCP gateway server set: one GitHub
// server (post-office is appended by the runner).
func (d *Daemon) reviewAgentMCPs() []string {
	if d.reviewAgentMCP != "" {
		return []string{d.reviewAgentMCP}
	}
	return []string{defaultReviewAgentMCP}
}

// launchReviewAgent starts the review agent in the project's control directory
// with the github MCP attached. Like the planning agent it runs autonomously
// (ACP, `claude --print`) and needs no wsp workspace: it reads the project goal
// from project.yaml, reaches the PR through the MCP, and writes new task files
// and status back into the control dir. On session end afterReviewSession
// inspects what the reconciler decided and routes accordingly.
func (d *Daemon) launchReviewAgent(projectPath string, p *project.Project) {
	if d.runner == nil {
		return
	}
	plan := d.reviewAgentPlan(projectPath, p)
	d.audit.Log("review_dispatch", "path", projectPath, "branch", p.Branch)
	// A failed launch is not fatal: the #review poll stays registered, so the
	// next firing retries. Leaving the project in reviewing is correct — there is
	// nothing to block over. startSession already logged session_start_error.
	_ = d.startSession(projectPath, plan, func(waitErr error) {
		d.afterReviewSession(projectPath, waitErr)
	})
}

// reviewAgentPlan is the runner plan launchReviewAgent starts the review agent
// with.
func (d *Daemon) reviewAgentPlan(projectPath string, p *project.Project) runner.Plan {
	root := filepath.Dir(projectPath)
	return runner.Plan{
		Kind:        agent.ReviewAgent,
		WorkingDir:  root,
		ProjectPath: projectPath,
		TasksDir:    filepath.Join(root, "tasks"),
		Branch:      p.Branch,
		Repos:       workspaceReposFor(p),
		StaticMCPs:  d.reviewAgentMCPs(),
		Policies:    reviewNetworkPolicies(),
	}
}

// afterReviewSession is the review agent's session-end callback. The reconciler
// always leaves the project at exactly one of three statuses, but — since idle
// no longer distinguishes "still watching" from "done" by itself — idle needs a
// second look at PullRequests/Review (via WatchingPR) to tell which happened:
//
//   - idle, still watching → nothing to do this cycle (PR clean, or no PR yet
//     with review:true). The PR is converging, so reset the fix-churn counter
//     and keep polling.
//   - working → it created fix tasks. Count a fix cycle (unless every new
//     task is a push task: publishing is not a fix, see pushOnlyCycle), stop
//     polling while the tasks run, and route to them — unless the PR has
//     churned through too many consecutive fix cycles without ever coming back
//     clean, in which case block for the wolf.
//   - idle, not watching / blocked → the loop is over (PR merged/closed, or a
//     contested comment the reconciler escalated). Stop polling and route the
//     new status.
func (d *Daemon) afterReviewSession(projectPath string, waitErr error) {
	if d.isStopped(projectPath) {
		// enforceStopped killed this session directly (it also already
		// unregistered the #review poll and cleared review state); a crash
		// counted here would otherwise survive the stop and count toward
		// maxReviewErrors on an unrelated future run.
		d.audit.Log("session_end_skipped_stopped", "path", projectPath)
		return
	}
	// A non-nil wait error means the review agent process itself failed — most
	// often its sandbox could not be created (e.g. the github MCP gateway needs
	// auth), so it never even looked at the PR. That is NOT a clean cycle: keying
	// only on the resulting project status would misread the unchanged
	// idle-and-watching state as "nothing to do" and retry forever, hiding the
	// failure. Count consecutive crashes and, once they persist, block the
	// project so the user is actually told the loop is stuck.
	if waitErr != nil {
		n := d.bumpReviewErrors(projectPath)
		d.audit.Log("review_error", "path", projectPath, "attempt", fmt.Sprintf("%d", n), "err", waitErr.Error())
		if n < maxReviewErrors {
			return // keep polling; the schedule retries next interval
		}
		if d.scheduler != nil {
			d.scheduler.Unregister(reviewPollKey(projectPath))
		}
		p, err := project.Load(projectPath)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
			}
			return
		}
		d.transitionProjectBlocked(projectPath, p, fmt.Sprintf(
			"PR review agent failed to run %d times in a row (last error: %v); the loop is stuck — commonly its sandbox has no working okta-gateway (the host MCP gateway at --mcp-gateway-url was down, or github is not authorized there: check acp-wrapper.log for 'MCP gateway' warnings)", n, waitErr))
		return
	}
	d.resetReviewErrors(projectPath)
	p, err := project.Load(projectPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
		}
		return
	}
	if d.maybeTransitionMerged(projectPath, p) {
		return
	}
	switch {
	case p.Status == project.StatusIdle && p.WatchingPR():
		d.resetReviewFixCycles(projectPath)
		d.recordReviewBaseline(projectPath, p)
		d.audit.Log("review_clean", "path", projectPath)
		// Intake (or a seed) that landed mid-review could not start a planner
		// while this agent held the control dir (see dispatchReviewAgent), and
		// the agent's own idle write may have clobbered its ready flip. Re-run
		// dispatch so the idle re-arm (seed_replan) picks it up now.
		if hasPendingIntake(projectPath) || d.hasPendingSeed(projectPath) {
			d.revisitProject(projectPath)
		}
	case p.Status == project.StatusWorking && pushOnlyCycle(projectPath):
		// Only push tasks were created (an older prompt, or a hand-written
		// one): publishing is not a fix, so it does not count toward
		// maxReviewFixCycles — the daemon runs them and comes straight back.
		if d.scheduler != nil {
			d.scheduler.Unregister(reviewPollKey(projectPath))
		}
		d.clearReviewPolling(projectPath)
		d.audit.Log("review_push_cycle", "path", projectPath)
		d.revisitProject(projectPath)
	case p.Status == project.StatusWorking:
		n := d.bumpReviewFixCycles(projectPath)
		if d.scheduler != nil {
			d.scheduler.Unregister(reviewPollKey(projectPath))
		}
		// Leaving the watch while tasks run: drop the poll-cadence state (a
		// fresh baseline is taken when the project returns to idle-and-watching).
		// The fix-cycle counter is deliberately preserved — it only resets on a
		// clean poll.
		d.clearReviewPolling(projectPath)
		if n > maxReviewFixCycles {
			d.transitionProjectBlocked(projectPath, p, fmt.Sprintf(
				"PR review produced %d consecutive fix cycles without converging; needs a human", n))
			return
		}
		d.audit.Log("review_fix_cycle", "path", projectPath, "cycle", fmt.Sprintf("%d", n))
		d.revisitProject(projectPath)
	default:
		// Either idle-and-not-watching (every PR merged/closed, or a one-time
		// probe with nothing to watch) or blocked (a contested comment/check the
		// reconciler escalated) — either way the loop is over for now.
		if d.scheduler != nil {
			d.scheduler.Unregister(reviewPollKey(projectPath))
		}
		d.clearReviewState(projectPath)
		d.revisitProject(projectPath)
	}
}

// pushOnlyCycle reports whether every ready task in projectPath's tasks dir is
// a push task, and there is at least one. A review agent only runs once a
// watched project's tasks are all committed (pending ones are routed first),
// so the ready tasks after its session are the ones it just created.
func pushOnlyCycle(projectPath string) bool {
	pushes := 0
	for _, t := range loadTasksLenient(filepath.Join(filepath.Dir(projectPath), "tasks")) {
		if t.Status != task.StatusReady {
			continue
		}
		if !t.IsPushTask() {
			return false
		}
		pushes++
	}
	return pushes > 0
}

// bumpReviewFixCycles increments and returns the consecutive-fix-cycle count for
// projectPath; resetReviewFixCycles clears it (a poll that finds the PR clean, or
// the loop ending). See Daemon.reviewFixCycles.
func (d *Daemon) bumpReviewFixCycles(projectPath string) int {
	d.reviewMu.Lock()
	defer d.reviewMu.Unlock()
	d.reviewFixCycles[projectPath]++
	return d.reviewFixCycles[projectPath]
}

func (d *Daemon) resetReviewFixCycles(projectPath string) {
	d.reviewMu.Lock()
	defer d.reviewMu.Unlock()
	delete(d.reviewFixCycles, projectPath)
}

// bumpReviewErrors / resetReviewErrors track consecutive review-agent crashes
// (a non-nil session wait error — typically a sandbox that could not be
// created). resetReviewErrors is called on any successful review run so a single
// transient failure doesn't accumulate toward the block threshold.
func (d *Daemon) bumpReviewErrors(projectPath string) int {
	d.reviewMu.Lock()
	defer d.reviewMu.Unlock()
	d.reviewErrors[projectPath]++
	return d.reviewErrors[projectPath]
}

func (d *Daemon) resetReviewErrors(projectPath string) {
	d.reviewMu.Lock()
	defer d.reviewMu.Unlock()
	delete(d.reviewErrors, projectPath)
}

// reviewFingerprint returns the PR change-detection fingerprint, routing through
// the test seam when one is installed and otherwise the real GitHub MCP probe.
func (d *Daemon) reviewFingerprint(projectPath string, p *project.Project) (string, bool) {
	if d.reviewFingerprintFn != nil {
		return d.reviewFingerprintFn(projectPath, p)
	}
	return d.reviewPRFingerprint(projectPath, p)
}

// reviewPRFingerprint returns a cheap change-detection fingerprint for the
// project's pull requests, read on the host through the GitHub MCP on the
// daemon's github-only gateway (review_mcp.go; no sandbox, no claude, no gh).
// Each PR's head SHA, state, latest review/comment ids, review-thread counts
// and check-run/status states are read into the canonical project.PullRequest
// fingerprint shape — the one the review agent records — and hashed with
// project.PRsFingerprint, so an unchanged value means nothing has happened
// since the last reconcile. ok is false when there is no PR to fingerprint yet
// (the review agent hasn't stamped one) or the MCP check failed; the caller
// treats that as "can't gate — run the agent" so the optimization never hides
// a real signal.
func (d *Daemon) reviewPRFingerprint(projectPath string, p *project.Project) (string, bool) {
	if len(p.PullRequests) == 0 {
		return "", false
	}
	base := d.ctx
	if base == nil {
		base = context.Background()
	}
	m := d.reviewMCPClient()
	if m == nil {
		d.audit.Log("review_fingerprint_error", "path", projectPath, "err", errNoReviewGateway.Error())
		return "", false
	}
	prs, err := m.fingerprintPRs(base, projectPath, p.PullRequests)
	if err != nil {
		// Can't gate reliably if any watched PR is unreadable — fail toward
		// running the agent so we never miss a signal.
		d.audit.Log("review_fingerprint_error", "path", projectPath, "err", err.Error())
		return "", false
	}
	return project.PRsFingerprint(prs)
}

// agentRecordedFingerprint is the project-level fingerprint of what the review
// agent recorded under project.yaml's pull_requests entries at the end of its
// last run. ok is false when no PR is recorded or any entry lacks a
// fingerprint block.
func agentRecordedFingerprint(p *project.Project) (string, bool) {
	return project.PRsFingerprint(p.PullRequests)
}

// recordReviewBaseline records the PR fingerprint AS OF a clean reconcile, so
// scheduled polls can tell when something new has happened since (and skip the
// agent when nothing has). It is taken post-run so the agent's own actions
// (thread resolves, replies) are already folded into the baseline and don't
// self-trigger the next tick.
//
// The MCP probe is preferred; when it is unavailable the fingerprint the agent
// just recorded in project.yaml stands in, so the daemon keeps a baseline even
// while blind. A baseline that differs from the previous one (or is the first)
// means the run saw something new: the poll cadence snaps back to fast. This
// is how an unverified tick (see onReviewPoll) detects change. With neither
// source available the previous baseline is left as is and the cadence keeps
// backing off.
func (d *Daemon) recordReviewBaseline(projectPath string, p *project.Project) {
	var b reviewBaseline
	if fp, ok := d.reviewFingerprint(projectPath, p); ok {
		b = reviewBaseline{fp: fp, source: reviewFingerMCP}
	} else if fp, ok := agentRecordedFingerprint(p); ok {
		b = reviewBaseline{fp: fp, source: reviewFingerAgent}
	} else {
		d.audit.Log("review_baseline_unavailable", "path", projectPath)
		return
	}
	changed := d.storeReviewFinger(projectPath, b)
	d.audit.Log("review_baseline", "path", projectPath, "source", b.source, "changed", fmt.Sprintf("%t", changed))
	if !changed {
		return
	}
	d.resetReviewBackoff(projectPath)
	// Only re-time a poll that is armed; never arm one nothing asked for.
	if d.scheduler != nil && d.scheduler.Spec(reviewPollKey(projectPath)) != "" {
		d.rescheduleReviewPoll(projectPath, reviewPollSpecs[0])
	}
}

// reviewBaselineFor returns the in-memory baseline for projectPath. With none
// (e.g. right after a daemon restart) it seeds one from the agent-recorded
// fingerprint in project.yaml, so a restart doesn't force a dispatch when the
// PR is exactly as the agent last saw it.
func (d *Daemon) reviewBaselineFor(projectPath string, p *project.Project) (reviewBaseline, bool) {
	if b, ok := d.lastReviewFinger(projectPath); ok {
		return b, true
	}
	fp, ok := agentRecordedFingerprint(p)
	if !ok {
		return reviewBaseline{}, false
	}
	b := reviewBaseline{fp: fp, source: reviewFingerAgent}
	d.storeReviewFinger(projectPath, b)
	return b, true
}

func (d *Daemon) lastReviewFinger(projectPath string) (reviewBaseline, bool) {
	d.reviewMu.Lock()
	defer d.reviewMu.Unlock()
	b, ok := d.reviewFinger[projectPath]
	return b, ok
}

// storeReviewFinger records b as projectPath's baseline and reports whether the
// fingerprint changed (a first baseline counts as a change).
func (d *Daemon) storeReviewFinger(projectPath string, b reviewBaseline) bool {
	d.reviewMu.Lock()
	defer d.reviewMu.Unlock()
	prev, had := d.reviewFinger[projectPath]
	d.reviewFinger[projectPath] = b
	return !had || prev.fp != b.fp
}

// growReviewBackoff advances the poll to the next slower cadence rung (capped at
// the last) and returns the spec to reschedule with. resetReviewBackoff returns
// it to the fastest rung.
func (d *Daemon) growReviewBackoff(projectPath string) string {
	d.reviewMu.Lock()
	defer d.reviewMu.Unlock()
	idx := d.reviewBackoff[projectPath] + 1
	if idx >= len(reviewPollSpecs) {
		idx = len(reviewPollSpecs) - 1
	}
	d.reviewBackoff[projectPath] = idx
	return reviewPollSpecs[idx]
}

func (d *Daemon) resetReviewBackoff(projectPath string) {
	d.reviewMu.Lock()
	defer d.reviewMu.Unlock()
	delete(d.reviewBackoff, projectPath)
}

// rescheduleReviewPoll re-registers the #review poll at spec. scheduler.Register
// no-ops when the spec is unchanged (so a quiet tick already at the cap doesn't
// churn the cron table) and otherwise replaces the entry, resetting the timer to
// the new interval.
func (d *Daemon) rescheduleReviewPoll(projectPath, spec string) {
	if d.scheduler == nil {
		return
	}
	key := reviewPollKey(projectPath)
	if err := d.scheduler.Register(key, spec, func() { d.onReviewPoll(projectPath) }); err != nil {
		d.audit.Log("review_poll_register_error", "path", projectPath, "spec", spec, "err", err.Error())
	}
}

// clearReviewPolling drops the poll-cadence state (fingerprint baseline + backoff
// rung) for a project leaving reviewing; a fresh baseline is taken when it
// returns. clearReviewState additionally clears the fix-cycle and crash counters
// — used when the loop ends entirely (done/blocked).
func (d *Daemon) clearReviewPolling(projectPath string) {
	d.reviewMu.Lock()
	defer d.reviewMu.Unlock()
	delete(d.reviewFinger, projectPath)
	delete(d.reviewBackoff, projectPath)
}

func (d *Daemon) clearReviewState(projectPath string) {
	d.reviewMu.Lock()
	defer d.reviewMu.Unlock()
	delete(d.reviewFinger, projectPath)
	delete(d.reviewBackoff, projectPath)
	delete(d.reviewFixCycles, projectPath)
	delete(d.reviewErrors, projectPath)
	delete(d.reviewPublish, projectPath)
}

// reviewPollKey is the scheduler key for a project's PR poll. The "#review"
// suffix keeps it distinct from the cron schedule (registered under the bare
// project path), so a project can carry both without one clobbering the other.
func reviewPollKey(projectPath string) string {
	return projectPath + "#review"
}

// reviewNetworkPolicies are the sandbox network allowances for the review agent.
// The github MCP reaches GitHub on the project's behalf; these allow rules make
// that reachability explicit (and cover the case where the MCP runs in-sandbox).
func reviewNetworkPolicies() []policy.Rule {
	return []policy.Rule{
		{Action: policy.ActionAllow, Kind: policy.KindNetwork, Resource: "api.github.com"},
		{Action: policy.ActionAllow, Kind: policy.KindNetwork, Resource: "api.githubcopilot.com"},
	}
}

// maybeTransitionMerged moves an idle project to the explicit `merged` status
// when every branch with commits has a merged PR (see
// project.AllBranchesMerged for the rule). It reports whether it did. Only an
// idle project qualifies: working/blocked/ready are still being driven by
// something else. Checked on both the review agent's session end and the
// idle dispatch path, because with `review: true` the project would otherwise
// stay idle-and-watching forever after its PRs merge.
func (d *Daemon) maybeTransitionMerged(projectPath string, p *project.Project) bool {
	if p.Status != project.StatusIdle || len(p.PullRequests) == 0 {
		return false
	}
	// Cheap pre-check before any git probing: nothing open, something merged.
	if !p.AllBranchesMerged(nil) {
		return false
	}
	// Repos with commits but no PR entry would block merged; probe for them.
	// If the probe fails we can't prove the branches are all merged, so stay idle.
	extra, ok := d.reposWithCommits(projectPath, p)
	if !ok || !p.AllBranchesMerged(extra) {
		return false
	}
	d.transitionProjectMerged(projectPath, p)
	return true
}

// reposWithCommits returns the "org/name" of project repos whose branch has
// commits ahead of its base and that have no recorded PR (repos with a PR are
// already known to carry commits, so they are not probed). ok is false when
// the workspace can't be inspected.
func (d *Daemon) reposWithCommits(projectPath string, p *project.Project) ([]string, bool) {
	if d.reposWithCommitsFn != nil {
		return d.reposWithCommitsFn(projectPath, p)
	}
	hasPR := map[string]bool{}
	for _, pr := range p.PullRequests {
		hasPR[strings.ToLower(pr.Repo)] = true
	}
	var out []string
	var dir string
	for _, r := range append(append([]project.Repo{}, p.Repos...), p.NewRepos...) {
		slug := r.Org + "/" + r.Name
		if hasPR[strings.ToLower(slug)] {
			continue
		}
		if dir == "" {
			if d.runner == nil || d.runner.Workspaces == nil {
				return nil, false
			}
			var err error
			if dir, err = d.runner.Workspaces.Path(p.Branch); err != nil {
				return nil, false
			}
		}
		base := "origin/HEAD"
		if r.BaseBranch != "" {
			base = "origin/" + r.BaseBranch
		}
		ctx := d.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		cmd, err := hostgit.Output(ctx, filepath.Join(dir, r.Name),
			"rev-list", "--count", base+"..HEAD")
		cancel()
		if err != nil {
			return nil, false
		}
		if n, _ := strconv.Atoi(strings.TrimSpace(string(cmd))); n > 0 {
			out = append(out, slug)
		}
	}
	return out, true
}

// transitionProjectMerged writes status:merged as the daemon (no fsnotify
// retrigger) and stops the PR poll. Like transitionProjectIdle it keeps a live
// recurring cron registration but otherwise drops the project's schedules.
func (d *Daemon) transitionProjectMerged(projectPath string, p *project.Project) {
	if saved, err := d.setStatus(projectPath, p, project.StatusMerged, nil); err != nil {
		d.audit.Log("project_save_error", "path", projectPath, "err", err.Error())
		return
	} else if saved == nil {
		return
	}
	if d.scheduler != nil {
		if p.Cron == "" || p.CronExpired() {
			d.scheduler.Unregister(projectPath)
		}
		d.scheduler.Unregister(reviewPollKey(projectPath))
	}
	d.clearReviewState(projectPath)
	d.audit.Log("project_merged", "path", projectPath)
}
