package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/task"
)

// mergePollSpec is the cadence of the upstream-merge check of a working
// project. The check is a `git fetch` of one ref per repo plus an ancestry
// test, cheap enough to run on the daemon's host (which has the git
// credentials) every few minutes; the agent it may launch is the expensive
// part, and that is deduplicated per origin commit (project.MergeAsked).
const mergePollSpec = "@every 15m"

// mergeKeyMarker is the suffix of the merge agent's session key. Like the
// planner's and the archive agent's it gives the agent a slot of its own
// beside the project's bare one: the merge agent waits on the operator for as
// long as it takes and writes at most one new task file, so it must neither
// hold projectBusy (and with it task admission) nor be blocked by the task and
// commit agents the project is running.
const mergeKeyMarker = "#merge"

// mergePollKeyMarker is the suffix of the scheduler key of a project's merge
// poll, distinct from the cron schedule (the bare project path) and the
// #review poll.
const mergePollKeyMarker = "#merge-poll"

// mergeSessionKey is the session-map key of the project's merge agent.
func mergeSessionKey(projectPath string) string { return projectPath + mergeKeyMarker }

// mergePollKey is the scheduler key of the project's merge poll.
func mergePollKey(projectPath string) string { return projectPath + mergePollKeyMarker }

// upstreamMove is one repo whose origin base branch moved past the project
// branch: origin/<base> is at tip, which the project branch does not contain.
type upstreamMove struct {
	repo string // the repo's workspace dir name (the key of project.MergeAsked)
	base string // the base branch name
	tip  string // origin/<base>'s commit
}

// line is the move as the merge agent's prompt lists it.
func (m upstreamMove) line() string {
	return fmt.Sprintf("%s: origin/%s is at %s, which the project branch does not contain", m.repo, m.base, m.tip)
}

// syncMergePoll arms or disarms the project's merge poll to match what the
// project is now. Only a `working` project that has not opted out
// (merge_upstream: false) is polled: that is the state with a project branch
// that is being built and could fall behind its base. It is idempotent, so
// dispatchProject calls it on every observation — which is also how a daemon
// restart re-arms it. Newly armed, it checks once straight away, off the
// calling goroutine since the fetch is network work, rather than waiting a
// full interval.
func (d *Daemon) syncMergePoll(projectPath string, p *project.Project) {
	if d.scheduler == nil || d.runner == nil {
		return
	}
	key := mergePollKey(projectPath)
	if p.Status != project.StatusWorking || !p.MergeUpstreamEnabled() || !d.worktreesEnabled() {
		d.scheduler.Unregister(key)
		return
	}
	if d.scheduler.Spec(key) != "" {
		return
	}
	if err := d.scheduler.Register(key, mergePollSpec, func() { d.onMergePoll(projectPath) }); err != nil {
		d.audit.Log("merge_poll_register_error", "path", projectPath, "spec", mergePollSpec, "err", err.Error())
		return
	}
	if !d.beginHandler() {
		return
	}
	go func() {
		defer d.handlers.Done()
		d.onMergePoll(projectPath)
	}()
}

// Merge-poll results, as recorded in mergePollState.Result. A skip carries its
// reason after the colon ("skipped:planning_in_flight"), an error its message.
const (
	mergeResultLaunched   = "launched"
	mergeResultUpToDate   = "up-to-date"
	mergeResultSkipped    = "skipped:"
	mergeResultErrorStart = "error:"
)

// Triggers of a merge poll run.
const (
	mergeTriggerScheduled = "scheduled"
	mergeTriggerManual    = "manual"
)

// mergePollState is what the daemon remembers of a project's merge poll: when
// it last ran, why (scheduled tick or a `merge_now` request) and with what
// result. It is in memory only: a restart re-arms the poll, which checks at
// once.
type mergePollState struct {
	LastRun time.Time
	Trigger string
	Result  string
}

// MergePollStatus is mergePollState plus the poll's next scheduled run, for
// the snapshot. The zero value means the poll never ran and is not armed.
type MergePollStatus struct {
	LastRun time.Time
	Trigger string
	Result  string
	Next    time.Time // zero when the poll is not armed (or the scheduler not started)
}

// mergePollStatus returns the project's merge-poll state.
func (d *Daemon) mergePollStatus(projectPath string) MergePollStatus {
	d.mergePollMu.Lock()
	st := d.mergePollStates[projectPath]
	d.mergePollMu.Unlock()
	out := MergePollStatus{LastRun: st.LastRun, Trigger: st.Trigger, Result: st.Result}
	if d.scheduler != nil {
		out.Next = d.scheduler.Next(mergePollKey(projectPath))
	}
	return out
}

// recordMergePoll stores the outcome of a poll run.
func (d *Daemon) recordMergePoll(projectPath, trigger, result string) {
	d.mergePollMu.Lock()
	defer d.mergePollMu.Unlock()
	if d.mergePollStates == nil {
		d.mergePollStates = map[string]mergePollState{}
	}
	d.mergePollStates[projectPath] = mergePollState{LastRun: time.Now(), Trigger: trigger, Result: result}
}

// onMergePoll is the merge poll's scheduled callback; see runMergePoll.
func (d *Daemon) onMergePoll(projectPath string) {
	d.runMergePoll(projectPath, mergeTriggerScheduled)
}

// forceMergeNow honors a `merge_now` request: it clears the one-shot flag (as
// the daemon, so the clearing write can't retrigger dispatch), audits the
// request, and runs the merge poll for the project at once, off the calling
// goroutine since the fetch is network work. The flag is cleared before the
// run, as for review_now: the periodic poll is unaffected, so a request lost
// to a crash falls back to the normal cadence. The outcome — including a skip
// and its reason — is recorded and audited by the run.
func (d *Daemon) forceMergeNow(projectPath string, p *project.Project) {
	if _, err := d.updateProject(projectPath, p, func(cur *project.Project) bool {
		if !cur.MergeNow {
			return false
		}
		cur.MergeNow = false
		return true
	}); err != nil {
		d.audit.Log("project_save_error", "path", projectPath, "err", err.Error())
	}
	d.audit.Log("merge_now_requested", "path", projectPath)
	if !d.beginHandler() {
		return
	}
	go func() {
		defer d.handlers.Done()
		d.runMergePoll(projectPath, mergeTriggerManual)
	}()
}

// runMergePoll runs one merge poll and records its result. It re-reads the
// project and, for a scheduled run, unregisters the poll once the project is
// no longer working or has opted out. Otherwise it stands aside while a merge
// is already in hand — a merge agent in flight (possibly waiting on the
// operator), a planner, or a merge task that is ready, running or awaiting
// integration — and else fetches each repo's origin base and launches the
// merge agent when the project branch lacks origin's tip it has not been
// launched for yet. A manual run is subject to the same guards; where it is
// turned away the reason is its recorded result.
func (d *Daemon) runMergePoll(projectPath, trigger string) {
	manual := trigger == mergeTriggerManual
	if d.scheduler == nil || d.runner == nil {
		if manual {
			d.finishMergePoll(projectPath, trigger, mergeResultSkipped+"no_runner")
		}
		return
	}
	mu, _ := d.mergePollLocks.LoadOrStore(projectPath, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	p, err := project.Load(projectPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			d.audit.Log("project_load_error", "path", projectPath, "err", err.Error())
		}
		d.scheduler.Unregister(mergePollKey(projectPath))
		if manual {
			d.finishMergePoll(projectPath, trigger, mergeResultErrorStart+err.Error())
		}
		return
	}
	if p.Status != project.StatusWorking || !p.MergeUpstreamEnabled() || !d.worktreesEnabled() {
		reason := "not_working:" + string(p.Status)
		switch {
		case p.Status == project.StatusWorking && !p.MergeUpstreamEnabled():
			reason = "merge_upstream_disabled"
		case p.Status == project.StatusWorking:
			reason = "worktrees_disabled"
		}
		if !manual {
			d.scheduler.Unregister(mergePollKey(projectPath))
		}
		d.finishMergePoll(projectPath, trigger, mergeResultSkipped+reason)
		return
	}
	if reason := d.mergeInHand(projectPath); reason != "" {
		d.audit.Log("merge_poll_skip", "path", projectPath, "reason", reason)
		d.finishMergePoll(projectPath, trigger, mergeResultSkipped+reason)
		return
	}
	moves, failure := d.upstreamMoves(projectPath, p)
	if len(moves) == 0 {
		if failure != "" {
			d.finishMergePoll(projectPath, trigger, mergeResultErrorStart+failure)
		} else {
			d.finishMergePoll(projectPath, trigger, mergeResultUpToDate)
		}
		return
	}
	d.finishMergePoll(projectPath, trigger, d.launchMergeAgent(projectPath, p, moves))
}

// finishMergePoll records a poll's result. A manual run also audits it, as
// merge_now_skipped when the guards turned the request away and merge_now_done
// otherwise (an error counts as done: the check ran and failed).
func (d *Daemon) finishMergePoll(projectPath, trigger, result string) {
	d.recordMergePoll(projectPath, trigger, result)
	if trigger != mergeTriggerManual {
		return
	}
	event := "merge_now_done"
	if strings.HasPrefix(result, mergeResultSkipped) {
		event = "merge_now_skipped"
	}
	d.audit.Log(event, "path", projectPath, "result", result)
}

// mergeInHand returns why no new merge request should be raised for the
// project right now, or "" when one may be: a merge agent is live (its
// request to the operator may be unanswered), a merge task is ready, running
// or awaiting integration, or a planner is rewriting the task files the merge
// agent adds to.
func (d *Daemon) mergeInHand(projectPath string) string {
	if d.mergeSessionLive(projectPath) {
		return "merge_agent_in_flight"
	}
	if d.planningInFlight(projectPath) {
		return "planning_in_flight"
	}
	if name := mergeTaskOutstanding(projectPath); name != "" {
		return "merge_task_outstanding:" + name
	}
	return ""
}

// mergeSessionLive reports whether the project's merge agent has a tracked
// session.
func (d *Daemon) mergeSessionLive(projectPath string) bool {
	d.sessionsMu.Lock()
	defer d.sessionsMu.Unlock()
	_, ok := d.sessions[mergeSessionKey(projectPath)]
	return ok
}

// mergeTaskOutstanding returns the name of a task of the project that is a
// merge of the fetched base (it carries the fetch_base marker the merge agent
// writes) and is not finished: ready, running, or at success waiting to be
// committed. "" when there is none.
func mergeTaskOutstanding(projectPath string) string {
	tasksDir := filepath.Join(filepath.Dir(projectPath), "tasks")
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".yaml" {
			continue
		}
		t, err := task.Load(filepath.Join(tasksDir, e.Name()))
		if err != nil || !t.FetchBase {
			continue
		}
		switch t.Status {
		case task.StatusReady, task.StatusRunning, task.StatusSuccess:
			return t.Name
		}
	}
	return ""
}

// upstreamMoves fetches origin's base branch of each of the project's repos
// into the shared workspace (on the host, with the daemon's git credentials:
// one remote-tracking ref per repo, no branch or working tree changes) and
// returns the repos whose project branch does not contain its tip, leaving
// out those the merge agent was already launched for at that very commit. A
// repo that is not provisioned yet, has no project branch yet, is being
// created empty, or whose fetch fails is skipped (the failure is audited; the
// next poll retries); the first such failure is returned for the poll's
// recorded result.
func (d *Daemon) upstreamMoves(projectPath string, p *project.Project) (moves []upstreamMove, failure string) {
	if p.Branch == "" || !d.worktreesEnabled() {
		return nil, ""
	}
	shared, err := d.runner.Workspaces.Path(p.Branch)
	if err != nil {
		return nil, ""
	}
	for _, r := range workspaceReposFor(p) {
		if r.Create {
			continue // a brand-new repo has no upstream history to fall behind
		}
		repo := r.DirName()
		dir := filepath.Join(shared, repo)
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
			continue
		}
		if ok, err := d.worktrees.BranchExists(d.ctx, dir, p.Branch); err != nil || !ok {
			continue
		}
		base := r.BaseBranch
		if base == "" {
			base = d.worktrees.DefaultBranch(d.ctx, dir)
		}
		tip, err := d.worktrees.FetchBase(d.ctx, dir, base)
		if err != nil {
			d.audit.Log("merge_fetch_failed", "path", projectPath, "repo", repo, "ref", "origin/"+base, "err", err.Error())
			failure = firstNonEmpty(failure, repo+": fetch origin/"+base+": "+err.Error())
			continue
		}
		contained, err := d.worktrees.IsAncestor(d.ctx, dir, tip, p.Branch)
		if err != nil {
			d.audit.Log("merge_check_failed", "path", projectPath, "repo", repo, "ref", "origin/"+base, "err", err.Error())
			failure = firstNonEmpty(failure, repo+": check origin/"+base+": "+err.Error())
			continue
		}
		if contained {
			continue
		}
		if p.MergeAsked[repo] == tip {
			continue // already asked about this very commit
		}
		d.audit.Log("merge_behind", "path", projectPath, "repo", repo, "ref", "origin/"+base, "commit", tip)
		moves = append(moves, upstreamMove{repo: repo, base: base, tip: tip})
	}
	return moves, failure
}

// launchMergeAgent records the moves as asked (so a poll, a restart or the
// agent's own end does not raise the same request again) and starts the merge
// agent in the project's control directory, in its own session slot. A launch
// that fails takes the record back, so the next poll retries. It returns the
// poll result to record. On session end
// the project is re-dispatched, which admits the merge task the agent may have
// written.
func (d *Daemon) launchMergeAgent(projectPath string, p *project.Project, moves []upstreamMove) string {
	if d.mergeSessionLive(projectPath) {
		d.audit.Log("session_skip_duplicate", "path", projectPath, "kind", agent.MergeAgent.String())
		return mergeResultSkipped + "merge_agent_in_flight"
	}
	if _, err := d.updateProject(projectPath, p, func(cur *project.Project) bool {
		if cur.MergeAsked == nil {
			cur.MergeAsked = map[string]string{}
		}
		for _, m := range moves {
			cur.MergeAsked[m.repo] = m.tip
		}
		return true
	}); err != nil {
		d.audit.Log("project_save_error", "path", projectPath, "err", err.Error())
		return mergeResultErrorStart + err.Error()
	}
	d.audit.Log("merge_dispatch", "path", projectPath, "branch", p.Branch, "repos", fmt.Sprint(len(moves)))
	started, err := d.startSessionTracked(mergeSessionKey(projectPath), d.mergeAgentPlan(projectPath, p, moves), func(waitErr error) {
		d.afterMergeSession(projectPath, waitErr)
	})
	if err != nil || !started {
		d.unmarkMergeAsked(projectPath, p, moves)
		if err != nil {
			return mergeResultErrorStart + err.Error()
		}
		return mergeResultSkipped + "merge_agent_not_started"
	}
	return mergeResultLaunched
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// mergeAgentPlan is the runner plan launchMergeAgent starts the merge agent
// with. Like the review agent it gets the github MCP (read-only by its
// prompt) to look at what landed upstream, and the post-office to ask the
// operator.
func (d *Daemon) mergeAgentPlan(projectPath string, p *project.Project, moves []upstreamMove) runner.Plan {
	root := filepath.Dir(projectPath)
	lines := make([]string, 0, len(moves))
	for _, m := range moves {
		lines = append(lines, m.line())
	}
	return runner.Plan{
		Kind:          agent.MergeAgent,
		WorkingDir:    root,
		ProjectPath:   projectPath,
		TasksDir:      filepath.Join(root, "tasks"),
		Branch:        p.Branch,
		BaseBranch:    moves[0].base,
		UpstreamMoves: lines,
		Repos:         workspaceReposFor(p),
		StaticMCPs:    d.reviewAgentMCPs(),
		Policies:      reviewNetworkPolicies(),
	}
}

// unmarkMergeAsked takes back the asked record of moves whose agent never
// started, but only where it still names the commit this launch recorded.
func (d *Daemon) unmarkMergeAsked(projectPath string, p *project.Project, moves []upstreamMove) {
	_, err := d.updateProject(projectPath, p, func(cur *project.Project) bool {
		changed := false
		for _, m := range moves {
			if cur.MergeAsked[m.repo] == m.tip {
				delete(cur.MergeAsked, m.repo)
				changed = true
			}
		}
		if len(cur.MergeAsked) == 0 {
			cur.MergeAsked = nil
		}
		return changed
	})
	if err != nil {
		d.audit.Log("project_save_error", "path", projectPath, "err", err.Error())
	}
}

// afterMergeSession is the merge agent's session-end callback. The asked
// record stays whatever happened — an answered "deny" must not be asked again
// for the same commit — and the project is re-dispatched, which admits the
// ready merge task an approval left in the tasks dir.
func (d *Daemon) afterMergeSession(projectPath string, waitErr error) {
	if d.isStopped(projectPath) {
		d.audit.Log("session_end_skipped_stopped", "path", projectPath)
		return
	}
	if waitErr != nil {
		d.audit.Log("merge_error", "path", projectPath, "err", waitErr.Error())
	} else {
		d.audit.Log("merge_session_ended", "path", projectPath, "task", mergeTaskOutstanding(projectPath))
	}
	d.revisitProject(projectPath)
}
